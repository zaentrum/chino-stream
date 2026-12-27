package play

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/zaentrum/live-worker/api"

	"github.com/zaentrum/chino-stream/internal/catalog"
)

// held is a fake worker whose subtitle calls are not answered until release.
type held struct {
	*fakeWorker
	release func()

	mu           sync.Mutex
	now, most    int
	bySource     map[string]int
	mostOfSource int
}

func heldWorker(t *testing.T) *held {
	t.Helper()
	h := &held{fakeWorker: newFakeWorker(t), bySource: map[string]int{}}
	gate := make(chan struct{})
	var once sync.Once
	h.release = func() { once.Do(func() { close(gate) }) }
	// Before the server closes, which waits for its calls.
	t.Cleanup(h.release)
	h.set(func(f *fakeWorker) {
		f.answer = func(c workerCall) (int, api.ErrorBody) {
			h.mu.Lock()
			h.now++
			h.most = max(h.most, h.now)
			h.bySource[c.sub.Source.Path]++
			h.mostOfSource = max(h.mostOfSource, h.bySource[c.sub.Source.Path])
			h.mu.Unlock()
			<-gate
			// A moment more, so that calls made side by side are seen so.
			time.Sleep(20 * time.Millisecond)
			h.mu.Lock()
			h.now--
			h.bySource[c.sub.Source.Path]--
			h.mu.Unlock()
			return 0, api.ErrorBody{}
		}
	})
	return h
}

// subtitled is a Handler of the original at src with the subtitle jobs jobs,
// which a test ends.
func subtitled(t *testing.T, kat *catalog.Client, root string, live *LiveWorker) *Handler {
	t.Helper()
	jobs := NewSubtitleJobs()
	jobs.wait = 10 * time.Second
	t.Cleanup(jobs.Close)
	return &Handler{Catalog: kat, MediaRoot: root, CacheDir: t.TempDir(), Live: live, Subtitles: jobs}
}

// askSubtitle asks h for path until ctx ends.
func askSubtitle(ctx context.Context, h *Handler, path string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Get("/api/play/{itemId}/subtitles/{streamIndex}.vtt", h.EmbeddedSubtitle)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
	return w
}

// asked sends a request and gives its answer when there is one.
func asked(ctx context.Context, h *Handler, path string) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- askSubtitle(ctx, h, path) }()
	return done
}

func answered(t *testing.T, c <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case w := <-c:
		return w
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
		return nil
	}
}

// until waits for ok.
func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("no %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func isDocument(t *testing.T, w *httptest.ResponseRecorder, what string) {
	t.Helper()
	if w.Code != 200 || !strings.HasPrefix(w.Body.String(), "WEBVTT") {
		t.Errorf("%s: %d %q", what, w.Code, w.Body)
	}
}

func isLater(t *testing.T, w *httptest.ResponseRecorder, what string) {
	t.Helper()
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s: %d, Retry-After %q, Cache-Control %q; want 503, 5, no-store", what, w.Code,
			w.Header().Get("Retry-After"), w.Header().Get("Cache-Control"))
	}
}

// A request that is cut off leaves its job running: the next one gets what it
// made, and the worker was asked once.
func TestASubtitleJobOutlivesItsRequest(t *testing.T) {
	captureLog(t)
	fw := heldWorker(t)
	root, src := mediaFile(t, "film.mkv")
	h := subtitled(t, fakeKatalog(t, src), root, fw.live(LiveWorkerOn))
	ctx, cut := context.WithCancel(context.Background())
	first := asked(ctx, h, "/api/play/i1/subtitles/0.vtt")
	until(t, "call", func() bool { return len(fw.got("/v1/subtitle")) == 1 })
	cut()
	answered(t, first)
	// Long enough for a job that ends with its request to have ended.
	time.Sleep(100 * time.Millisecond)
	second := asked(context.Background(), h, "/api/play/i1/subtitles/0.vtt")
	time.Sleep(100 * time.Millisecond)
	fw.release()
	isDocument(t, answered(t, second), "the next request")
	isDocument(t, askSubtitle(context.Background(), h, "/api/play/i1/subtitles/0.vtt"), "one after it")
	if n := len(fw.got("/v1/subtitle")); n != 1 {
		t.Errorf("the worker was asked %d times", n)
	}
}

// A request is not kept past its wait: it is told to come again, and then the
// document is there.
func TestASubtitleStillBeingMadeIsAnsweredLater(t *testing.T) {
	captureLog(t)
	fw := heldWorker(t)
	root, src := mediaFile(t, "film.mkv")
	h := subtitled(t, fakeKatalog(t, src), root, fw.live(LiveWorkerOn))
	h.Subtitles.wait = 100 * time.Millisecond
	t0 := time.Now()
	isLater(t, askSubtitle(context.Background(), h, "/api/play/i1/subtitles/0.vtt?t=40"), "while the worker reads")
	isLater(t, askSubtitle(context.Background(), h, "/api/play/i1/subtitles/0.vtt?t=40"), "again")
	if d := time.Since(t0); d > 3*time.Second {
		t.Errorf("two requests took %s", d)
	}
	fw.release()
	h.Subtitles.wait = 5 * time.Second
	w := askSubtitle(context.Background(), h, "/api/play/i1/subtitles/0.vtt?t=40")
	isDocument(t, w, "when it is made")
	if cc := w.Header().Get("Cache-Control"); cc != "public, max-age=300" {
		t.Errorf("Cache-Control %q", cc)
	}
	if n := len(fw.got("/v1/subtitle")); n != 1 {
		t.Errorf("the worker was asked %d times", n)
	}
}

func TestTwoRequestsForOneSubtitleAtOnce(t *testing.T) {
	captureLog(t)
	fw := heldWorker(t)
	root, src := mediaFile(t, "film.mkv")
	h := subtitled(t, fakeKatalog(t, src), root, fw.live(LiveWorkerOn))
	a := asked(context.Background(), h, "/api/play/i1/subtitles/0.vtt")
	b := asked(context.Background(), h, "/api/play/i1/subtitles/0.vtt")
	time.Sleep(150 * time.Millisecond)
	fw.release()
	isDocument(t, answered(t, a), "one")
	isDocument(t, answered(t, b), "the other")
	if n := len(fw.got("/v1/subtitle")); n != 1 {
		t.Errorf("the worker was asked %d times", n)
	}
}

// katalogOf answers /api/v1/items/<id>/asset with the item's file.
func katalogOf(t *testing.T, files map[string]string) *catalog.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for id, path := range files {
			if strings.Contains(r.URL.Path, "/"+id+"/") && strings.HasSuffix(r.URL.Path, "/asset") {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"path": path, "isPrimary": true})
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return catalog.New(srv.URL)
}

// One job at a time reads an original, and no more jobs run than the worker
// has slots for: one where it has none of its own for subtitles, since those
// slots are the ones audio is made in.
func TestSubtitleJobsTakeTurns(t *testing.T) {
	for name, tc := range map[string]struct {
		slots, most int
		long        bool
	}{
		"a worker with subtitle slots": {slots: 2, most: 2, long: true},
		"an older worker":              {slots: 0, most: 1},
	} {
		t.Run(name, func(t *testing.T) {
			captureLog(t)
			fw := heldWorker(t)
			fw.set(func(f *fakeWorker) { f.subSlots = tc.slots })
			root, a := mediaFile(t, "a.mkv")
			files := map[string]string{"i1": a}
			for id, name := range map[string]string{"i2": "b.mkv", "i3": "c.mkv"} {
				p := filepath.Join(root, name)
				if err := os.WriteFile(p, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				files[id] = p
			}
			h := subtitled(t, katalogOf(t, files), root, fw.live(LiveWorkerOn))
			var all []<-chan *httptest.ResponseRecorder
			for id := range files {
				for _, stream := range []string{"0", "1"} {
					all = append(all, asked(context.Background(), h, "/api/play/"+id+"/subtitles/"+stream+".vtt"))
				}
			}
			until(t, "calls", func() bool { return len(fw.got("/v1/subtitle")) >= tc.most })
			// Time for a call that should wait to be made all the same.
			time.Sleep(200 * time.Millisecond)
			if n := len(fw.got("/v1/subtitle")); n != tc.most {
				t.Errorf("%d calls at once, want %d", n, tc.most)
			}
			fw.release()
			for _, c := range all {
				isDocument(t, answered(t, c), "a track")
			}
			fw.mu.Lock()
			defer fw.mu.Unlock()
			if fw.most != tc.most || fw.mostOfSource != 1 {
				t.Errorf("%d calls at once (want %d), %d of one original (want 1)", fw.most, tc.most, fw.mostOfSource)
			}
			calls := fw.got("/v1/subtitle")
			if len(calls) != 6 {
				t.Errorf("%d calls, want 6", len(calls))
			}
			for _, c := range calls {
				d := time.Duration(c.sub.DeadlineMs) * time.Millisecond
				if tc.long && (d < 29*time.Minute || d > 30*time.Minute) || !tc.long && (d < 100*time.Second || d > 120*time.Second) {
					t.Errorf("a deadline of %s", d)
				}
			}
		})
	}
}

// documents asks jobs for documents of originals by hand: their jobs take
// turns of atOnce, note their names in made and end when release is closed.
type documents struct {
	jobs    *SubtitleJobs
	dir     string
	atOnce  int
	release chan struct{}

	mu   sync.Mutex
	made []string
}

func newDocuments(t *testing.T, atOnce int) *documents {
	t.Helper()
	d := &documents{jobs: NewSubtitleJobs(), dir: t.TempDir(), atOnce: atOnce, release: make(chan struct{})}
	d.jobs.wait = time.Millisecond
	t.Cleanup(d.jobs.Close)
	return d
}

// ask asks for the document name of the original source. A job of a held
// original ends only on release; another's at once.
func (d *documents) ask(source, name string, held bool) error {
	file := filepath.Join(d.dir, name+".vtt")
	return d.jobs.do(context.Background(), subtitleWork{file: file, source: source, label: name, atOnce: d.atOnce,
		limit: time.Minute, make: func(ctx context.Context) error {
			if held {
				select {
				case <-d.release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			d.mu.Lock()
			d.made = append(d.made, name)
			d.mu.Unlock()
			return os.WriteFile(file, []byte("WEBVTT\n\n"), 0o644)
		}})
}

func (d *documents) done() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.made...)
}

// Any number of positions asked of one original leaves the jobs free for
// others: another title's document is made while they wait.
func TestOneOriginalDoesNotFillTheSubtitleJobs(t *testing.T) {
	captureLog(t)
	d := newDocuments(t, 2)
	for i := range 3 * subtitlePending {
		_ = d.ask("a.mkv", fmt.Sprintf("a%d", i), true)
	}
	_ = d.ask("b.mkv", "b", false)
	until(t, "document of another title", func() bool { return len(d.done()) == 1 })
	if made := d.done(); made[0] != "b" {
		t.Errorf("made %v", made)
	}
	close(d.release)
	until(t, "the held jobs", func() bool { return len(d.done()) == 1+subtitlePendingPerSource })
	time.Sleep(50 * time.Millisecond)
	if n := len(d.done()); n != 1+subtitlePendingPerSource {
		t.Errorf("%d documents, want those of %d jobs of one original and one more", n, subtitlePendingPerSource)
	}
	// The original's share is free again.
	_ = d.ask("a.mkv", "later", false)
	until(t, "a later document", func() bool { return slices.Contains(d.done(), "later") })
}

// Waiting jobs have their turns in the order they came.
func TestSubtitleJobsRunInTheOrderTheyCame(t *testing.T) {
	captureLog(t)
	d := newDocuments(t, 1)
	var want []string
	for i := range 8 {
		for _, source := range []string{"a", "b", "c"} {
			name := fmt.Sprintf("%s%d", source, i)
			want = append(want, name)
			_ = d.ask(source+".mkv", name, true)
		}
	}
	close(d.release)
	until(t, "documents", func() bool { return len(d.done()) == len(want) })
	if made := d.done(); !slices.Equal(made, want) {
		t.Errorf("made in the order %v", made)
	}
}

// A job that failed is not remembered: the next request makes another.
func TestAFailedSubtitleJobIsMadeAgain(t *testing.T) {
	captureLog(t)
	fw := newFakeWorker(t)
	fail := true
	fw.set(func(f *fakeWorker) {
		f.answer = func(workerCall) (int, api.ErrorBody) {
			if fail {
				fail = false
				return 502, api.ErrorBody{Error: "the worker failed", Class: api.ClassInternal}
			}
			return 0, api.ErrorBody{}
		}
	})
	root, src := mediaFile(t, "film.mkv")
	h := subtitled(t, fakeKatalog(t, src), root, fw.live(LiveWorkerOn))
	if w := askSubtitle(context.Background(), h, "/api/play/i1/subtitles/0.vtt"); w.Code != 502 {
		t.Errorf("a failed job: %d", w.Code)
	}
	isDocument(t, askSubtitle(context.Background(), h, "/api/play/i1/subtitles/0.vtt"), "the next request")
	if n := len(fw.got("/v1/subtitle")); n != 2 {
		t.Errorf("the worker was asked %d times", n)
	}
}

// Shutdown ends the jobs: a request waiting is told to come again, and no more
// are begun.
func TestSubtitleJobsEndAtShutdown(t *testing.T) {
	captureLog(t)
	fw := heldWorker(t)
	root, src := mediaFile(t, "film.mkv")
	h := subtitled(t, fakeKatalog(t, src), root, fw.live(LiveWorkerOn))
	running := asked(context.Background(), h, "/api/play/i1/subtitles/0.vtt")
	until(t, "call", func() bool { return len(fw.got("/v1/subtitle")) == 1 })
	waiting := asked(context.Background(), h, "/api/play/i1/subtitles/1.vtt")
	time.Sleep(100 * time.Millisecond)
	t0 := time.Now()
	h.Subtitles.Close()
	if d := time.Since(t0); d > 3*time.Second {
		t.Errorf("Close took %s", d)
	}
	isLater(t, answered(t, running), "the request of the running job")
	isLater(t, answered(t, waiting), "the request of the waiting one")
	isLater(t, askSubtitle(context.Background(), h, "/api/play/i1/subtitles/2.vtt"), "one after Close")
	if n := len(fw.got("/v1/subtitle")); n != 1 {
		t.Errorf("the worker was asked %d times", n)
	}
}

// ffmpeg's extractions, without the live worker, are jobs the same way.
func TestAnExtractionOutlivesItsRequestAndEndsAtShutdown(t *testing.T) {
	captureLog(t)
	state := t.TempDir()
	ran := func() int { b, _ := os.ReadFile(filepath.Join(state, "ran")); return strings.Count(string(b), "\n") }
	// It writes its document once <state>/go is there.
	ffmpeg := fakeBin(t, "ffmpeg", `echo run >>'`+state+`/ran'
while [ ! -e '`+state+`/go' ]; do sleep 0.02; done
printf 'WEBVTT\n\n00:01.000 --> 00:02.000\none\n\n'`)
	root, src := mediaFile(t, "film.mkv")
	h := subtitled(t, fakeKatalog(t, src), root, nil)
	h.FFmpegBin = ffmpeg
	ctx, cut := context.WithCancel(context.Background())
	first := asked(ctx, h, "/api/play/i1/subtitles/0.vtt")
	until(t, "run", func() bool { return ran() == 1 })
	cut()
	answered(t, first)
	time.Sleep(100 * time.Millisecond)
	second := asked(context.Background(), h, "/api/play/i1/subtitles/0.vtt")
	if err := os.WriteFile(filepath.Join(state, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	isDocument(t, answered(t, second), "the next request")
	if n := ran(); n != 1 {
		t.Errorf("ffmpeg ran %d times", n)
	}

	// An extraction that does not end by itself ends with the jobs.
	h.FFmpegBin = fakeBin(t, "ffmpeg", `echo run >>'`+state+`/ran'
exec sleep 60`)
	hung := asked(context.Background(), h, "/api/play/i1/subtitles/1.vtt")
	until(t, "second run", func() bool { return ran() == 2 })
	t0 := time.Now()
	h.Subtitles.Close()
	if d := time.Since(t0); d > 3*time.Second {
		t.Errorf("Close took %s", d)
	}
	isLater(t, answered(t, hung), "the request of the hung extraction")
	if left, _ := filepath.Glob(filepath.Join(h.CacheDir, "*", "*", "*.tmp")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}
