package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A call that takes longer than the limit is refused and not wasted: who asks
// again meanwhile waits for that one, and what it brings late is there for who
// asks after it.
func TestALateCallIsJoinedAndKept(t *testing.T) {
	_, far := roots(t)
	film := filepath.Join(far, "film.mkv")
	for what, ask := range map[string]func() error{
		"stat":  func() error { _, err := Stat(bg, film); return err },
		"links": func() error { _, err := EvalSymlinks(bg, film); return err },
		"read": func() error {
			b, err := ReadFile(bg, film)
			if err == nil && string(b) != "pictures" {
				t.Errorf("read %q", b)
			}
			return err
		},
	} {
		SetRoots([]string{filepath.Join(filepath.Dir(far), "near"), far})
		calls := slow(t, short*3/2, func(_ string, n int32) bool { return n == 1 })
		if err := ask(); !errors.Is(err, ErrAway) {
			t.Errorf("%s: %v, want storage-away", what, err)
		}
		if err := ask(); err != nil {
			t.Errorf("%s again: %v", what, err)
		}
		made := calls.Load()
		if err := ask(); err != nil || calls.Load() != made {
			t.Errorf("%s once more: %v, %d calls more", what, err, calls.Load()-made)
		}
	}
}

// Kept is only what somebody was refused, for a while and up to a size: a call
// within the limit is made anew each time.
func TestWhatIsKept(t *testing.T) {
	_, far := roots(t)
	film := filepath.Join(far, "film.mkv")
	calls := slow(t, 0, every)
	for range 3 {
		if _, err := Stat(bg, film); err != nil {
			t.Fatal(err)
		}
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("%d calls for three stats", n)
	}

	was, wasBytes := keepLate, keepBytes
	t.Cleanup(func() { keepLate, keepBytes = was, wasBytes })
	refused := func() *root {
		SetRoots([]string{filepath.Join(filepath.Dir(far), "near"), far})
		calls = slow(t, short*3/2, func(_ string, n int32) bool { return n == 1 })
		if _, err := ReadFile(bg, film); !errors.Is(err, ErrAway) {
			t.Fatal(err)
		}
		r := rootOf(film)
		eventually(t, "the read lands", func() bool { return len(r.slots) == 0 })
		return r
	}
	held := func(r *root) (flights int, bytes int64) {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.flights), r.kept
	}
	keepLate = short / 2
	r := refused()
	if n, b := held(r); n != 2 || b != 8 {
		t.Errorf("%d kept of %d bytes, want the read and its stat", n, b)
	}
	eventually(t, "it is let go", func() bool { n, b := held(r); return n == 0 && b == 0 })
	keepBytes = 7
	if n, b := held(refused()); n != 0 || b != 0 {
		t.Errorf("%d kept of %d bytes, over the size", n, b)
	}
}

// What a cache is given (Load) it is given once, also when everybody who asked
// was refused by then.
func TestALateLoadReachesTheCache(t *testing.T) {
	_, far := roots(t)
	film := filepath.Join(far, "film.mkv")
	slow(t, short*3/2, func(_ string, n int32) bool { return n == 1 })
	var kept atomic.Int32
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := Load(bg, film, func(b []byte, st os.FileInfo) {
				if string(b) != "pictures" || st.Size() != 8 {
					t.Errorf("%q of %d", b, st.Size())
				}
				kept.Add(1)
			})
			if !errors.Is(err, ErrAway) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	eventually(t, "the cache has it", func() bool { return kept.Load() == 1 })
	time.Sleep(short / 2)
	if n := kept.Load(); n != 1 {
		t.Errorf("given %d times", n)
	}
	// The cache asks whether the file is still that one: the read knows.
	calls := slow(t, 0, every)
	if st, err := Stat(bg, film); err != nil || st.Size() != 8 || calls.Load() != 0 {
		t.Errorf("its stat: %v in %d calls", err, calls.Load())
	}
}

// For a caller that has left no call is made, neither when it asks nor when its
// call's turn comes.
func TestForACallerThatLeftNothingIsCalled(t *testing.T) {
	_, far := roots(t)
	t.Cleanup(SetLimit(time.Minute))
	a := newAway(t, far)
	film := filepath.Join(far, "film.mkv")
	gone, leave := context.WithCancel(bg)
	leave()
	for range 500 {
		if _, err := ReadFile(gone, film); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	}
	time.Sleep(10 * time.Millisecond)
	if n := a.calls.Load(); n != 0 {
		t.Errorf("%d calls for a caller that had left", n)
	}
	a.calls.Store(0)

	a.hang()
	for i := range MostHeld {
		go func() { _, _ = Stat(bg, filepath.Join(far, fmt.Sprint(i))) }()
	}
	r := rootOf(far)
	eventually(t, "every slot is taken", func() bool { return a.calls.Load() == MostHeld })
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() { _, err := ReadFile(ctx, film); done <- err }()
	eventually(t, "it waits for one", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return len(r.out) == MostHeld+1 })
	cancel()
	within(t, 5*time.Second, "the caller", func() {
		if err := <-done; !errors.Is(err, context.Canceled) || errors.Is(err, ErrAway) {
			t.Errorf("%v: want the context's error, nothing about the storage", err)
		}
	})
	eventually(t, "its call is dropped", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return len(r.out) == MostHeld })
	a.answer()
	eventually(t, "the others end", func() bool { return len(r.slots) == 0 })
	time.Sleep(10 * time.Millisecond)
	// Each of the others found no file and looked for the mark.
	if n := a.calls.Load(); n != 2*MostHeld {
		t.Errorf("%d calls, want none for who left", n)
	}
}

// Of a late call what it brought is kept, and that the file is not there. Any
// other error is over by the next ask.
func TestWhatOfALateErrorIsKept(t *testing.T) {
	_, far := roots(t)
	seg := filepath.Join(far, "v0", "seg.m4s")
	for _, c := range []struct {
		name        string
		spoil, mend func() error
		late, next  error // what the late read brings, and the ask after mend
	}{
		{"no permission", func() error { return os.Chmod(seg, 0) }, func() error { return os.Chmod(seg, 0o644) }, fs.ErrPermission, nil},
		{"not there", func() error { return os.Remove(seg) }, func() error { return os.WriteFile(seg, []byte("pictures"), 0o644) },
			fs.ErrNotExist, fs.ErrNotExist},
		{"below a file", func() error {
			if err := os.RemoveAll(filepath.Dir(seg)); err != nil {
				return err
			}
			return os.WriteFile(filepath.Dir(seg), nil, 0o644)
		}, func() error {
			if err := os.Remove(filepath.Dir(seg)); err != nil {
				return err
			}
			write(t, seg, []byte("pictures"))
			return nil
		}, syscall.ENOTDIR, syscall.ENOTDIR},
	} {
		if c.late == fs.ErrPermission && os.Geteuid() == 0 {
			continue // root reads a file of mode 0
		}
		write(t, seg, []byte("pictures"))
		SetRoots([]string{filepath.Join(filepath.Dir(far), "near"), far})
		slow(t, short*3/2, func(_ string, n int32) bool { return n == 1 })
		if err := c.spoil(); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadFile(bg, seg); !errors.Is(err, ErrAway) {
			t.Fatalf("%s: %v, want storage-away", c.name, err)
		}
		r := rootOf(seg)
		r.mu.Lock()
		f := r.flights["read "+seg]
		r.mu.Unlock()
		within(t, 5*time.Second, c.name, func() { <-f.done })
		if !errors.Is(f.err, c.late) {
			t.Fatalf("%s: the late read brought %v", c.name, f.err)
		}
		if err := c.mend(); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadFile(bg, seg); !errors.Is(err, c.next) {
			t.Errorf("%s, asked again with the file well: %v, want %v", c.name, err, c.next)
		}
	}
}

// A call under way for a tenth of the limit goes on when its last caller leaves
// and is kept, as a refused one is: who gave up asks again. The time counts
// from its slot, not from its last chunk, and one that waits for a slot ends,
// however long it has waited.
func TestAReadUnderWayGoesOnWithoutItsCaller(t *testing.T) {
	_, far := roots(t)
	t.Cleanup(SetLimit(time.Second))
	big := filepath.Join(far, "seg.m4s")
	write(t, big, bytes.Repeat([]byte("x"), 8*chunk))
	calls := slow(t, 40*time.Millisecond, every) // each shorter than a tenth of the limit
	leaving := func() context.Context {
		ctx, cancel := context.WithCancel(bg)
		time.AfterFunc(200*time.Millisecond, cancel)
		return ctx
	}
	if _, err := ReadFile(leaving(), big); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	r := rootOf(big)
	eventually(t, "the read ends", func() bool { return len(r.slots) == 0 })
	b, err := ReadFile(bg, big)
	if n := calls.Load(); err != nil || len(b) != 8*chunk || n != 10 { // the open and nine reads, once
		t.Errorf("asked again: %d bytes, %v, after %d calls in all", len(b), err, n)
	}

	a := newAway(t, far)
	a.hang()
	for i := range MostHeld {
		go func() { _, _ = Stat(bg, filepath.Join(far, fmt.Sprint(i))) }()
	}
	eventually(t, "every slot is taken", func() bool { return a.calls.Load() == MostHeld })
	film := filepath.Join(far, "film.mkv")
	if _, err := ReadFile(leaving(), film); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	r.mu.Lock()
	_, goesOn := r.flights["read "+film]
	r.mu.Unlock()
	if goesOn {
		t.Error("a read that waits for a slot goes on without its caller")
	}
	a.answer()
	eventually(t, "the others end", func() bool { return len(r.slots) == 0 })
}

// A long read that has only begun is not gone on with once who asked for it has
// left.
func TestAReadEndsWithItsCaller(t *testing.T) {
	_, far := roots(t)
	t.Cleanup(SetLimit(time.Minute)) // a tenth of it is long after the third call
	big := filepath.Join(far, "seg.m4s")
	write(t, big, bytes.Repeat([]byte("x"), 8*chunk))
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	calls := new(atomic.Int32)
	t.Cleanup(SetBefore(func(string) {
		if calls.Add(1) == 3 {
			cancel()
			time.Sleep(short / 4)
		}
	}))
	if _, err := ReadFile(ctx, big); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	r := rootOf(big)
	eventually(t, "the read ends", func() bool { return len(r.slots) == 0 })
	if n := calls.Load(); n > 4 {
		t.Errorf("%d calls, two after its caller left", n)
	}
}

// Work that goes on by itself: who waits for it is refused while a read of its
// file is late, however long the rest of it takes; who asks next joins it.
func TestWorkIsWaitedForAsItsReadsAre(t *testing.T) {
	near, _ := roots(t)
	film := filepath.Join(near, "film.mkv")
	slow(t, short*3/2, func(_ string, n int32) bool { return n == 2 })
	var ran atomic.Int32
	work := func(ctx context.Context) (int, error) {
		ran.Add(1)
		defer func() {
			if ctx.Err() != nil {
				t.Error("the work was ended with its caller's refusal")
			}
		}()
		time.Sleep(short * 3 / 2) // no call: nothing is late
		for range 3 {
			if _, err := StatPatiently(film); err != nil {
				return 0, err
			}
		}
		return 7, nil
	}
	t0 := time.Now()
	if _, err := Once(bg, film, "index", work); !errors.Is(err, ErrAway) {
		t.Errorf("%v, want storage-away", err)
	}
	if d := time.Since(t0); d < 2*short {
		t.Errorf("refused after %v: not for a call that was late", d)
	}
	if v, err := Once(bg, film, "index", work); err != nil || v != 7 || ran.Load() != 1 {
		t.Errorf("again: %d, %v, the work ran %d times", v, err, ran.Load())
	}
	if _, err := Once(bg, film, "index", work); err != nil || ran.Load() != 2 {
		t.Errorf("later: %v, the work ran %d times; what it made is not kept here", err, ran.Load())
	}

	done := make(chan struct{})
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if err := Wait(ctx, film, done); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	close(done)
	if err := Wait(bg, film, done); err != nil {
		t.Error(err)
	}

	// Work whose caller has left, not refused, is ended.
	ctx, cancel = context.WithCancel(bg)
	time.AfterFunc(short/4, cancel)
	ended := make(chan struct{})
	if _, err := Once(ctx, film, "", func(ctx context.Context) (int, error) { <-ctx.Done(); close(ended); return 0, ctx.Err() }); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	within(t, 5*time.Second, "work nobody waits for", func() { <-ended })

	// A look at the file that is late is no read of the work's.
	slow(t, short*3/2, every)
	go answers(film)
	done = make(chan struct{})
	time.AfterFunc(short*13/10, func() { close(done) })
	if err := Wait(bg, film, done); err != nil {
		t.Errorf("over a late look: %v", err)
	}
}

// A panic in the work is its error, for all who wait.
func TestAPanicOfTheWorkIsItsError(t *testing.T) {
	near, _ := roots(t)
	within(t, 5*time.Second, "the work", func() {
		if _, err := Once(bg, filepath.Join(near, "film.mkv"), "index", func(context.Context) (int, error) { panic("no") }); err == nil {
			t.Error("no error")
		}
	})
}

// A thousand calls on a root that hangs, half of their callers gone, then the
// root answers: nothing is left of them.
func TestNothingIsLeftOfAThousandHungCalls(t *testing.T) {
	_, far := roots(t)
	for i := range 50 {
		write(t, filepath.Join(far, fmt.Sprint(i)), make([]byte, 3<<20))
	}
	t.Cleanup(SetLimit(50 * time.Millisecond))
	was := keepLate
	keepLate = 10 * time.Millisecond
	t.Cleanup(func() { keepLate = was })
	files := func() int {
		d, err := os.ReadDir("/dev/fd")
		if err != nil {
			t.Skip(err)
		}
		return len(d)
	}
	routines, open := runtime.NumGoroutine(), files()
	a := newAway(t, far)
	a.hang()
	var wg sync.WaitGroup
	for i := range 1000 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := bg
			if i%2 == 0 {
				c, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
				defer cancel()
				ctx = c
			}
			path := filepath.Join(far, fmt.Sprint(i%50))
			switch i % 3 {
			case 0:
				if f, err := Open(path); err == nil {
					_ = f.Close()
				}
			case 1:
				_, _ = ReadFile(ctx, path)
			default:
				_, _ = Stat(ctx, path)
			}
		}()
	}
	within(t, 30*time.Second, "the callers", wg.Wait)
	if n := a.calls.Load(); n > MostHeld {
		t.Errorf("%d calls hung", n)
	}
	a.answer()
	r := rootOf(far)
	eventually(t, "nothing is left", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.slots) == 0 && len(r.out) == 0 && len(r.flights) == 0 && r.kept == 0 &&
			runtime.NumGoroutine() <= routines && files() <= open
	})
}
