package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const short = 200 * time.Millisecond

var bg = context.Background()

// roots names two media roots with a file each and shortens the limit.
func roots(t *testing.T) (near, far string) {
	t.Helper()
	top := t.TempDir()
	near, far = filepath.Join(top, "near"), filepath.Join(top, "far")
	for _, dir := range []string{near, far} {
		write(t, filepath.Join(dir, "film.mkv"), []byte("pictures"))
	}
	write(t, filepath.Join(far, Mark), []byte("{}"))
	SetRoots([]string{near, far})
	restore := SetLimit(short)
	t.Cleanup(func() { restore(); SetRoots(nil) })
	return near, far
}

func write(t *testing.T, file string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, content, 0o644); err != nil {
		t.Fatal(err)
	}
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
		a.calls.Add(1)
		a.mu.Lock()
		held := a.held
		a.mu.Unlock()
		if held != nil {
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

// slow has the calls path matches take d, and counts them all.
func slow(t *testing.T, d time.Duration, match func(path string, n int32) bool) *atomic.Int32 {
	calls := new(atomic.Int32)
	t.Cleanup(SetBefore(func(path string) {
		if match(path, calls.Add(1)) {
			time.Sleep(d)
		}
	}))
	return calls
}

func every(string, int32) bool { return true }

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

// With one media root every function is the plain call: as many at once as are
// asked for, each for as long as it takes, whatever is read besides.
func TestWithOneRootNothingIsLimited(t *testing.T) {
	near, far := roots(t)
	SetRoots([]string{near}, far)
	calls := slow(t, 2*short, every)
	var wg sync.WaitGroup
	t0 := time.Now()
	for i := range 3 * MostHeld {
		wg.Add(1)
		go func() {
			defer wg.Done()
			film := filepath.Join([]string{near, far}[i%2], "film.mkv")
			if _, err := Stat(bg, film); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n, d := calls.Load(), time.Since(t0); n != 3*MostHeld || d > 3*short {
		t.Errorf("%d calls in %v: want each made, all at once", n, d)
	}
	f, err := Open(filepath.Join(near, "film.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.(*os.File); !ok {
		t.Errorf("an open file is a %T", f)
	}
	_ = f.Close()
	gone, leave := context.WithCancel(bg)
	leave()
	if b, err := ReadFile(gone, filepath.Join(near, "film.mkv")); err != nil || string(b) != "pictures" {
		t.Errorf("%q, %v", b, err)
	}
	if Away(near) {
		t.Error("a single root is away")
	}
	calls.Store(0)
	if err := Run(bg, sleeping(bg, 2*short), filepath.Join(near, "film.mkv"), nil); err != nil || calls.Load() != 0 {
		t.Errorf("a tool: %v, looked after with %d calls", err, calls.Load())
	}
}

// A call of a root that hangs is given up after the limit, and the other root
// answers. Back, the root serves again.
func TestAHungRootIsGivenUpAndComesBack(t *testing.T) {
	near, far := roots(t)
	a := newAway(t, far)
	film := filepath.Join(far, "film.mkv")
	if _, err := Stat(bg, film); err != nil {
		t.Fatalf("before: %v", err)
	}
	a.hang()
	within(t, 5*time.Second, "the first call", func() {
		t0 := time.Now()
		_, err := ReadFile(bg, film)
		if !errors.Is(err, ErrAway) {
			t.Errorf("a hung root: %v, want storage-away", err)
		}
		if d := time.Since(t0); d < short || d > 2*short {
			t.Errorf("given up after %v, want the limit", d)
		}
	})
	if b, err := ReadFile(bg, filepath.Join(near, "film.mkv")); err != nil || string(b) != "pictures" {
		t.Errorf("the other root: %q, %v", b, err)
	}
	if Away(film) {
		t.Error("away after one limit")
	}
	eventually(t, "the root is away", func() bool { return Away(film) })
	if Away(filepath.Join(near, "film.mkv")) {
		t.Error("the other root is away")
	}
	a.answer()
	eventually(t, "the root comes back", func() bool { return !Away(film) })
	if b, err := ReadFile(bg, film); err != nil || string(b) != "pictures" {
		t.Errorf("back: %q, %v", b, err)
	}
}

// A call that is late refuses no other: another file of the root, and another
// call on the same file, are answered.
func TestALateCallRefusesNoOther(t *testing.T) {
	_, far := roots(t)
	film := filepath.Join(far, "film.mkv")
	write(t, filepath.Join(far, "other.mkv"), []byte("sound"))
	held := make(chan struct{})
	defer close(held)
	var once atomic.Bool
	t.Cleanup(SetBefore(func(string) {
		if once.CompareAndSwap(false, true) {
			<-held
		}
	}))
	if _, err := Stat(bg, film); !errors.Is(err, ErrAway) {
		t.Fatalf("the late call: %v", err)
	}
	for what, call := range map[string]func() error{
		"another file":              func() error { _, err := Stat(bg, filepath.Join(far, "other.mkv")); return err },
		"another call on that file": func() error { _, err := ReadFile(bg, film); return err },
		"work that reads that file": func() error { _, err := StatPatiently(film); return err },
	} {
		if err := call(); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// Of one root no more than MostHeld calls hang, however many are asked for;
// every one of them is refused, once all are late at once, and the other root
// is not held up.
func TestOfOneRootNoMoreThanMostHeldCallsHang(t *testing.T) {
	near, far := roots(t)
	a := newAway(t, far)
	a.hang()
	var wg sync.WaitGroup
	for i := range 3 * MostHeld {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Stat(bg, filepath.Join(far, fmt.Sprint(i))); !errors.Is(err, ErrAway) {
				t.Errorf("call %d: %v", i, err)
			}
		}()
	}
	within(t, 5*time.Second, "the calls", wg.Wait)
	if n := a.calls.Load(); n != MostHeld {
		t.Errorf("%d calls hang, want %d", n, MostHeld)
	}
	t0 := time.Now()
	if _, err := Stat(bg, filepath.Join(far, "another")); !errors.Is(err, ErrAway) || time.Since(t0) >= short/2 {
		t.Errorf("beyond that: %v after %v, want storage-away at once", err, time.Since(t0))
	}
	if _, err := Stat(bg, filepath.Join(near, "film.mkv")); err != nil {
		t.Errorf("the other root: %v", err)
	}
	a.answer()
	eventually(t, "the root comes back", func() bool {
		_, err := Stat(bg, filepath.Join(far, "film.mkv"))
		return err == nil
	})
}

// Calls that are slow and return are no root that is away: those waiting for a
// place are not refused while others come back, however long that takes.
func TestSlowCallsWaitForAPlaceAndAreNotRefused(t *testing.T) {
	near, _ := roots(t)
	slow(t, short*6/10, every)
	for i := range 3 * MostHeld {
		write(t, filepath.Join(near, fmt.Sprint(i)), nil)
	}
	var wg sync.WaitGroup
	t0 := time.Now()
	for i := range 3 * MostHeld {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Stat(bg, filepath.Join(near, fmt.Sprint(i))); err != nil {
				t.Error(err)
			}
		}()
	}
	within(t, 10*time.Second, "the calls", wg.Wait)
	if d := time.Since(t0); d <= short {
		t.Errorf("%v: no call waited past the limit, so this shows nothing", d)
	}
}

// A file missing under a further root is missing only when the root's own mark
// is there. A file that is there costs no look at it, and the first root has
// none.
func TestAFileMissingUnderARootWithoutItsMarkIsAway(t *testing.T) {
	near, far := roots(t)
	calls := slow(t, 0, every)
	ask := func(path string) (error, int32) {
		calls.Store(0)
		_, err := Stat(bg, path)
		return err, calls.Load()
	}
	if err, n := ask(filepath.Join(far, "film.mkv")); err != nil || n != 1 {
		t.Errorf("a file that is there: %v in %d calls", err, n)
	}
	if err, n := ask(filepath.Join(far, "none")); !errors.Is(err, os.ErrNotExist) || n != 2 {
		t.Errorf("a missing file, the mark there: %v in %d calls", err, n)
	}
	if err := os.Remove(filepath.Join(far, Mark)); err != nil {
		t.Fatal(err)
	}
	if err, _ := ask(filepath.Join(far, "none")); !errors.Is(err, ErrAway) {
		t.Errorf("a missing file, no mark: %v", err)
	}
	for what, call := range map[string]func() error{
		"links": func() error { _, err := EvalSymlinks(bg, filepath.Join(far, "none")); return err },
		"read":  func() error { _, err := ReadFile(bg, filepath.Join(far, "none")); return err },
		"open":  func() error { _, err := Open(filepath.Join(far, "none")); return err },
	} {
		if err := call(); !errors.Is(err, ErrAway) {
			t.Errorf("%s, no mark: %v", what, err)
		}
	}
	if err, n := ask(filepath.Join(near, "none")); !errors.Is(err, os.ErrNotExist) || n != 1 {
		t.Errorf("under the first root: %v in %d calls", err, n)
	}
}

// Every further root adds a place to a pool, and one root holds at most as many
// as the pool has: alone it has what it had, and what a hung one holds leaves
// the others theirs.
func TestARootHoldsAPoolsPlacesAndNoMore(t *testing.T) {
	near, far := roots(t)
	pool := make(chan struct{}, 2)
	take := func(root string) (func(), error) {
		ctx, cancel := context.WithTimeout(bg, 20*time.Millisecond)
		defer cancel()
		return Place(ctx, "pool", pool, filepath.Join(root, "film.mkv"))
	}
	fill := func(root string) (held []func()) {
		for {
			release, err := take(root)
			if err != nil {
				return held
			}
			held = append(held, release)
		}
	}
	free := func(held []func()) {
		for _, release := range held {
			release()
		}
	}
	for range 2 { // what was given back is there again
		one := fill(far)
		other := fill(near)
		if len(one) != 2 || len(other) != 1 {
			t.Errorf("one root holds %d places of 2, the other then %d", len(one), len(other))
		}
		free(one)
		if more := fill(near); len(more) != 1 {
			t.Errorf("%d more places for a root that holds one", len(more))
		} else {
			free(more)
		}
		free(other)
	}
	SetRoots([]string{near}, far)
	if one := fill(far); len(one) != 2 {
		t.Errorf("with one root %d places of 2", len(one))
	} else {
		free(one)
	}
}

// The places a hung root's work holds are waited for as long as a call is, not
// until that work ends.
func TestAPlaceOfAHungRootIsNotWaitedForForever(t *testing.T) {
	_, far := roots(t)
	a := newAway(t, far)
	pool := make(chan struct{}, 1)
	film := filepath.Join(far, "film.mkv")
	release, err := Place(bg, "pool", pool, film)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	got := make(chan error, 1)
	go func() { _, err := Place(bg, "pool", pool, film); got <- err }()
	select {
	case err := <-got:
		t.Fatalf("while the root answers: %v", err)
	case <-time.After(2 * short):
	}
	a.hang()
	go func() { _, _ = Stat(bg, film) }()
	within(t, 5*time.Second, "the place", func() {
		if err := <-got; !errors.Is(err, ErrAway) {
			t.Errorf("once it does not: %v", err)
		}
	})
}

// A root named through a link is the same root by the folder's own name, and a
// folder read besides the media roots is the first one's.
func TestWhichRootAFileIsCountedFor(t *testing.T) {
	near, far := roots(t)
	SetRoots([]string{near, far + "-link"}, near+"-store")
	Alias(far, far+"-link")
	for path, want := range map[string]string{
		filepath.Join(far, "film.mkv"):           far + "-link",
		filepath.Join(far+"-link", "film.mkv"):   far + "-link",
		filepath.Join(near+"-store", "film.mkv"): near,
		far + "-other/film.mkv":                  "",
	} {
		if got := Root(path); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}
