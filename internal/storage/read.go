package storage

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// chunk is how much is read of a file before the root counts as having
// answered: within the limit that asks 100 KB/s of the storage.
const chunk = 1 << 20

// Stat is os.Stat with the limit.
func Stat(ctx context.Context, path string) (os.FileInfo, error) {
	if direct(path) {
		return os.Stat(path)
	}
	return ask(ctx, "stat", path, false, func(context.Context, *root, *call) (os.FileInfo, error) { return os.Stat(path) })
}

// EvalSymlinks is filepath.EvalSymlinks with the limit.
func EvalSymlinks(ctx context.Context, path string) (string, error) {
	if direct(path) {
		return filepath.EvalSymlinks(path)
	}
	return ask(ctx, "links", path, false, func(context.Context, *root, *call) (string, error) { return filepath.EvalSymlinks(path) })
}

// ReadFile is os.ReadFile with the limit, which each chunk has for itself.
func ReadFile(ctx context.Context, path string) ([]byte, error) {
	if direct(path) {
		return os.ReadFile(path)
	}
	got, err := ask(ctx, "read", path, false, func(ctx context.Context, r *root, c *call) (read, error) { return readAll(ctx, r, c) })
	return got.bytes, err
}

// Load is ReadFile for a cache: keep is given the file once, as soon as it is
// read, though everybody who asked for it was refused by then. st is of the
// file that was read.
func Load(ctx context.Context, path string, keep func(b []byte, st os.FileInfo)) (b []byte, st os.FileInfo, err error) {
	load := func(ctx context.Context, r *root, c *call) (read, error) {
		got, err := readAll(ctx, r, c)
		if err == nil {
			keep(got.bytes, got.st)
		}
		return got, err
	}
	if direct(path) {
		got, err := load(ctx, newRoot("", false), newCall(path))
		return got.bytes, got.st, err
	}
	got, err := ask(ctx, "load", path, false, load)
	return got.bytes, got.st, err
}

// read is a file's bytes, and the file they are of.
type read struct {
	bytes []byte
	st    os.FileInfo
}

// readAll reads the file of c whole, as long as ctx lasts.
func readAll(ctx context.Context, r *root, c *call) (read, error) {
	f, err := os.Open(c.path)
	if err != nil {
		return read{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return read{}, err
	}
	b := make([]byte, 0, st.Size()+1) // one more, to see the end
	for {
		if err := ctx.Err(); err != nil {
			return read{}, err
		}
		r.next(c)
		calling(c.path)
		if len(b) == cap(b) { // the file has grown
			b = append(b, 0)[:len(b)]
		}
		n, err := f.ReadAt(b[len(b):min(cap(b), len(b)+chunk)], int64(len(b)))
		b = b[:len(b)+n]
		if errors.Is(err, io.EOF) {
			return read{b, st}, nil
		}
		if err != nil {
			return read{}, err
		}
	}
}

// answers reports whether the root of path answers: it opens the file and
// closes it again, since an open asks the server, where a stat or a read may
// be answered from what the client keeps. An open that is not back yet is
// waited for once more, not made again.
func answers(path string) bool {
	_, err := ask(context.Background(), "look", path, true, func(context.Context, *root, *call) (any, error) {
		f, err := os.Open(path)
		if err == nil {
			_ = f.Close()
		}
		return nil, err
	})
	return !errors.Is(err, ErrAway)
}

// A File is read by work that goes on by itself: the index of a film, a copy
// segment, the scan of a whole file. One late call does not end it; who waits
// for the work is refused meanwhile (Wait, Once).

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

// Open is os.Open. With several media roots it and each read of the file are
// given up once the root is away (awayLooks).
func Open(path string) (File, error) {
	if direct(path) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		return f, nil
	}
	f, err := patiently(path, func() (*opened, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		return &opened{f: f, st: st, path: path}, nil
	}, func(late *opened) { _ = late.f.Close() })
	if err != nil {
		return nil, err
	}
	return f, nil
}

// StatPatiently is os.Stat for work that goes on by itself.
func StatPatiently(path string) (os.FileInfo, error) {
	if direct(path) {
		return os.Stat(path)
	}
	return patiently(path, func() (os.FileInfo, error) { return os.Stat(path) }, nil)
}

// patiently is what do brings back of the file at path, or ErrAway once its
// root is away. What it brings after that is given to drop.
func patiently[T any](path string, do func() (T, error), drop func(T)) (T, error) {
	var none T
	r, c, wait := rootOf(path), newCall(path), awayLooks*Limit()
	if err := r.take(context.Background(), c, wait, true); err != nil {
		return none, r.away(path)
	}
	type answer struct {
		v   T
		err error
	}
	back := make(chan answer, 1)
	go func() {
		calling(path)
		v, err := do()
		err = r.there(c, err)
		r.done(c)
		back <- answer{v, err}
	}()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case a := <-back:
		if errors.Is(a.err, ErrAway) {
			return none, r.away(path)
		}
		return a.v, a.err
	case <-t.C:
	}
	if drop != nil {
		go func() {
			if a := <-back; a.err == nil {
				drop(a.v)
			}
		}()
	}
	return none, r.away(path)
}

// opened is a File of one of several media roots.
type opened struct {
	f    *os.File
	st   os.FileInfo
	path string
	off  int64
	away atomic.Bool // a read of it was given up
}

// Err is ErrAway once a read of f was given up, else nil: what a tool made of
// the file then says nothing about it.
func (f *opened) Err() error {
	if !f.away.Load() {
		return nil
	}
	return &os.PathError{Op: "read", Path: f.path, Err: ErrAway}
}

// Stat is the file's Stat when it was opened.
func (f *opened) Stat() (os.FileInfo, error) { return f.st, nil }

// ReadAt fills p from off. The bytes are read into a buffer of the call's own:
// a call that was given up never writes into p later.
func (f *opened) ReadAt(p []byte, off int64) (n int, err error) {
	for {
		at, want := off+int64(n), min(len(p)-n, chunk)
		part, err := patiently(f.path, func() (read, error) {
			b := make([]byte, want)
			m, err := f.f.ReadAt(b, at)
			return read{bytes: b[:m]}, err
		}, nil)
		n += copy(p[n:], part.bytes)
		if err != nil {
			if errors.Is(err, ErrAway) {
				f.away.Store(true)
			}
			return n, err
		}
		if n == len(p) {
			return n, nil
		}
	}
}

// Read reads at most one chunk.
func (f *opened) Read(p []byte) (int, error) {
	n, err := f.ReadAt(p[:min(len(p), chunk)], f.off)
	f.off += int64(n)
	if n > 0 && errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

// Seek sets where Read goes on.
func (f *opened) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += f.off
	case io.SeekEnd:
		offset += f.st.Size()
	}
	if offset < 0 {
		return 0, &os.PathError{Op: "seek", Path: f.path, Err: os.ErrInvalid}
	}
	f.off = offset
	return offset, nil
}

// closeFile is os.File's Close; a test has it hang.
var closeFile = (*os.File).Close

// Close closes the file. Closing may ask the server, like any other call:
// nobody waits for it.
func (f *opened) Close() error {
	go closeFile(f.f)
	return nil
}
