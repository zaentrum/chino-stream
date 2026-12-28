package play

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zaentrum/live-worker/api"

	"github.com/zaentrum/chino-stream/internal/catalog"
	"github.com/zaentrum/chino-stream/internal/storage"
)

// A media root whose server is away keeps every call on it waiting. These
// tests stand one in: from hang on, each call under a root waits until answer.

type mounts struct {
	calls atomic.Int32 // calls that found their root hung

	mu   sync.Mutex
	hung map[string]chan struct{}
}

// nameRoots names value's media roots as the router does, with the limit given,
// and stands them in.
func nameRoots(t *testing.T, value string, limit time.Duration) *mounts {
	t.Helper()
	m := &mounts{hung: map[string]chan struct{}{}}
	NameRoots(value)
	restoreLimit := storage.SetLimit(limit)
	restoreHook := storage.SetBefore(func(path string) {
		m.mu.Lock()
		var held chan struct{}
		for root, c := range m.hung {
			if strings.HasPrefix(path, root) {
				held = c
			}
		}
		m.mu.Unlock()
		if held != nil {
			m.calls.Add(1)
			<-held
		}
	})
	t.Cleanup(func() {
		m.answer()
		restoreHook()
		restoreLimit()
		storage.SetRoots(nil)
	})
	return m
}

func (m *mounts) hang(root string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hung[root] = make(chan struct{})
}

func (m *mounts) answer() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for root, c := range m.hung {
		close(c)
		delete(m.hung, root)
	}
}

// refusedAway checks that w is the refusal of a file whose root does not answer.
func refusedAway(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != 503 || w.Body.String() != "storage-away\n" || w.Header().Get("Cache-Control") != "no-store" ||
		w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Errorf("%s: %d %q cached %q, want 503 storage-away", what, w.Code, w.Body, w.Header().Get("Cache-Control"))
	}
}

// secondRoot is a further media root beside the library's, with an original and
// the mark of its storage.
func secondRoot(t *testing.T) (root, film string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	film = filepath.Join(root, "film.mkv")
	writeFiles(t, map[string]string{film: "", filepath.Join(root, storage.Mark): "{}"})
	return root, film
}

const awayCaps = "?caps=avc,hvc,aac"

// packagedRoutes are a packaged session's requests: playlists, init and
// segments of the video and audio, a subtitle segment and /info's package.
var packagedRoutes = []string{"master.m3u8" + awayCaps, "v0/playlist.m3u8", "v0/init.mp4", "v0/seg-00001.m4s",
	"v0/seg-00002.m4s", "a1/seg-00001.m4s", "s2/seg-00001.vtt"}

// With one media root the storage is called as if internal/storage were not
// there: every request makes the calls it always made, and each is waited for
// as long as it takes.
func TestWithOneRootTheStorageIsCalledDirectly(t *testing.T) {
	captureLog(t)
	l := stageLibrary(t)
	pkg := l.version(libNew)
	writeFiles(t, map[string]string{filepath.Join(pkg, "subs", "0.vtt"): "WEBVTT\n", filepath.Join(pkg, "subs", "0.srt"): "1\n",
		filepath.Join(pkg, "subs", "0.ass"): assSample})
	NameRoots(l.root)
	t.Cleanup(func() { storage.SetRoots(nil) })
	t.Cleanup(storage.SetLimit(time.Millisecond))
	real, err := filepath.EvalSymlinks(l.root) // a file whose links were followed
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var slow atomic.Bool
	t.Cleanup(storage.SetBefore(func(path string) {
		if strings.HasPrefix(path, l.root) || strings.HasPrefix(path, real) {
			calls.Add(1)
			if slow.Load() {
				time.Sleep(20 * time.Millisecond)
			}
		}
	}))
	h := &HLSHandler{Catalog: catalog.New(l.katalog.srv.URL), Packages: l.packages, MediaRoot: l.root}
	k := newStyledKatalog(t, map[string]map[string]any{
		"/api/v1/subtitles/vtt/asset": {"itemId": libItem, "path": filepath.Join(pkg, "subs", "0.vtt"), "format": "webvtt",
			"styledPath": filepath.Join(pkg, "subs", "0.ass"), "styledFormat": "ass"},
		"/api/v1/subtitles/srt/asset": {"itemId": libItem, "path": filepath.Join(pkg, "subs", "0.srt"), "format": "srt"},
	}, map[string]string{libItem: pkg})
	c := catalog.New(k.URL)
	subs := styledRouter(&Handler{Catalog: c, Packages: NewResolver(c), MediaRoot: l.root})
	p := ownPlay(t, &Handler{Catalog: h.Catalog, Packages: l.packages, MediaRoot: l.root})
	for _, tc := range []struct {
		path         string
		first, again int32
	}{
		{"v0/playlist.m3u8", 7, 3},
		{"v0/seg-00001.m4s", 3, 1},
		{"v0/init.mp4", 1, 1}, // read for the playlist
		{"v0/init.mp4?init=0123456789abcdef", 2, 2},
		{"v0/iframes.m3u8", 2, 2},
		{"s2/seg-00001.vtt", 2, 1},
		{"v0/seg-99999.m4s", 2, 2},
		{"info", 6, 3},
		{"subs/vtt.vtt", 1, 1},
		{"subs/vtt.ass", 4, 4},
		{"subs/srt.vtt", 2, 2},
	} {
		want := 200
		if strings.Contains(tc.path, "99999") {
			want = 404
		}
		for i, n := range []int32{tc.first, tc.again, tc.again} {
			slow.Store(i == 2)
			calls.Store(0)
			var w *httptest.ResponseRecorder
			switch {
			case strings.HasPrefix(tc.path, "subs/"):
				w = fetch(subs, "/api/play/"+tc.path, nil)
			case tc.path == "info":
				w = getPlay(p, "/api/play/"+libItem+"/info"+awayCaps)
			default:
				w = get(h, "/api/play/"+libItem+"/"+tc.path)
			}
			if w.Code != want || calls.Load() != n {
				t.Errorf("%s, request %d: %d in %d calls, want %d in %d", tc.path, i+1, w.Code, calls.Load(), want, n)
			}
		}
	}
}

// A request held to a highest quality asks the package which renditions are
// over it. With the root hung that cannot be read: the refusal is that the
// storage is away, not that the rendition is too tall.
func TestALimitedRequestOnAHungRootIsNotCalledTaller(t *testing.T) {
	captureLog(t)
	l := stageLibrary(t)
	other, _ := secondRoot(t)
	m := nameRoots(t, l.root+":"+other, 250*time.Millisecond)
	h := &HLSHandler{Catalog: catalog.New(l.katalog.srv.URL), Packages: l.packages, MediaRoot: l.root}
	url := "/api/play/" + libItem + "/v0/seg-00001.m4s"
	// Without a limit: the package is known from here on, its record not read.
	if w := get(h, url); w.Code != 200 {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
	m.hang(l.root)
	limited := url + "?max_height=2160"
	answers(t, limited, func() { refusedAway(t, limited, get(h, limited)) })
	m.answer()
	eventuallyServed(t, limited, func() *httptest.ResponseRecorder { return get(h, limited) }, "")
}

// A packaged title whose root stops answering: every request is refused 503
// storage-away, in the middle of a session and at its start, and once the root
// answers again the same requests are served as before.
func TestAPackagedTitleOnAHungRootIsRefusedAndComesBack(t *testing.T) {
	captureLog(t)
	for _, started := range []bool{true, false} {
		l := stageLibrary(t)
		other, _ := secondRoot(t)
		m := nameRoots(t, l.root+":"+other, 250*time.Millisecond)
		// The title keeps no original: the catalog has no asset of it.
		h := &HLSHandler{Catalog: catalog.New(l.katalog.srv.URL), Packages: l.packages, MediaRoot: l.root + ":" + other}
		served := map[string]string{}
		ask := func(route string) *httptest.ResponseRecorder { return get(h, "/api/play/"+libItem+"/"+route) }
		if started {
			for _, route := range packagedRoutes {
				w := ask(route)
				if w.Code != 200 {
					t.Fatalf("%s: %d %q", route, w.Code, w.Body)
				}
				served[route] = w.Body.String()
			}
		}
		m.hang(l.root)
		for _, route := range packagedRoutes {
			answers(t, route, func() { refusedAway(t, route, ask(route)) })
		}
		m.answer()
		for _, route := range packagedRoutes {
			// The calls that hung come back a moment after the root does.
			eventuallyServed(t, route, func() *httptest.ResponseRecorder { return ask(route) }, served[route])
		}
	}
}

// eventuallyServed asks until the answer is 200, with the body want ("": any).
func eventuallyServed(t *testing.T, what string, ask func() *httptest.ResponseRecorder, want string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		w := ask()
		if w.Code == 200 {
			if want != "" && w.Body.String() != want {
				t.Errorf("%s: %q, want %q", what, w.Body, want)
			}
			return
		}
		if w.Code != 503 || time.Now().After(end) {
			t.Errorf("%s: %d %q, want 200", what, w.Code, w.Body)
			return
		}
	}
}

// With one root hung and its requests still waiting, a title of another root is
// served: nothing it needs waits for them.
func TestViewersOfAnotherRootNoticeNothing(t *testing.T) {
	captureLog(t)
	l := stageLibrary(t)
	other, film := secondRoot(t)
	roots := l.root + ":" + other
	m := nameRoots(t, roots, time.Minute)
	packaged := &HLSHandler{Packages: l.packages, MediaRoot: roots}
	m.hang(other)
	original := &HLSHandler{Catalog: fakeKatalog(t, film), MediaRoot: roots, FFprobeBin: probeFFprobe(t, hevcFilm), CacheDir: t.TempDir()}
	ownHLS(t, original)
	var waiting sync.WaitGroup
	for range 3 * storage.MostHeld {
		waiting.Add(1)
		go func() {
			defer waiting.Done()
			get(original, "/api/play/i1/master.m3u8"+awayCaps)
		}()
	}
	for m.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	for _, route := range packagedRoutes {
		answers(t, route, func() {
			if w := get(packaged, "/api/play/"+libItem+"/"+route); w.Code != 200 {
				t.Errorf("%s: %d %q", route, w.Code, w.Body)
			}
		})
	}
	m.answer()
	waiting.Wait()
	waitProductions(t, original)
}

// An original on a root that does not answer: every way to it is refused 503
// storage-away — not "outside the media roots", not a missing file — and a
// package on a root that answers plays instead.
func TestAnOriginalOnAHungRootIsRefused(t *testing.T) {
	captureLog(t)
	l := stageLibrary(t)
	other, film := secondRoot(t)
	roots := l.root + ":" + other
	m := nameRoots(t, roots, 250*time.Millisecond)
	cache := t.TempDir()
	noPackage := newFakeLibrary(t).resolver()
	h := &HLSHandler{Catalog: fakeKatalog(t, film), Packages: noPackage, MediaRoot: roots, FFprobeBin: probeFFprobe(t, hevcFilm),
		CacheDir: cache}
	ownHLS(t, h)
	p := ownPlay(t, &Handler{Catalog: h.Catalog, Packages: noPackage, MediaRoot: roots, FFprobeBin: h.FFprobeBin, CacheDir: cache})
	m.hang(other)
	for _, route := range []string{"master.m3u8" + awayCaps, "video/index.m3u8", "high/0.m4s", "audio/0/0.m4s", "passthrough/0.m4s"} {
		answers(t, route, func() {
			w := get(h, "/api/play/i1/"+route)
			if w.Code != 404 || route == "master.m3u8"+awayCaps { // a route there is none of is chi's 404
				refusedAway(t, route, w)
			}
		})
	}
	for _, route := range []string{"info", "subtitles/0.vtt"} {
		answers(t, route, func() { refusedAway(t, route, getPlay(p, "/api/play/i1/"+route)) })
	}
	answers(t, "a package instead", func() {
		withPackage := &HLSHandler{Catalog: h.Catalog, Packages: l.packages, MediaRoot: roots, FFprobeBin: h.FFprobeBin, CacheDir: cache}
		ownHLS(t, withPackage)
		if w := get(withPackage, "/api/play/"+libItem+"/master.m3u8"+awayCaps); w.Code != 200 {
			t.Errorf("the package: %d %q", w.Code, w.Body)
		}
	})
	m.answer()
	eventuallyServed(t, "the master", func() *httptest.ResponseRecorder { return get(h, "/api/play/i1/master.m3u8"+awayCaps) }, "")
}

// A retired title whose package is on a hung root is not called unplayable.
func TestARetiredTitleOnAHungRootIsNotCalledGone(t *testing.T) {
	captureLog(t)
	l, h, p := retiredLibrary(t, "ffmpeg")
	other, _ := secondRoot(t)
	m := nameRoots(t, l.root+":"+other, 250*time.Millisecond)
	m.hang(l.root)
	answers(t, "a segment", func() { refusedAway(t, "a segment", get(h, "/api/play/"+libItem+"/high/0.m4s")) })
	answers(t, "info", func() { refusedAway(t, "info", getPlay(p, "/api/play/"+libItem+"/info")) })
	answers(t, "a subtitle", func() { refusedAway(t, "a subtitle", getPlay(p, "/api/play/"+libItem+"/subtitles/2.vtt")) })
}

// An encode under way when its original's root stops answering is ended, and
// its request refused.
func TestAnEncodeOfARootThatStopsAnsweringIsEnded(t *testing.T) {
	captureLog(t)
	other, film := secondRoot(t)
	started := filepath.Join(t.TempDir(), "started")
	m := nameRoots(t, t.TempDir()+":"+other, 200*time.Millisecond)
	h := &HLSHandler{Catalog: fakeKatalog(t, film), Packages: newFakeLibrary(t).resolver(), MediaRoot: other,
		FFmpegBin: fakeBin(t, "ffmpeg", "touch '"+started+"'; exec sleep 60"), FFprobeBin: probeFFprobe(t, hevcFilm),
		CacheDir: t.TempDir(), TranscodePreset: "veryfast"}
	ownHLS(t, h)
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() { answered <- get(h, "/api/play/i1/high/0.m4s") }()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("ffmpeg did not start")
		}
	}
	m.hang(other)
	select {
	case w := <-answered:
		refusedAway(t, "the segment", w)
	case <-time.After(10 * time.Second):
		t.Fatal("the run waits for the root")
	}
}

// The titles of one root get every place a pool has, as with one root, and
// those of another still get one, whatever the first root's do with theirs. The
// package store from before the library is the first root's.
func TestOneRootHasAPoolsPlacesAndAnotherAPlaceBesides(t *testing.T) {
	near, far, store := t.TempDir(), t.TempDir(), t.TempDir()
	was := legacyPackageStore
	legacyPackageStore = store
	t.Cleanup(func() { legacyPackageStore = was })
	nameRoots(t, near+":"+far, time.Second)
	for _, pool := range []struct {
		name string
		size int
		take func(ctx context.Context, path string) (func(), error)
	}{
		{"encodes", cap(ffmpegSlots), acquireFFmpegSlot},
		{"warm encodes", cap(warmFFmpegSlots), func(ctx context.Context, path string) (func(), error) {
			return acquireFFmpegSlot(withWarmContext(ctx), path)
		}},
		{"copies", cap(copySlots), func(ctx context.Context, path string) (func(), error) { return acquireCopySlot(ctx, path, false) }},
		{"copies ahead", cap(copyPrefetchSlots), func(ctx context.Context, path string) (func(), error) {
			return acquireCopySlot(ctx, path, true)
		}},
	} {
		take := func(folder string) (func(), bool) {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			release, err := pool.take(ctx, filepath.Join(folder, "film.mkv"))
			return release, err == nil
		}
		for _, first := range []string{near, far} {
			second := map[string]string{near: far, far: near}[first]
			var held []func()
			for i := range pool.size {
				folder := first
				if first == near && i == 0 {
					folder = store
				}
				release, ok := take(folder)
				if !ok {
					t.Fatalf("%s: %d of %d places for one root", pool.name, i, pool.size)
				}
				held = append(held, release)
			}
			if release, ok := take(first); ok {
				release()
				t.Errorf("%s: one root holds more than the pool has", pool.name)
			}
			if release, ok := take(second); !ok {
				t.Errorf("%s: the other root has no place", pool.name)
			} else {
				release()
			}
			for _, release := range held {
				release()
			}
		}
	}
}

// So have the subtitle jobs.
func TestSubtitleJobsOfOneRootLeaveAnotherItsPlace(t *testing.T) {
	near, far := t.TempDir(), t.TempDir()
	nameRoots(t, near+":"+far, time.Second)
	s := NewSubtitleJobs()
	t.Cleanup(s.Close)
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	var mu sync.Mutex
	began := map[string]bool{}
	running := func(names ...string) func() bool {
		return func() bool {
			mu.Lock()
			defer mu.Unlock()
			for _, name := range names {
				if !began[name] {
					return false
				}
			}
			return true
		}
	}
	for _, source := range []string{filepath.Join(far, "a"), filepath.Join(far, "b"), filepath.Join(far, "c"), filepath.Join(near, "d"),
		filepath.Join(near, "e")} {
		s.job(subtitleWork{file: filepath.Join(near, "cache", source), source: source, label: source, atOnce: 2, limit: time.Minute,
			make: func(context.Context) error {
				mu.Lock()
				began[filepath.Base(source)] = true
				mu.Unlock()
				<-held
				return nil
			}})
	}
	eventually(t, "both places of one root and the other's", running("a", "b", "d"))
	time.Sleep(20 * time.Millisecond)
	if running("c")() || running("e")() {
		t.Error("more jobs run than there are places")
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

// The one index builder leaves a root that is away alone.
func TestBackgroundWorkLeavesAHungRootAlone(t *testing.T) {
	captureLog(t)
	l := stageLibrary(t)
	other, film := secondRoot(t)
	m := nameRoots(t, l.root+":"+other, 100*time.Millisecond)
	h := &HLSHandler{Packages: l.packages}
	built := 0
	build := func() { h.runCopyJob(copyScanJob{path: film, passPlan: func() { built++ }}) }
	build()
	m.hang(other)
	if _, err := statMedia(film); err == nil {
		t.Fatal("the root answers")
	}
	eventually(t, "the root is away", func() bool { return storage.Away(film) })
	build()
	if built != 1 {
		t.Errorf("built %d times, want once: before the root hung", built)
	}
}

// What the live worker answers for a file whose root does not answer it is
// answered as the server's own: once, no retry.
func TestTheWorkersStorageAwayIsPassedOn(t *testing.T) {
	captureLog(t)
	fw := newFakeWorker(t)
	fw.set(func(f *fakeWorker) {
		f.answer = func(workerCall) (int, api.ErrorBody) {
			return 503, api.ErrorBody{Error: "storage-away", Class: "storage-away"}
		}
	})
	h, _, _ := liveOriginal(t, hevcFilm, fw, LiveWorkerOn)
	refusedAway(t, "a segment", get(h, "/api/play/i1/high/0.m4s?lw=1"))
	settle(t, h.Live)
	if n := len(segmentCalls(fw, api.TrackVideo)); n != 1 {
		t.Errorf("%d calls, want one", n)
	}
	root, src := mediaFile(t, "film.mkv")
	p := ownPlay(t, &Handler{Catalog: fakeKatalog(t, src), MediaRoot: root, Live: fw.live(LiveWorkerOn)})
	refusedAway(t, "a subtitle", getPlay(p, "/api/play/i1/subtitles/2.vtt"))
}

// A sidecar subtitle and a package's font on a hung root are refused alike.
func TestASidecarOnAHungRootIsRefused(t *testing.T) {
	captureLog(t)
	root, sub := secondRoot(t)
	other, _ := secondRoot(t)
	m := nameRoots(t, root+":"+other, 250*time.Millisecond)
	k := newStyledKatalog(t, map[string]map[string]any{
		"/api/v1/subtitles/s1/asset": {"itemId": libItem, "path": sub, "format": "vtt"},
		"/api/v1/subtitles/s2/asset": {"itemId": libItem, "path": sub, "format": "srt"},
	}, nil)
	h := &Handler{Catalog: catalog.New(k.URL), MediaRoot: root + ":" + other}
	r := styledRouter(h)
	if w := fetch(r, "/api/play/subs/s1.vtt", nil); w.Code != 200 {
		t.Fatalf("before: %d %q", w.Code, w.Body)
	}
	m.hang(root)
	for _, path := range []string{"/api/play/subs/s1.vtt", "/api/play/subs/s2.vtt"} {
		answers(t, path, func() { refusedAway(t, path, fetch(r, path, nil)) })
	}
}

// serveMediaFile answers what http.ServeFile answered.
func TestAMediaFileIsServedAsServeFileServedIt(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "a.sup")
	if err := os.WriteFile(file, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	when := st.ModTime().UTC().Format(http.TimeFormat)
	for _, tc := range []struct {
		method string
		header http.Header
	}{
		{"GET", nil},
		{"HEAD", nil},
		{"GET", http.Header{"Range": {"bytes=2-4"}}},
		{"GET", http.Header{"Range": {"bytes=-3"}}},
		{"GET", http.Header{"Range": {"bytes=20-"}}},
		{"GET", http.Header{"Range": {"bytes=0-1,4-5"}}},
		{"GET", http.Header{"If-Modified-Since": {when}}},
		{"GET", http.Header{"If-None-Match": {`"e"`}}},
	} {
		answer := func(serve func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			w.Header().Set("ETag", `"e"`)
			req := httptest.NewRequest(tc.method, "/a.sup", nil)
			for k, v := range tc.header {
				req.Header[k] = v
			}
			serve(w, req)
			return w
		}
		was := answer(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, file) })
		is := answer(func(w http.ResponseWriter, r *http.Request) { serveMediaFile(w, r, file, st) })
		if was.Code != is.Code {
			t.Errorf("%s %v: %d, was %d", tc.method, tc.header, is.Code, was.Code)
		}
		// The parts of a multipart answer are bounded by a random word.
		if strings.HasPrefix(was.Header().Get("Content-Type"), "multipart/") {
			continue
		}
		if was.Body.String() != is.Body.String() {
			t.Errorf("%s %v: %q, was %q", tc.method, tc.header, is.Body, was.Body)
		}
		for name := range was.Header() {
			if was.Header().Get(name) != is.Header().Get(name) {
				t.Errorf("%s %v: %s %q, was %q", tc.method, tc.header, name, is.Header().Get(name), was.Header().Get(name))
			}
		}
		if len(was.Header()) != len(is.Header()) {
			t.Errorf("%s %v: headers %v, were %v", tc.method, tc.header, is.Header(), was.Header())
		}
	}
}

// A root that stops answering after the file was opened, before a byte of the
// body was sent, is refused too: no 200 that breaks off.
func TestAMediaFileWhoseRootStopsBeforeTheBodyIsRefused(t *testing.T) {
	captureLog(t)
	root := t.TempDir()
	file := filepath.Join(root, "a.sup")
	if err := os.WriteFile(file, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	nameRoots(t, root+":"+t.TempDir(), 250*time.Millisecond)
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	var calls atomic.Int32
	for i, rng := range []string{"", "bytes=4-", "bytes=-3"} {
		// The open is answered, no read is.
		calls.Store(0)
		t.Cleanup(storage.SetBefore(func(string) {
			if calls.Add(1) > 1 {
				<-held
			}
		}))
		// A file of its own each time, with a read of its own.
		again := filepath.Join(root, "b"+strconv.Itoa(i)+".sup")
		if err := os.Link(file, again); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/a.sup", nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		w := httptest.NewRecorder()
		w.Header().Set("ETag", `"e"`)
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		answers(t, "the file "+rng, func() { serveMediaFile(w, req, again, st) })
		refusedAway(t, "the file "+rng, w)
		for _, name := range []string{"ETag", "Last-Modified", "Content-Length", "Accept-Ranges"} {
			if v := w.Header().Get(name); v != "" {
				t.Errorf("%s: %s %q left of the file's answer", rng, name, v)
			}
		}
	}
}

// With several roots a file is read whole before its answer is begun, its open
// and a read, and kept: the next request, and any part of it, costs no read.
func TestAMediaFileIsReadOnce(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "a.sup")
	content := bytes.Repeat([]byte("0123456789"), 10_000)
	if err := os.WriteFile(file, content, 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	nameRoots(t, root+":"+t.TempDir(), time.Second)
	var calls atomic.Int32
	t.Cleanup(storage.SetBefore(func(string) { calls.Add(1) }))
	for _, tc := range []struct {
		rng   string
		body  []byte
		calls int32
	}{
		{"", content, 1 + 1},
		{"", content, 0},
		{"bytes=50000-50009", content[50000:50010], 0},
		{"bytes=-10", content[len(content)-10:], 0},
	} {
		calls.Store(0)
		req := httptest.NewRequest(http.MethodGet, "/a.sup", nil)
		if tc.rng != "" {
			req.Header.Set("Range", tc.rng)
		}
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/octet-stream")
		serveMediaFile(w, req, file, st)
		if !bytes.Equal(w.Body.Bytes(), tc.body) || calls.Load() != tc.calls {
			t.Errorf("%q: %d bytes in %d calls, want %d in %d", tc.rng, w.Body.Len(), calls.Load(), len(tc.body), tc.calls)
		}
	}
}

// A further root whose mark is gone is not there, whatever its folder says of
// its files: a package under it is refused, before a session and in the middle
// of one, and served again with the mark back. With the mark there a missing
// file is missing; and so it is under the first root, which has none.
func TestAPackageOfARootThatIsNotThereIsRefused(t *testing.T) {
	captureLog(t)
	first, _ := secondRoot(t)
	for _, tc := range []struct {
		name    string
		further bool
		mark    bool
		want    int
	}{{"a further root", true, false, 503}, {"a further root with its mark", true, true, 404}, {"the first root", false, false, 404}} {
		for _, started := range []bool{true, false} {
			l := stageLibrary(t)
			mark := filepath.Join(l.root, storage.Mark)
			roots := l.root + ":" + first
			if tc.further {
				roots = first + ":" + l.root
			}
			nameRoots(t, roots, time.Second)
			// The title keeps no original: the catalog has no asset of it.
			h := &HLSHandler{Catalog: catalog.New(l.katalog.srv.URL), Packages: l.packages, MediaRoot: roots}
			ask := func(route string) *httptest.ResponseRecorder { return get(h, "/api/play/"+libItem+"/"+route) }
			if started {
				for _, route := range []string{"master.m3u8" + awayCaps, "v0/seg-00001.m4s"} {
					if w := ask(route); w.Code != 200 { // a healthy root's mark is not looked for
						t.Fatalf("%s: %s: %d %q", tc.name, route, w.Code, w.Body)
					}
				}
			}
			// The volume goes: its folder is there, and empty.
			away := l.root + "-away"
			if err := os.Rename(filepath.Join(l.root, "movies"), away); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(away) })
			if tc.mark {
				writeFiles(t, map[string]string{mark: "{}"})
			}
			for _, route := range []string{"master.m3u8" + awayCaps, "v0/playlist.m3u8", "v0/seg-00001.m4s", "v0/seg-00002.m4s", "a1/seg-00001.m4s"} {
				w := ask(route)
				if w.Code != tc.want {
					t.Errorf("%s, started %v: %s: %d %q, want %d", tc.name, started, route, w.Code, w.Body, tc.want)
				} else if tc.want == 503 {
					refusedAway(t, tc.name+": "+route, w)
				}
			}
			if tc.want == 503 {
				if err := os.Rename(away, filepath.Join(l.root, "movies")); err != nil {
					t.Fatal(err)
				}
				eventuallyServed(t, tc.name, func() *httptest.ResponseRecorder { return ask("v0/seg-00002.m4s") }, "")
			}
		}
	}
}

// So is an original, whether the root's folder is missing or empty, while
// another root's titles play.
func TestAnOriginalOfARootThatIsNotThereIsRefused(t *testing.T) {
	captureLog(t)
	l := stageLibrary(t)
	empty, _ := filepath.EvalSymlinks(t.TempDir())
	marked, film := secondRoot(t)
	if err := os.Remove(film); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		root string
		want int
	}{"missing": {filepath.Join(empty, "unmounted"), 503}, "empty": {empty, 503}, "with its mark": {marked, 404}} {
		roots := l.root + ":" + tc.root
		nameRoots(t, roots, time.Second)
		h := &HLSHandler{Catalog: fakeKatalog(t, filepath.Join(tc.root, "film.mkv")), Packages: newFakeLibrary(t).resolver(), MediaRoot: roots,
			CacheDir: t.TempDir()}
		ownHLS(t, h)
		if w := get(h, "/api/play/i1/master.m3u8"+awayCaps); w.Code != tc.want {
			t.Errorf("%s: %d %q, want %d", name, w.Code, w.Body, tc.want)
		}
		packaged := &HLSHandler{Packages: l.packages, MediaRoot: roots}
		if w := get(packaged, "/api/play/"+libItem+"/v0/seg-00001.m4s"); w.Code != 200 {
			t.Errorf("%s: the other root: %d %q", name, w.Code, w.Body)
		}
	}
}
