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

// secondRoot is a further media root beside the library's, with an original.
func secondRoot(t *testing.T) (root, film string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	film = filepath.Join(root, "film.mkv")
	if err := os.WriteFile(film, nil, 0o644); err != nil {
		t.Fatal(err)
	}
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
	var calls atomic.Int32
	var slow atomic.Bool
	t.Cleanup(storage.SetBefore(func(path string) {
		if strings.HasPrefix(path, l.root) {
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
	p := &Handler{Catalog: h.Catalog, Packages: l.packages, MediaRoot: l.root, CacheDir: t.TempDir()}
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
		{"subs/vtt.ass", 3, 3},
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
	quiesce(t, h)
	p := &Handler{Catalog: h.Catalog, Packages: noPackage, MediaRoot: roots, FFprobeBin: h.FFprobeBin, CacheDir: cache}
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
	quiesce(t, h)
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

// With several roots the encodes of one take all of the pool's places but one.
func TestEncodesOfOneRootLeaveAPlace(t *testing.T) {
	near, far := t.TempDir(), t.TempDir()
	nameRoots(t, near+":"+far, time.Second)
	for _, warm := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		c, size := ctx, cap(ffmpegSlots)
		if warm {
			c, size = withWarmContext(ctx), cap(warmFFmpegSlots)
		}
		var releases []func()
		for range size - 1 {
			release, err := acquireFFmpegSlot(c, filepath.Join(far, "film.mkv"))
			if err != nil {
				t.Fatal(err)
			}
			releases = append(releases, release)
		}
		if release, err := acquireFFmpegSlot(c, filepath.Join(far, "other.mkv")); err == nil {
			release()
			t.Errorf("warm %v: one root took every place", warm)
		}
		if release, err := acquireFFmpegSlot(withoutDeadline(c), filepath.Join(near, "film.mkv")); err != nil {
			t.Errorf("warm %v: the other root: %v", warm, err)
		} else {
			release()
		}
		for _, release := range releases {
			release()
		}
	}
}

// And the slots copy segments are made in.
func TestCopiesOfOneRootLeaveAPlace(t *testing.T) {
	near, far := t.TempDir(), t.TempDir()
	nameRoots(t, near+":"+far, time.Second)
	for _, background := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		size := cap(copySlots)
		if background {
			size = cap(copyPrefetchSlots)
		}
		var releases []func()
		for range size - 1 {
			release, err := acquireCopySlot(ctx, filepath.Join(far, "film.mkv"), background)
			if err != nil {
				t.Fatal(err)
			}
			releases = append(releases, release)
		}
		if release, err := acquireCopySlot(ctx, filepath.Join(far, "other.mkv"), background); err == nil {
			release()
			t.Errorf("background %v: one root took every slot", background)
		}
		if release, err := acquireCopySlot(context.Background(), filepath.Join(near, "film.mkv"), background); err != nil {
			t.Errorf("background %v: the other root: %v", background, err)
		} else {
			release()
		}
		for _, release := range releases {
			release()
		}
	}
}

// withoutDeadline is c with its values and no deadline.
func withoutDeadline(c context.Context) context.Context { return context.WithoutCancel(c) }

// So do the subtitle jobs: one of another root has its turn while those of a
// hung one wait for theirs.
func TestSubtitleJobsOfOneRootLeaveAPlace(t *testing.T) {
	near, far := t.TempDir(), t.TempDir()
	nameRoots(t, near+":"+far, time.Second)
	s := NewSubtitleJobs()
	t.Cleanup(s.Close)
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	var began sync.Map
	job := func(source string) {
		s.job(subtitleWork{file: filepath.Join(near, "cache", source), source: source, label: source, atOnce: 2, limit: time.Minute,
			make: func(context.Context) error { began.Store(source, true); <-held; return nil }})
	}
	for _, source := range []string{filepath.Join(far, "a"), filepath.Join(far, "b"), filepath.Join(near, "c")} {
		job(source)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, ok := began.Load(filepath.Join(near, "c")); ok {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the other root's job waits for the hung root's")
		}
	}
	if _, ok := began.Load(filepath.Join(far, "b")); ok {
		t.Error("a second job of the root had its turn")
	}
}

// The one index builder leaves a root that does not answer alone.
func TestBackgroundWorkLeavesAHungRootAlone(t *testing.T) {
	captureLog(t)
	l := stageLibrary(t)
	other, film := secondRoot(t)
	m := nameRoots(t, l.root+":"+other, 250*time.Millisecond)
	h := &HLSHandler{Packages: l.packages}
	built := 0
	build := func() { h.runCopyJob(copyScanJob{path: film, passPlan: func() { built++ }}) }
	build()
	m.hang(other)
	if _, err := statMedia(film); err == nil {
		t.Fatal("the root answers")
	}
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
	p := &Handler{Catalog: fakeKatalog(t, src), MediaRoot: root, CacheDir: t.TempDir(), Live: fw.live(LiveWorkerOn)}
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
		// A file of its own each time: one with a call that hangs is refused
		// its next one at once.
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

// What is read before the answer is begun is not read again: a file costs its
// open and one call for every 32 KiB of the body asked for.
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
		{"", content, 1 + 4},
		{"bytes=50000-50009", content[50000:50010], 1 + 1},
		{"bytes=-10", content[len(content)-10:], 1 + 1},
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

// A root emptied in the middle of a session is not away either: what is gone is
// answered as missing.
func TestARootEmptiedUnderASessionIsAMissingFile(t *testing.T) {
	captureLog(t)
	l := stageLibrary(t)
	other, _ := secondRoot(t)
	nameRoots(t, l.root+":"+other, time.Second)
	h := &HLSHandler{Catalog: catalog.New(l.katalog.srv.URL), Packages: l.packages, MediaRoot: l.root + ":" + other}
	base := "/api/play/" + libItem + "/"
	if w := get(h, base+"v0/seg-00001.m4s"); w.Code != 200 {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
	if err := os.RemoveAll(l.item); err != nil {
		t.Fatal(err)
	}
	if w := get(h, base+"v0/seg-00002.m4s"); w.Code != 404 {
		t.Errorf("%d %q, want 404", w.Code, w.Body)
	}
}

// A root that is not there, empty, or holds another storage's mark is not one
// that is away: its titles are missing files, as before, and another root's
// play.
func TestARootThatIsMissingOrEmptyIsAMissingFile(t *testing.T) {
	captureLog(t)
	l := stageLibrary(t)
	empty, _ := filepath.EvalSymlinks(t.TempDir())
	other, _ := filepath.EvalSymlinks(t.TempDir())
	if err := os.WriteFile(filepath.Join(other, ".storage.json"), []byte(`{"storage":"another"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, root := range map[string]string{"missing": filepath.Join(empty, "unmounted"), "empty": empty,
		"another storage's mark": other} {
		roots := l.root + ":" + root
		nameRoots(t, roots, time.Second)
		cache := t.TempDir()
		noPackage := newFakeLibrary(t).resolver()
		h := &HLSHandler{Catalog: fakeKatalog(t, filepath.Join(root, "film.mkv")), Packages: noPackage, MediaRoot: roots, CacheDir: cache}
		if w := get(h, "/api/play/i1/master.m3u8"+awayCaps); w.Code != 404 {
			t.Errorf("%s: %d %q, want 404", name, w.Code, w.Body)
		}
		packaged := &HLSHandler{Packages: l.packages, MediaRoot: roots}
		if w := get(packaged, "/api/play/"+libItem+"/v0/seg-00001.m4s"); w.Code != 200 {
			t.Errorf("%s: the other root: %d %q", name, w.Code, w.Body)
		}
	}
}
