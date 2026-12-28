package storage

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A file is read a chunk a call, each with a limit of its own: a slow read
// that goes on is not given up. It is read into one buffer.
func TestASlowReadThatGoesOnIsNotGivenUp(t *testing.T) {
	near, _ := roots(t)
	big := filepath.Join(near, "seg.m4s")
	want := bytes.Repeat([]byte("0123456789abcdef"), 3*chunk/16+1)
	write(t, big, want)
	calls := slow(t, short*6/10, every)
	t0 := time.Now()
	got, err := ReadFile(bg, big)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%d bytes, %v", len(got), err)
	}
	// the open, four chunks
	if n := calls.Load(); n != 5 || time.Since(t0) <= short {
		t.Errorf("%d calls in %v", n, time.Since(t0))
	}
	calls = slow(t, 0, every)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := ReadFile(bg, big); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > uint64(len(want))*3/2 {
		t.Errorf("%d bytes allocated for a file of %d", n, len(want))
	}
}

// A file that grows while it is read is read to its end.
func TestAFileThatGrowsIsReadToItsEnd(t *testing.T) {
	near, _ := roots(t)
	file := filepath.Join(near, "a.vtt")
	write(t, file, []byte("0123"))
	t.Cleanup(SetBefore(func() func(string) {
		n := new(atomic.Int32)
		return func(string) {
			if n.Add(1) == 2 {
				write(t, file, []byte("0123456789"))
			}
		}
	}()))
	if b, err := ReadFile(bg, file); err != nil || string(b) != "0123456789" {
		t.Errorf("%q, %v", b, err)
	}
}

// A call that blocks in the kernel is given up as well: a FIFO nobody writes to
// keeps its open waiting.
func TestAnOpenThatBlocksIsGivenUp(t *testing.T) {
	near, _ := roots(t)
	fifo := filepath.Join(near, "hung.mkv")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skip("no FIFO here: ", err)
	}
	t.Cleanup(func() {
		if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
	})
	within(t, 5*time.Second, "an open", func() {
		if _, err := Open(fifo); !errors.Is(err, ErrAway) {
			t.Errorf("an open that blocks: %v", err)
		}
	})
}

// Work is given a late call: only a root that answers nothing for awayLooks
// limits is away to it.
func TestWorkWaitsForALateCall(t *testing.T) {
	near, _ := roots(t)
	film := filepath.Join(near, "film.mkv")
	slow(t, short*5/2, func(_ string, n int32) bool { return n == 1 || n == 3 })
	f, err := Open(film)
	if err != nil {
		t.Fatalf("a late open: %v", err)
	}
	defer f.Close()
	for range 2 {
		if b, err := io.ReadAll(io.NewSectionReader(f, 0, 8)); err != nil || string(b) != "pictures" {
			t.Errorf("a late read: %q, %v", b, err)
		}
	}
	if err := f.(*opened).Err(); err != nil {
		t.Error(err)
	}
	a := newAway(t, near)
	a.hang()
	t0 := time.Now()
	if _, err := StatPatiently(film); !errors.Is(err, ErrAway) || time.Since(t0) < awayLooks*short {
		t.Errorf("%v after %v", err, time.Since(t0))
	}
}

// What an open that was given up brings back is closed, and not only by the
// collector.
func TestAnOpenGivenUpIsClosed(t *testing.T) {
	near, _ := roots(t)
	was := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(was) })
	files := func() int {
		d, err := os.ReadDir("/dev/fd")
		if err != nil {
			t.Skip(err)
		}
		return len(d)
	}
	a := newAway(t, near)
	open := files()
	a.hang()
	if _, err := Open(filepath.Join(near, "film.mkv")); !errors.Is(err, ErrAway) {
		t.Fatal(err)
	}
	a.answer()
	r := rootOf(near)
	eventually(t, "the open returns", func() bool { return len(r.slots) == 0 })
	eventually(t, "it is closed", func() bool { return files() <= open })
}

// A read that was given up never writes into its caller's buffer later, and
// the file says it was given up; closing the file does not wait for it.
func TestAReadGivenUpLeavesTheBufferAlone(t *testing.T) {
	near, _ := roots(t)
	a := newAway(t, near)
	file, err := Open(filepath.Join(near, "film.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	f := file.(*opened)
	if f.Err() != nil {
		t.Fatal(f.Err())
	}
	a.hang()
	p := []byte("xxxxxxxx")
	if n, err := f.ReadAt(p, 0); n != 0 || !errors.Is(err, ErrAway) {
		t.Fatalf("%d, %v", n, err)
	}
	a.answer()
	r := rootOf(near)
	eventually(t, "the call", func() bool { return len(r.slots) == 0 })
	if string(p) != "xxxxxxxx" || !errors.Is(f.Err(), ErrAway) {
		t.Errorf("buffer %q, file %v", p, f.Err())
	}
	_ = f.Close()
}

// Closing a file waits for nothing: neither for a read of it that hangs, nor
// for a server that does not answer the close.
func TestClosingWaitsForNoHungRead(t *testing.T) {
	near, _ := roots(t)
	a := newAway(t, near)
	f, err := Open(filepath.Join(near, "film.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	a.hang()
	if _, err := f.ReadAt(make([]byte, 1), 0); !errors.Is(err, ErrAway) {
		t.Fatal(err)
	}
	was, hung, closed := closeFile, make(chan struct{}), make(chan struct{})
	closeFile = func(f *os.File) error { <-hung; defer close(closed); return f.Close() }
	t.Cleanup(func() { closeFile = was })
	within(t, time.Second, "the close", func() { _ = f.Close() })
	close(hung)
	within(t, time.Second, "the file's own close", func() { <-closed })
}

// A File reads as an os.File does.
func TestAFileReadsAsAnOSFile(t *testing.T) {
	near, _ := roots(t)
	f, err := Open(filepath.Join(near, "film.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if end, err := f.Seek(0, io.SeekEnd); err != nil || end != 8 {
		t.Fatal(end, err)
	}
	if n, err := f.Read(make([]byte, 4)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatal(n, err)
	}
	if _, err := f.Seek(3, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(f); err != nil || string(b) != "tures" {
		t.Fatal(string(b), err)
	}
	p := make([]byte, 16)
	if n, err := f.ReadAt(p, 4); n != 4 || !errors.Is(err, io.EOF) || string(p[:n]) != "ures" {
		t.Fatal(n, err)
	}
	if st, err := f.Stat(); err != nil || st.Size() != 8 {
		t.Fatal(st, err)
	}
	if _, err := ReadFile(bg, filepath.Join(near, "none")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
