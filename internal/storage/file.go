package storage

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
)

// chunk is how much one call reads of a file at most: within the limit that
// asks 100 KB/s of the storage.
const chunk = 1 << 20

// Stat is os.Stat with the limit.
func Stat(ctx context.Context, path string) (os.FileInfo, error) {
	if direct(path) {
		return os.Stat(path)
	}
	return Do(ctx, path, func() (os.FileInfo, error) { return os.Stat(path) })
}

// EvalSymlinks is filepath.EvalSymlinks with the limit.
func EvalSymlinks(ctx context.Context, path string) (string, error) {
	if direct(path) {
		return filepath.EvalSymlinks(path)
	}
	return Do(ctx, path, func() (string, error) { return filepath.EvalSymlinks(path) })
}

// ReadFile is os.ReadFile with the limit, each chunk its own call.
func ReadFile(ctx context.Context, path string) ([]byte, error) {
	if direct(path) {
		return os.ReadFile(path)
	}
	f, err := Open(ctx, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	b := make([]byte, 0, st.Size()+1) // one more, to see the end
	for {
		if len(b) == cap(b) { // the file has grown
			b = append(b, 0)[:len(b)]
		}
		n, err := f.ReadAt(b[len(b):min(cap(b), len(b)+chunk)], int64(len(b)))
		b = b[:len(b)+n]
		if errors.Is(err, io.EOF) {
			return b, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// Reach opens the file at path and closes it again. An open asks the server,
// where a stat or a read may be answered from what the client keeps.
func Reach(ctx context.Context, path string) error {
	f, err := Open(ctx, path)
	if err == nil {
		_ = f.Close()
	}
	return err
}

// File is an open file of a media root. As an os.File's, which it is with one
// media root, Read and Seek are for one reader at a time; ReadAt may run
// alongside.
type File interface {
	io.Reader
	io.ReaderAt
	io.Seeker
	io.Closer
	Stat() (os.FileInfo, error)
}

// limited is a File read with the limit.
type limited struct {
	ctx  context.Context
	f    *os.File
	path string
	off  int64
	away atomic.Bool // a read of it was given up
}

// Open is os.Open with the limit; ctx is every later read's too.
func Open(ctx context.Context, path string) (File, error) {
	plain := direct(path)
	open := func() (*os.File, error) { return os.Open(path) }
	if !plain {
		opened := open
		open = func() (*os.File, error) { return Do(ctx, path, opened) }
	}
	f, err := open()
	if err != nil {
		return nil, err
	}
	if plain {
		return f, nil
	}
	return &limited{ctx: ctx, f: f, path: path}, nil
}

// note remembers a read that was given up.
func (f *limited) note(err error) error {
	if errors.Is(err, ErrAway) {
		f.away.Store(true)
	}
	return err
}

// Err is ErrAway once a call on f was given up, else nil: what a decoder made
// of the file then says nothing about it.
func (f *limited) Err() error {
	if !f.away.Load() {
		return nil
	}
	return &os.PathError{Op: "read", Path: f.path, Err: ErrAway}
}

// Stat is the file's Stat.
func (f *limited) Stat() (os.FileInfo, error) {
	st, err := Do(f.ctx, f.path, f.f.Stat)
	return st, f.note(err)
}

// ReadAt fills p from off. The bytes are read into a buffer of the call's own:
// a call that was given up never writes into p later.
func (f *limited) ReadAt(p []byte, off int64) (n int, err error) {
	for {
		at, want := off+int64(n), min(len(p)-n, chunk)
		part, err := Do(f.ctx, f.path, func() ([]byte, error) {
			b := make([]byte, want)
			m, err := f.f.ReadAt(b, at)
			return b[:m], err
		})
		n += copy(p[n:], part)
		if err != nil {
			return n, f.note(err)
		}
		if n == len(p) {
			return n, nil
		}
	}
}

// Read reads at most one chunk.
func (f *limited) Read(p []byte) (int, error) {
	n, err := f.ReadAt(p[:min(len(p), chunk)], f.off)
	f.off += int64(n)
	if n > 0 && errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

// Seek sets where Read goes on.
func (f *limited) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += f.off
	case io.SeekEnd:
		st, err := f.Stat()
		if err != nil {
			return 0, err
		}
		offset += st.Size()
	}
	if offset < 0 {
		return 0, &os.PathError{Op: "seek", Path: f.path, Err: os.ErrInvalid}
	}
	f.off = offset
	return offset, nil
}

// Close closes the file. Closing waits for every read of it, and a read that
// was given up may be away for long: nobody waits for the close.
func (f *limited) Close() error {
	go func() { _ = f.f.Close() }()
	return nil
}
