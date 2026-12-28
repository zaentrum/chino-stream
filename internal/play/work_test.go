package play

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// A request may start work that goes on after its answer: a warm, an encode, a
// read given up. A test that makes a handler with a folder hands it to ownHLS
// or ownPlay: it then ends only once that work has, before the folder goes.
// What a test holds back (a gate, a hung call) it releases in a cleanup
// registered after that, which so runs before the wait.

// workLimit is how long a test's end waits for its handlers' work: far longer
// than any of it takes, on a loaded machine too.
const workLimit = time.Minute

// ownHLS is h with a cache folder, one of the test's unless it has one, its
// background work waited for when the test ends.
func ownHLS(t *testing.T, h *HLSHandler) *HLSHandler {
	t.Helper()
	if h.CacheDir == "" {
		h.CacheDir = t.TempDir()
	}
	t.Cleanup(func() {
		t.Helper()
		ended(t, workLimit, hlsWork(h))
	})
	return h
}

// ownPlay is ownHLS of a Handler. Without an HLS it would make one for each
// request, whose work nobody could wait for: it gets one that is kept.
func ownPlay(t *testing.T, h *Handler) *Handler {
	t.Helper()
	if h.CacheDir == "" {
		h.CacheDir = t.TempDir()
	}
	if h.HLS == nil {
		h.HLS = &HLSHandler{CacheDir: h.CacheDir, FFprobeBin: h.FFprobeBin, Live: h.Live, UseNVENC: h.UseNVENC}
	}
	t.Cleanup(func() {
		t.Helper()
		works := append(hlsWork(h.HLS), liveWork(h.Live)...)
		works = append(works, lookupWork(h.Packages)...)
		if s := h.Subtitles; s != nil {
			s.Close() // its jobs are told to end
			works = append(works, work{"subtitle jobs", &s.wg})
		}
		ended(t, workLimit, works)
	})
	return h
}

// work is one kind of a handler's background work.
type work struct {
	what string
	wg   *sync.WaitGroup
}

// hlsWork is h's, what starts other work before what it starts.
func hlsWork(h *HLSHandler) []work {
	works := []work{
		{"cache warms", &h.warms},
		{"stream copy segments", &h.copyWork},
		{"stream copy plans and late segments", &h.lateWork},
		{"stream copy index builds", &h.streamIndexes.jobs},
		{"window productions", &h.windows.wg},
	}
	return append(append(works, liveWork(h.Live)...), lookupWork(h.Packages)...)
}

func liveWork(lw *LiveWorker) []work {
	if lw == nil {
		return nil
	}
	works := []work{{"live jobs", &lw.flights.wg}}
	if lw.shadow != nil {
		works = append(works, work{"live shadow checks", &lw.shadow.wg})
	}
	return append(works, work{"live readiness checks", &lw.ready.wg})
}

func lookupWork(r *Resolver) []work {
	if r == nil {
		return nil
	}
	return []work{{"package lookups", &r.lookups}}
}

// reporter is what ended tells of a test.
type reporter interface {
	Helper()
	Name() string
	Errorf(format string, args ...any)
}

// ended waits for each of works in turn, limit in all, and fails the test,
// naming it and the work, at the first that has not ended by then.
func ended(t reporter, limit time.Duration, works []work) {
	t.Helper()
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	for _, w := range works {
		done := make(chan struct{})
		go func() {
			w.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-deadline.C:
			t.Errorf("%s: %s still running %v after the test ended", t.Name(), w.what, limit)
			return
		}
	}
}

// reported is a reporter that keeps what it is told.
type reported struct{ said []string }

func (r *reported) Helper()      {}
func (r *reported) Name() string { return "TestThatLeftWork" }
func (r *reported) Errorf(format string, args ...any) {
	r.said = append(r.said, fmt.Sprintf(format, args...))
}

// A test that leaves work behind is reported by its name and the work's.
func TestWorkLeftBehindIsReported(t *testing.T) {
	release := make(chan struct{})
	h := &HLSHandler{}
	h.warm(func() { <-release })

	var r reported
	ended(&r, 10*time.Millisecond, hlsWork(h))
	if len(r.said) != 1 || !strings.Contains(r.said[0], "TestThatLeftWork: cache warms still running") {
		t.Errorf("reported %q", r.said)
	}

	close(release)
	r.said = nil
	ended(&r, workLimit, hlsWork(h))
	if len(r.said) != 0 {
		t.Errorf("after its end: %q", r.said)
	}
}
