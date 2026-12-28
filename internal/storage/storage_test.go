package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const short = 200 * time.Millisecond

// roots names two media roots with a file each and shortens the limit.
func roots(t *testing.T) (near, far string) {
	t.Helper()
	top := t.TempDir()
	near, far = filepath.Join(top, "near"), filepath.Join(top, "far")
	for _, dir := range []string{near, far} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "film.mkv"), []byte("pictures"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	SetRoots([]string{near, far})
	restore := SetLimit(short)
	t.Cleanup(func() { restore(); SetRoots(nil) })
	return near, far
}

// away is a root that stops answering: from hang on, every call under it waits
// until answer. calls counts those that began.
type away struct {
	root  string
	calls atomic.Int32

	mu   sync.Mutex
	held chan struct{} // nil: the root answers
}

func newAway(t *testing.T, root string) *away {
	a := &away{root: root}
	restore := SetBefore(func(path string) {
		if !strings.HasPrefix(path, a.root) {
			return
		}
		a.mu.Lock()
		held := a.held
		a.mu.Unlock()
		if held != nil {
			a.calls.Add(1)
			<-held
		}
	})
	t.Cleanup(func() { a.answer(); restore() })
	return a
}

func (a *away) hang() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.held = make(chan struct{})
}

func (a *away) answer() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.held != nil {
		close(a.held)
		a.held = nil
	}
}

// within runs f and fails the test when it has not returned after d.
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s: still waiting after %v", what, d)
	}
}

// eventually waits until ok, at most five seconds.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: not within 5 s", what)
		}
	}
}

// A call of a root that hangs is given up after the limit, the next for the
// same file at once, and the other root answers. Back, the root serves again.
func TestAHungRootIsGivenUpAndComesBack(t *testing.T) {
	near, far := roots(t)
	a := newAway(t, far)
	film := filepath.Join(far, "film.mkv")
	if _, err := Stat(context.Background(), film); err != nil {
		t.Fatalf("before: %v", err)
	}
	a.hang()
	within(t, 5*time.Second, "the first call", func() {
		t0 := time.Now()
		_, err := ReadFile(context.Background(), film)
		if !errors.Is(err, ErrAway) {
			t.Errorf("a hung root: %v, want storage-away", err)
		}
		if d := time.Since(t0); d < short {
			t.Errorf("given up after %v, under the limit", d)
		}
	})
	t0 := time.Now()
	if _, err := Stat(context.Background(), film); !errors.Is(err, ErrAway) {
		t.Errorf("the same file again: %v", err)
	}
	if d := time.Since(t0); d >= short {
		t.Errorf("the same file again waited %v", d)
	}
	if !Stalled(film) || Stalled(filepath.Join(near, "film.mkv")) {
		t.Errorf("stalled: far %v, near %v", Stalled(film), Stalled(filepath.Join(near, "film.mkv")))
	}
	if b, err := ReadFile(context.Background(), filepath.Join(near, "film.mkv")); err != nil || string(b) != "pictures" {
		t.Errorf("the other root: %q, %v", b, err)
	}
	a.answer()
	eventually(t, "the root comes back", func() bool { return !Stalled(film) })
	if b, err := ReadFile(context.Background(), film); err != nil || string(b) != "pictures" {
		t.Errorf("back: %q, %v", b, err)
	}
}

// A file that blocks in the kernel is given up as well: a FIFO nobody writes
// to keeps its open waiting.
func TestAnOpenThatBlocksIsGivenUp(t *testing.T) {
	near, _ := roots(t)
	fifo := filepath.Join(near, "hung.mkv")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skip("no FIFO here: ", err)
	}
	t.Cleanup(func() { releaseFIFO(fifo) })
	within(t, 5*time.Second, "an open", func() {
		if _, err := Open(context.Background(), fifo); !errors.Is(err, ErrAway) {
			t.Errorf("an open that blocks: %v", err)
		}
	})
}

// releaseFIFO lets the opens of fifo that wait for a writer return.
func releaseFIFO(fifo string) {
	if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		_ = f.Close()
	}
}

// Of one root no more than MostHeld calls hang, however many are asked for;
// every one of them is refused, and the other root is not held up.
func TestOfOneRootNoMoreThanMostHeldCallsHang(t *testing.T) {
	near, far := roots(t)
	a := newAway(t, far)
	a.hang()
	var wg sync.WaitGroup
	for i := range 3 * MostHeld {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Stat(context.Background(), filepath.Join(far, fmt.Sprint(i))); !errors.Is(err, ErrAway) {
				t.Errorf("call %d: %v", i, err)
			}
		}()
	}
	within(t, 5*time.Second, "the calls", wg.Wait)
	if n := a.calls.Load(); n != MostHeld {
		t.Errorf("%d calls hang, want %d", n, MostHeld)
	}
	t0 := time.Now()
	if _, err := Stat(context.Background(), filepath.Join(far, "another")); !errors.Is(err, ErrAway) || time.Since(t0) >= short {
		t.Errorf("beyond that: %v after %v, want storage-away at once", err, time.Since(t0))
	}
	if _, err := Stat(context.Background(), filepath.Join(near, "film.mkv")); err != nil {
		t.Errorf("the other root: %v", err)
	}
	a.answer()
	eventually(t, "the root comes back", func() bool {
		_, err := Stat(context.Background(), filepath.Join(far, "film.mkv"))
		return err == nil
	})
}

// Calls that are slow and return are no root that is away: those waiting for a
// place are not refused while others come back, however long that takes.
func TestSlowCallsWaitForAPlaceAndAreNotRefused(t *testing.T) {
	near, _ := roots(t)
	t.Cleanup(SetBefore(func(string) { time.Sleep(short * 6 / 10) }))
	var wg sync.WaitGroup
	t0 := time.Now()
	for range 3 * MostHeld {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Stat(context.Background(), filepath.Join(near, "film.mkv")); err != nil {
				t.Error(err)
			}
		}()
	}
	within(t, 10*time.Second, "the calls", wg.Wait)
	if d := time.Since(t0); d <= short {
		t.Errorf("%v: no call waited past the limit, so this shows nothing", d)
	}
}

// A file is read a chunk a call, each with a limit of its own: a slow read
// that goes on is not given up.
func TestASlowReadThatGoesOnIsNotGivenUp(t *testing.T) {
	near, _ := roots(t)
	big := filepath.Join(near, "seg.m4s")
	want := bytes.Repeat([]byte("0123456789abcdef"), 3*chunk/16+1)
	if err := os.WriteFile(big, want, 0o644); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	t.Cleanup(SetBefore(func(string) { calls.Add(1); time.Sleep(short * 6 / 10) }))
	t0 := time.Now()
	got, err := ReadFile(context.Background(), big)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%d bytes, %v", len(got), err)
	}
	// open, stat, four chunks
	if n := calls.Load(); n < 6 || time.Since(t0) <= short {
		t.Errorf("%d calls in %v", n, time.Since(t0))
	}
}

// A caller that goes away waits for nothing; its call keeps its place until it
// returns.
func TestACallerThatGoesAwayFreesWhatItHeld(t *testing.T) {
	_, far := roots(t)
	t.Cleanup(SetLimit(time.Minute))
	a := newAway(t, far)
	a.hang()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := Stat(ctx, filepath.Join(far, "film.mkv"))
		done <- err
	}()
	eventually(t, "the call", func() bool { return a.calls.Load() == 1 })
	cancel()
	within(t, 5*time.Second, "the caller", func() {
		if err := <-done; !errors.Is(err, context.Canceled) || errors.Is(err, ErrAway) {
			t.Errorf("%v: want the context's error, nothing about the storage", err)
		}
	})
	r := rootOf(far)
	if n := len(r.slots); n != 1 {
		t.Errorf("%d places held, want the hung call's", n)
	}
	a.answer()
	eventually(t, "its place", func() bool { return len(r.slots) == 0 })
}

// A read that was given up never writes into its caller's buffer later, and
// the file says it was given up.
func TestAReadGivenUpLeavesTheBufferAlone(t *testing.T) {
	near, _ := roots(t)
	a := newAway(t, near)
	opened, err := Open(context.Background(), filepath.Join(near, "film.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	f := opened.(*limited)
	if f.Err() != nil {
		t.Fatal(f.Err())
	}
	a.hang()
	p := []byte("xxxxxxxx")
	if n, err := f.ReadAt(p, 0); n != 0 || !errors.Is(err, ErrAway) {
		t.Fatalf("%d, %v", n, err)
	}
	a.answer()
	eventually(t, "the call", func() bool { return !Stalled(near) })
	if string(p) != "xxxxxxxx" || !errors.Is(f.Err(), ErrAway) {
		t.Errorf("buffer %q, file %v", p, f.Err())
	}
}

// A File reads as an os.File does.
func TestAFileReadsAsAnOSFile(t *testing.T) {
	near, _ := roots(t)
	f, err := Open(context.Background(), filepath.Join(near, "film.mkv"))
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
	if _, err := ReadFile(context.Background(), filepath.Join(near, "none")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// With several roots one takes all of a pool's places but one; with one root,
// or in a pool of one, nothing is taken.
func TestARootTakesAllOfAPoolButOne(t *testing.T) {
	near, far := roots(t)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var releases []func()
	for range 2 {
		release, err := Share(ctx, "pool", 3, filepath.Join(far, "film.mkv"))
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	if _, err := Share(ctx, "pool", 3, filepath.Join(far, "other.mkv")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a third place of three: %v", err)
	}
	if _, err := Share(context.Background(), "pool", 3, filepath.Join(near, "film.mkv")); err != nil {
		t.Errorf("the other root: %v", err)
	}
	releases[0]()
	if _, err := Share(context.Background(), "pool", 3, filepath.Join(far, "other.mkv")); err != nil {
		t.Errorf("after one was given back: %v", err)
	}
	for range 5 {
		if _, err := Share(context.Background(), "one", 1, filepath.Join(far, "film.mkv")); err != nil {
			t.Fatal(err)
		}
	}
	SetRoots([]string{far}, near)
	for range 5 {
		if _, err := Share(context.Background(), "pool", 3, filepath.Join(far, "film.mkv")); err != nil {
			t.Fatal(err)
		}
	}
}

// A root named through a link is the same root by the folder's own name.
func TestAFileNamedByARootsOwnFolderIsTheRoots(t *testing.T) {
	near, far := roots(t)
	SetRoots([]string{near, far + "-link"})
	Alias(far, far+"-link")
	if got, _ := Root(filepath.Join(far, "film.mkv")); got != far+"-link" {
		t.Errorf("%q", got)
	}
	if got, _ := Root(far + "-other/film.mkv"); got != "" {
		t.Errorf("a folder whose name starts with a root's: %q", got)
	}
}

// A tool whose input's root stops answering is killed; one that only runs long
// is not, and neither is one whose root answers when its context's deadline
// ends it.
func TestAToolIsKilledOnlyWhenItsInputsRootDoesNotAnswer(t *testing.T) {
	near, far := roots(t)
	a := newAway(t, far)
	sleep := func(ctx context.Context, d time.Duration) *exec.Cmd {
		return exec.CommandContext(ctx, "sleep", fmt.Sprintf("%.2f", d.Seconds()))
	}
	ctx := context.Background()
	if err := Run(ctx, sleep(ctx, 4*short), filepath.Join(near, "film.mkv")); err != nil {
		t.Errorf("a long run: %v", err)
	}
	a.hang()
	within(t, 5*time.Second, "a run on a hung root", func() {
		if err := Run(ctx, sleep(ctx, time.Minute), filepath.Join(far, "film.mkv")); !errors.Is(err, ErrAway) {
			t.Errorf("a run on a hung root: %v", err)
		}
	})
	a.answer()
	eventually(t, "the root comes back", func() bool { return !Stalled(far) })
	// The deadline ends the run before the open is given up: its answer is
	// waited for.
	a.hang()
	deadline, cancel := context.WithTimeout(ctx, short/2)
	defer cancel()
	if err := Run(deadline, sleep(deadline, time.Minute), filepath.Join(far, "film.mkv")); !errors.Is(err, ErrAway) {
		t.Errorf("ended by its deadline on a hung root: %v", err)
	}
	a.answer()
	deadline2, cancel2 := context.WithTimeout(ctx, short/2)
	defer cancel2()
	if err := Run(deadline2, sleep(deadline2, time.Minute), filepath.Join(near, "film.mkv")); err == nil || errors.Is(err, ErrAway) {
		t.Errorf("ended by its deadline on a root that answers: %v", err)
	}
}
