package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func sleeping(ctx context.Context, d time.Duration) *exec.Cmd {
	return exec.CommandContext(ctx, "sleep", fmt.Sprintf("%.2f", d.Seconds()))
}

// A tool is ended when its input's root is away: awayLooks looks in a row
// without an answer. One that only runs long is not, nor one of whose looks
// some are late.
func TestAToolIsEndedOnlyWhenItsRootIsAway(t *testing.T) {
	near, far := roots(t)
	if err := Run(bg, sleeping(bg, 4*short), filepath.Join(near, "film.mkv"), nil); err != nil {
		t.Errorf("a long run: %v", err)
	}
	// Each look but every third takes one and a half limits: two in a row go
	// unanswered.
	slow(t, short*3/2, func(_ string, n int32) bool { return n%2 == 1 })
	if err := Run(bg, sleeping(bg, 8*short), filepath.Join(far, "film.mkv"), nil); err != nil {
		t.Errorf("a run on a slow root: %v", err)
	}
	a := newAway(t, far)
	a.hang()
	t0 := time.Now()
	within(t, 5*time.Second, "a run on a hung root", func() {
		cmd := sleeping(bg, time.Minute)
		if err := Run(bg, cmd, filepath.Join(far, "film.mkv"), nil); !errors.Is(err, ErrAway) || cmd.ProcessState == nil {
			t.Errorf("a run on a hung root: %v, ended: %v", err, cmd.ProcessState)
		}
	})
	if d := time.Since(t0); d < awayLooks*short {
		t.Errorf("ended after %v, before %d looks", d, awayLooks)
	}
	if n := a.calls.Load(); n != 1 {
		t.Errorf("%d looks hang, want one", n)
	}
	// A tool that reads no file of a root is not looked after.
	if err := Run(bg, sleeping(bg, 4*short), "", nil); err != nil {
		t.Errorf("without an input: %v", err)
	}
}

// Calls of a root that are all late refuse a look no sooner than a hung one.
func TestARefusalEndsNoTool(t *testing.T) {
	_, far := roots(t)
	held := make(chan struct{})
	film := filepath.Join(far, "film.mkv")
	t.Cleanup(SetBefore(func(path string) {
		if path != film {
			<-held
		}
	}))
	var wg sync.WaitGroup
	for i := range MostHeld {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = Stat(bg, filepath.Join(far, fmt.Sprint(i))) }()
	}
	wg.Wait() // every slot has a call over the limit
	time.AfterFunc(2*short, func() { close(held) })
	if err := Run(bg, sleeping(bg, 4*short), film, nil); err != nil {
		t.Errorf("%v: its root answered again before three looks", err)
	}
}

// A run ended by its deadline is its root's failure when the root does not
// answer then.
func TestARunEndedByItsDeadline(t *testing.T) {
	near, far := roots(t)
	a := newAway(t, far)
	a.hang()
	for path, away := range map[string]bool{filepath.Join(far, "film.mkv"): true, filepath.Join(near, "film.mkv"): false} {
		ctx, cancel := context.WithTimeout(bg, short/2)
		if err := Run(ctx, sleeping(ctx, time.Minute), path, nil); err == nil || errors.Is(err, ErrAway) != away {
			t.Errorf("%s: %v, want storage-away: %v", path, err, away)
		}
		cancel()
	}
}

// A process that a kill does not end, its read being the kernel's, is waited
// for no longer than the limit after it, and heard by nobody then.
func TestAProcessThatAKillDoesNotEndIsLeft(t *testing.T) {
	_, far := roots(t)
	film := filepath.Join(far, "film.mkv")
	for _, why := range []string{"its root is away", "its caller left"} {
		ctx, cancel := context.WithCancel(bg)
		cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 1.5; echo late")
		cmd.Cancel = func() error { return nil } // the kill that does nothing
		var said bytes.Buffer
		cmd.Stdout = &said
		if why == "its root is away" {
			a := newAway(t, far)
			a.hang()
		} else {
			t.Cleanup(SetBefore(func(string) {}))
			time.AfterFunc(short, cancel)
		}
		var pid *os.Process
		t0 := time.Now()
		err := Run(ctx, cmd, film, func(p *os.Process) { pid = p })
		if d := time.Since(t0); err == nil || d > 6*short {
			t.Errorf("%s: %v after %v", why, err, d)
		}
		if pid == nil {
			t.Fatal("nobody was told of the process")
		}
		time.Sleep(1700*time.Millisecond - time.Since(t0))
		if said.Len() != 0 {
			t.Errorf("%s: heard %q after it was left", why, said.String())
		}
		cancel()
	}
}
