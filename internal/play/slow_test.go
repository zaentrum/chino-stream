package play

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/catalog"
	"github.com/zaentrum/chino-stream/internal/storage"
)

// A storage that is slow and delivers, with several media roots: a call of it
// may take longer than the limit a request waits. The request is refused then,
// and the player, which asks again, gets what its first try was too early for.

// slowStorage names value's media roots and has every call on a path take what
// delay says for the n-th call on it.
type slowStorage struct {
	mu    sync.Mutex
	seen  map[string]int
	delay func(path string, n int) time.Duration
}

func slowRoots(t *testing.T, value string, limit time.Duration, delay func(path string, n int) time.Duration) *slowStorage {
	t.Helper()
	s := &slowStorage{seen: map[string]int{}, delay: delay}
	NameRoots(value)
	restoreLimit := storage.SetLimit(limit)
	var running sync.WaitGroup
	restoreHook := storage.SetBefore(func(path string) {
		s.mu.Lock()
		s.seen[path]++
		var d time.Duration
		if s.delay != nil {
			d = s.delay(path, s.seen[path])
		}
		if d > 0 {
			running.Add(1)
			defer running.Done()
		}
		s.mu.Unlock()
		time.Sleep(d)
	})
	t.Cleanup(func() {
		s.set(nil)
		running.Wait()
		restoreHook()
		restoreLimit()
		storage.SetRoots(nil)
	})
	return s
}

// set changes the delays, and counts anew.
func (s *slowStorage) set(delay func(path string, n int) time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delay, s.seen = delay, map[string]int{}
}

// calls is how many calls there were on the paths that end in suffix.
func (s *slowStorage) calls(suffix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for path, c := range s.seen {
		if strings.HasSuffix(path, suffix) {
			n += c
		}
	}
	return n
}

// once is d for the first call on a path that ends in suffix, and nothing else.
func once(suffix string, d time.Duration) func(string, int) time.Duration {
	var done atomic.Bool
	return func(path string, _ int) time.Duration {
		if strings.HasSuffix(path, suffix) && done.CompareAndSwap(false, true) {
			return d
		}
		return 0
	}
}

// nth is d for the n-th call on the paths that end in suffix.
func nth(suffix string, n int, d time.Duration) func(string, int) time.Duration {
	var made atomic.Int32
	return func(path string, _ int) time.Duration {
		if strings.HasSuffix(path, suffix) && int(made.Add(1)) == n {
			return d
		}
		return 0
	}
}

// One late call on a file refuses who made it, and nobody after that: the
// viewers who ask for the same file meanwhile get it with that call.
func TestALateCallRefusesNoOtherViewer(t *testing.T) {
	const limit = 400 * time.Millisecond
	for _, route := range []string{"v0/playlist.m3u8", "v0/seg-00001.m4s"} {
		captureLog(t)
		l := stageLibrary(t)
		other, _ := secondRoot(t)
		roots := l.root + ":" + other
		s := slowRoots(t, roots, limit, nil)
		h := &HLSHandler{Catalog: catalog.New(l.katalog.srv.URL), Packages: l.packages, MediaRoot: roots}
		url := "/api/play/" + libItem + "/" + route
		if w := get(h, url); w.Code != 200 {
			t.Fatalf("%s: %d %q", route, w.Code, w.Body)
		}
		s.set(once("v0/"+filepath.Base(route), limit*3/2))
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() { first <- get(h, url) }()
		time.Sleep(limit * 12 / 10)
		for range 9 {
			if w := get(h, url); w.Code != 200 {
				t.Errorf("%s: another viewer: %d %q", route, w.Code, w.Body)
			}
		}
		refusedAway(t, route, <-first)
	}
}

// Many viewers of one segment cost a slow storage the calls of one, and wait
// as long as one does.
func TestManyViewersOfASlowStorageShareItsCalls(t *testing.T) {
	const limit = time.Second
	captureLog(t)
	l := stageLibrary(t)
	other, _ := secondRoot(t)
	roots := l.root + ":" + other
	s := slowRoots(t, roots, limit, nil)
	h := &HLSHandler{Catalog: catalog.New(l.katalog.srv.URL), Packages: l.packages, MediaRoot: roots}
	url := "/api/play/" + libItem + "/v0/seg-00001.m4s"
	if w := get(h, url); w.Code != 200 {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
	s.set(func(string, int) time.Duration { return limit / 5 })
	var viewers sync.WaitGroup
	t0 := time.Now()
	for range 200 {
		viewers.Add(1)
		go func() {
			defer viewers.Done()
			if w := get(h, url); w.Code != 200 {
				t.Errorf("%d %q", w.Code, w.Body)
			}
		}()
	}
	viewers.Wait()
	if n, d := s.calls("seg-00001.m4s"), time.Since(t0); n > 5 || d > limit {
		t.Errorf("%d calls, the last viewer after %v", n, d)
	}
}

// tries asks as a web player does, which tries a request again after a tenth
// of the limit and after a fifth (1 and 2 of 10 seconds), and goes on until it
// is served. It returns how many tries that took, 0 when ten did not do.
func tries(t *testing.T, what string, limit time.Duration, ask func() *httptest.ResponseRecorder) int {
	t.Helper()
	for n := 1; n <= 10; n++ {
		w := ask()
		if w.Code == 200 {
			return n
		}
		if w.Code != 503 {
			t.Errorf("%s, try %d: %d %q", what, n, w.Code, w.Body)
			return 0
		}
		refusedAway(t, what, w)
		time.Sleep(min(time.Duration(n), 2) * limit / 10)
	}
	return 0
}

// Every call of the storage takes longer than the limit, 12 seconds for 10: a
// packaged title still plays. Whatever its player asks for, on a server that
// has read nothing of the title yet, it has by the third try, the second after
// the first refusal's pauses of 1 and 2 seconds.
func TestAPackagedTitlePlaysOnAStorageSlowerThanTheLimit(t *testing.T) {
	const limit = 500 * time.Millisecond
	captureLog(t)
	l := stageLibrary(t)
	other, _ := secondRoot(t)
	roots := l.root + ":" + other
	slowRoots(t, roots, limit, func(string, int) time.Duration { return limit * 12 / 10 })
	h := &HLSHandler{Catalog: catalog.New(l.katalog.srv.URL), Packages: l.packages, MediaRoot: roots}
	p := ownPlay(t, &Handler{Catalog: h.Catalog, Packages: l.packages, MediaRoot: roots})
	for i, route := range []string{"info" + awayCaps, "master.m3u8" + awayCaps, "v0/playlist.m3u8", "v0/init.mp4", "v0/seg-00001.m4s",
		"v0/seg-00002.m4s", "a1/playlist.m3u8", "a1/seg-00001.m4s", "s2/playlist.m3u8", "s2/seg-00001.vtt", "v0/seg-00001.m4s", "v0/seg-00003.m4s"} {
		n := tries(t, route, limit, func() *httptest.ResponseRecorder {
			if i == 0 {
				return getPlay(p, "/api/play/"+libItem+"/"+route)
			}
			return get(h, "/api/play/"+libItem+"/"+route)
		})
		t.Logf("%s: served at try %d", route, n)
		if n == 0 || n > 3 {
			t.Errorf("%s: served at try %d, want the third at most", route, n)
		}
	}
}

// An original on such a storage plays as well, after more tries: it is
// indexed first, by reads one after the other.
func TestAnOriginalPlaysOnAStorageSlowerThanTheLimit(t *testing.T) {
	const limit = 300 * time.Millisecond
	ffmpeg, ffprobe := realFFmpeg(t)
	captureLog(t)
	inPlaceWarms(t)
	root, film := plainFilm(t, ffmpeg, 14, 14, false)
	h := copyHandler(t, root, film, windowFFmpeg(t, t.TempDir(), 0, 10, ""), bakedProbe(t, ffprobe, film))
	other, _ := secondRoot(t)
	h.MediaRoot = root + ":" + other
	slowRoots(t, h.MediaRoot, limit, func(string, int) time.Duration { return limit * 12 / 10 })
	const caps = "?caps=avc,aac"
	for i, route := range []string{"master.m3u8" + caps, "video/index.m3u8" + caps, "video/0.m4s" + caps, "video/1.m4s" + caps} {
		var last string
		n := tries(t, route, limit, func() *httptest.ResponseRecorder {
			w := get(h, "/api/play/i1/"+route)
			last = w.Body.String()
			return w
		})
		t.Logf("%s: served at try %d", route, n)
		if n == 0 {
			t.Errorf("%s: not served in ten tries", route)
		}
		if i == 0 && !strings.Contains(last, "video/index.m3u8") {
			t.Errorf("the master is not the stream copy's:\n%s", last)
		}
	}
}

// bakedProbe is an ffprobe that answers what the real one says of file.
func bakedProbe(t *testing.T, ffprobe, file string) string {
	t.Helper()
	return probeFFprobe(t, string(run(t, ffprobe, "-v", "error", "-print_format", "json", "-show_format", "-show_streams", file)))
}

// A late read of what a session is chosen by chooses nothing: neither the
// encode of the original in place of the package, nor the version before. The
// request is refused, and the next one is the package's.
func TestALateRecordIsNoOtherWayToPlay(t *testing.T) {
	const limit = 60 * time.Millisecond
	captureLog(t)
	l := stageLibrary(t)
	// Only the title /info names may be the older record's.
	writeFiles(t, map[string]string{filepath.Join(l.item, "item.json"): `{"title":"Clip (Remastered)"}`})
	l.katalog.setExtra(catalog.ExtraPlayback{ExtraID: libExtra, ItemID: libItem, Dir: filepath.Join(l.item, "extras", libExtra), Record: "package.json"})
	other, film := secondRoot(t)
	roots := l.root + ":" + other
	s := slowRoots(t, roots, limit, nil)
	kept, retired := fakeKatalog(t, film), noAsset(t)
	ffmpeg, ffprobe := windowFFmpeg(t, t.TempDir(), 0, 4, ""), probeFFprobe(t, hevcFilm)
	const caps = awayCaps + "&max_height=1080"
	item, extra := "/api/play/"+libItem+"/", extraURL(libItem, libExtra, "")
	for _, tc := range []struct {
		url     string
		retired bool   // the title's original is gone
		want    string // a part of the current package's answer
	}{
		{item + "master.m3u8" + caps, false, "v0/playlist.m3u8"},
		{item + "info" + caps, false, `"mode":"packaged"`},
		{item + "v0/seg-00001.m4s" + caps, false, libNew[:8] + " seg-00001.m4s"},
		{item + "v0/seg-00001.m4s", false, libNew[:8] + " seg-00001.m4s"},
		{item + "v0/init.mp4?v=" + libNew, false, libNew[:8] + " init.mp4"},
		{item + "v0/playlist.m3u8" + caps, false, "&init="},
		{item + "a1/playlist.m3u8" + caps, false, "&init="},
		{item + "v0/iframes.m3u8" + caps, false, "&init="},
		{item + "s2/seg-00001.vtt" + caps, false, "WEBVTT"},
		// a client that decodes none of it, the original gone: on the fly from the package
		{item + "master.m3u8?caps=avc,aac", true, "high/index.m3u8?caps=avc,aac&v=" + libNew},
		{item + "info?caps=avc,aac", true, `"mode":"transcode"`},
		{item + "high/index.m3u8?caps=avc,aac&max_height=480", true, ".m4s"},
		{item + "high/0.m4s?caps=avc,aac&v=" + libNew, true, "seg"},
		// the same client with the original there: on the fly from that
		{item + "master.m3u8?caps=avc,aac", false, "high/index.m3u8?caps=avc,aac"},
		{item + "info?caps=avc,aac", false, `"mode":"transcode"`},
		{extra + "master.m3u8?caps=hvc,aac", false, "high/index.m3u8"},
		{extra + "high/index.m3u8?caps=hvc,aac", false, ".m4s"},
		{extra + "master.m3u8?caps=avc,aac", false, "v0/playlist.m3u8"},
		{extra + "info?caps=avc,aac", false, `"mode":"packaged"`},
		{extra + "v1/seg-00002.m4s?caps=avc,aac&max_height=1080", false, libExtra[:8] + " seg-00002.m4s"},
		{extra + "v1/playlist.m3u8?caps=avc,aac", false, "&init="},
	} {
		var h *HLSHandler
		var p *Handler
		fresh := func() {
			if h != nil {
				waitProductions(t, h)
			}
			storage.SetRoots(nil)
			NameRoots(roots)
			resetPackageCaches()
			cache, asset := t.TempDir(), kept
			if tc.retired {
				asset = retired
			}
			packages := l.katalog.resolver()
			h = &HLSHandler{Catalog: asset, Packages: packages, MediaRoot: roots, FFmpegBin: ffmpeg, FFprobeBin: ffprobe, CacheDir: cache,
				TranscodePreset: "veryfast"}
			ownHLS(t, h)
			p = ownPlay(t, &Handler{Catalog: asset, Packages: packages, MediaRoot: roots, FFmpegBin: ffmpeg, FFprobeBin: ffprobe, CacheDir: cache})
		}
		eachCallLate(t, s, tc.url, "", limit*3/2, fresh, func() *httptest.ResponseRecorder {
			if strings.HasPrefix(tc.url, item+"info") {
				return getPlay(p, tc.url)
			}
			return get(h, tc.url)
		}, tc.want)
		waitProductions(t, h)
	}
}

// What a limited request may have is known by the package's record and its
// master together. Late, either refuses the request: it is not held to be over
// the limit, nor played on the fly for it.
func TestALateMasterIsNoOtherWayToPlay(t *testing.T) {
	const limit = 60 * time.Millisecond
	other, _ := secondRoot(t)
	for _, tc := range []struct {
		record, master, route, want string
	}{
		{"", "1280x720", "master.m3u8?max_height=720", "v0/playlist.m3u8"},
		{"", "1280x720", "info?max_height=720", `"mode":"packaged"`},
		{"", "1280x720", "v0/playlist.m3u8?max_height=720", "seg-00001.m4s"},
		{"1280x720", "", "v0/playlist.m3u8?max_height=720", "seg-00001.m4s"},
		{"", "3840x2160", "high/index.m3u8?caps=hvc&max_height=720", ".m4s"},
	} {
		h, _ := framesPackage(t, []string{tc.record}, []string{tc.master})
		p, _, _, err := h.Packages.itemPackageManifest(context.Background(), framesItem, "")
		if err != nil {
			t.Fatal(err)
		}
		roots := filepath.Dir(p.dir) + ":" + other
		s := slowRoots(t, roots, limit, nil)
		h.MediaRoot = roots
		info := ownPlay(t, &Handler{Catalog: h.Catalog, Packages: h.Packages, MediaRoot: roots, CacheDir: h.CacheDir, HLS: h})
		eachCallLate(t, s, tc.route, "", limit*3/2, func() {
			waitProductions(t, h)
			storage.SetRoots(nil)
			NameRoots(roots)
			resetPackageCaches()
			h.Packages.forgetComplete(p.dir)
		}, func() *httptest.ResponseRecorder {
			if strings.HasPrefix(tc.route, "info") {
				return getPlay(info, framesURL(tc.route))
			}
			return get(h, framesURL(tc.route))
		}, tc.want)
	}
}

// A late read of the package an encode is made from is the storage's failure:
// what it would have said of the pictures is not left out of the encode.
func TestAnEncodeFromAPackageThatIsLateIsRefused(t *testing.T) {
	const limit = 60 * time.Millisecond
	ffmpeg, _ := realFFmpeg(t)
	captureLog(t)
	root := t.TempDir()
	src := cutClip{codec: "libx264", num: 25, den: 1, hidden: 3, shown: 60, gop: 50}.stage(t, ffmpeg, root)
	other, _ := secondRoot(t)
	s := slowRoots(t, root+":"+other, limit, nil)
	encoder := []string{"-vf", "format=yuv420p"}
	want, err := src.pastHidden(encoder)
	s.set(nil) // what the first run made of the package is kept
	_, _ = src.pastHidden(encoder)
	calls := s.calls("")
	if err != nil || slices.Equal(want, encoder) || calls < 3 {
		t.Fatalf("%q, %v in %d calls", want, err, calls)
	}
	for n := 1; n <= calls; n++ {
		storage.SetRoots(nil)
		NameRoots(root + ":" + other)
		s.set(nth("", n, 5*limit))
		if got, err := src.pastHidden(encoder); !errors.Is(err, storage.ErrAway) {
			t.Errorf("call %d of %d late: %q, %v, want storage-away", n, calls, got, err)
		}
	}
}

// A subtitle one of whose calls is late is neither missing, nor outside its
// package, nor one that cannot be shifted.
func TestALateSubtitleIsNoMissingOne(t *testing.T) {
	const limit = 60 * time.Millisecond
	captureLog(t)
	l := stageLibrary(t)
	other, _ := secondRoot(t)
	roots := l.root + ":" + other
	pkg := l.version(libNew)
	vtt := filepath.Join(pkg, "subs", "0.vtt")
	writeFiles(t, map[string]string{vtt: "WEBVTT\n\n00:05.000 --> 00:06.000\nHello\n", filepath.Join(pkg, "subs", "0.srt"): "1\n00:00:05,000 --> 00:00:06,000\nHello\n",
		filepath.Join(pkg, "subs", "0.ass"): assSample})
	k := newStyledKatalog(t, map[string]map[string]any{
		"/api/v1/subtitles/vtt/asset": {"itemId": libItem, "path": vtt, "format": "webvtt",
			"styledPath": filepath.Join(pkg, "subs", "0.ass"), "styledFormat": "ass"},
		"/api/v1/subtitles/srt/asset": {"itemId": libItem, "path": filepath.Join(pkg, "subs", "0.srt"), "format": "srt"},
	}, map[string]string{libItem: pkg})
	c := catalog.New(k.URL)
	p := &Handler{Catalog: c, Packages: NewResolver(c), MediaRoot: roots}
	s := slowRoots(t, roots, limit, nil)
	for route, want := range map[string]string{"vtt.vtt": "WEBVTT", "vtt.ass": "[Script Info]", "srt.vtt": "WEBVTT", "shifted": "WEBVTT"} {
		eachCallLate(t, s, route, "", 5*limit, func() {
			storage.SetRoots(nil)
			NameRoots(roots)
			resetPackageCaches()
		}, func() *httptest.ResponseRecorder {
			if route != "shifted" {
				return fetch(styledRouter(p), "/api/play/subs/"+route, nil)
			}
			w := httptest.NewRecorder()
			p.serveShiftedSubtitle(w, httptest.NewRequest(http.MethodGet, "/2.vtt?t=2", nil), vtt, "a subtitle")
			return w
		}, want)
	}
}

// eachCallLate asks once for every call the request makes on the paths that
// end in suffix, that call taking d, and again until it is served: with what a
// healthy storage has it answer, which contains want. fresh undoes what the
// run before left.
func eachCallLate(t *testing.T, s *slowStorage, what, suffix string, d time.Duration, fresh func(), ask func() *httptest.ResponseRecorder,
	want string) {
	t.Helper()
	fresh()
	s.set(nil)
	w := ask()
	whole := w.Body.String()
	if w.Code != 200 || !strings.Contains(whole, want) {
		t.Fatalf("%s: %d\n%s\nwant %q", what, w.Code, whole, want)
	}
	calls, refused := s.calls(suffix), 0
	for n := 1; n <= calls; n++ {
		fresh()
		s.set(nth(suffix, n, d))
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			w := ask()
			if w.Code == 200 {
				if w.Body.String() != whole {
					t.Errorf("%s, call %d of %d late:\n%s\nwant\n%s", what, n, calls, w.Body, whole)
				}
				break
			}
			refused++
			refusedAway(t, what+", call "+itoa(n)+" of "+itoa(calls), w)
			if w.Code != 503 {
				break
			}
			if time.Now().After(end) {
				t.Errorf("%s, call %d of %d late: not served once it was over", what, n, calls)
				break
			}
		}
	}
	if refused == 0 {
		t.Errorf("%s: none of %d calls was late", what, calls)
	}
}

// A read of an original given up while it is indexed says nothing of the file:
// its session is refused, not encoded, and the next is the stream copy, of the
// whole file.
func TestAnIndexReadThatIsGivenUpIsNoEncode(t *testing.T) {
	const limit = 60 * time.Millisecond
	ffmpeg, ffprobe := realFFmpeg(t)
	captureLog(t)
	inPlaceWarms(t)
	const caps = "?caps=avc,aac"
	root, film := plainFilm(t, ffmpeg, 14, 14, false)
	mp4Film, tsFilm := filepath.Join(root, "film.mp4"), filepath.Join(root, "film.ts")
	run(t, ffmpeg, "-nostdin", "-v", "error", "-i", film, "-map", "0", "-c", "copy", mp4Film)
	run(t, ffmpeg, "-nostdin", "-v", "error", "-i", film, "-map", "0", "-c", "copy", tsFilm)
	other, _ := secondRoot(t)
	roots := root + ":" + other
	s := slowRoots(t, roots, limit, nil)
	windows := windowFFmpeg(t, t.TempDir(), 0, 10, "")
	// An MPEG-TS is read through once before it is copied: here, before.
	tsCache := t.TempDir()
	ts := copyHandler(t, root, tsFilm, ffmpeg, ffprobe)
	ts.MediaRoot, ts.CacheDir = roots, tsCache
	eventually(t, "the MPEG-TS is copied", func() bool {
		w := get(ts, "/api/play/i1/master.m3u8"+caps)
		ts.streamIndexes.jobs.Wait()
		return strings.Contains(w.Body.String(), "copy/index.m3u8")
	})
	for _, tc := range []struct {
		film, route, want, cache string
		late                     time.Duration
	}{
		{film, "master.m3u8", "video/index.m3u8", "", limit * 3 / 2},
		{film, "master.m3u8", "video/index.m3u8", "", 5 * limit},
		{film, "info", `"mode":"remux"`, "", limit * 3 / 2},
		{mp4Film, "master.m3u8", "copy/index.m3u8", "", limit * 3 / 2},
		{mp4Film, "master.m3u8", "copy/index.m3u8", "", 5 * limit},
		{mp4Film, "info", `"mode":"passthrough"`, "", limit * 3 / 2},
		{mp4Film, "info&q=medium", `"Original"`, "", limit * 3 / 2},
		{tsFilm, "master.m3u8", "copy/index.m3u8", tsCache, limit * 3 / 2},
	} {
		probe := bakedProbe(t, ffprobe, tc.film)
		var h *HLSHandler
		var p *Handler
		fresh := func() {
			if h != nil {
				waitProductions(t, h)
				h.streamIndexes.jobs.Wait()
			}
			storage.SetRoots(nil)
			NameRoots(roots)
			copyIndexes.mu.Lock()
			clear(copyIndexes.m)
			copyIndexes.mu.Unlock()
			cache := tc.cache
			if cache == "" {
				cache = t.TempDir()
			}
			h = &HLSHandler{Catalog: fakeKatalog(t, tc.film), MediaRoot: roots, FFmpegBin: windows, FFprobeBin: probe, CacheDir: cache,
				TranscodePreset: "ultrafast"}
			ownHLS(t, h)
			p = ownPlay(t, &Handler{Catalog: h.Catalog, MediaRoot: roots, FFprobeBin: probe, CacheDir: cache, HLS: h})
		}
		eachCallLate(t, s, filepath.Base(tc.film)+" "+tc.route, "", tc.late, fresh, func() *httptest.ResponseRecorder {
			if lower, ok := strings.CutPrefix(tc.route, "info"); ok {
				return getPlay(p, "/api/play/i1/info"+caps+lower)
			}
			return get(h, "/api/play/i1/"+tc.route+caps)
		}, tc.want)
		waitProductions(t, h)
		h.streamIndexes.jobs.Wait()
	}
}

// A read given up while a copy segment is made: the segment is refused, and
// the next try gets all of it. The title stays the stream copy.
func TestACopySegmentReadShortIsNotServed(t *testing.T) {
	const limit = 60 * time.Millisecond
	ffmpeg, ffprobe := realFFmpeg(t)
	captureLog(t)
	inPlaceWarms(t)
	const caps = "?caps=avc,aac"
	root, film := plainFilm(t, ffmpeg, 24, 24, false)
	other, _ := secondRoot(t)
	h := copyHandler(t, root, film, windowFFmpeg(t, t.TempDir(), 0, 10, ""), bakedProbe(t, ffprobe, film))
	h.MediaRoot = root + ":" + other
	s := slowRoots(t, h.MediaRoot, limit, nil)
	video, _ := copySession(t, h, caps)
	uri := segmentURI(video, 1)
	eachCallLate(t, s, "a segment", "", 5*limit, func() {
		h.copyWork.Wait()
		h.copyCache = copyCache{}
		storage.SetRoots(nil)
		NameRoots(h.MediaRoot)
	}, func() *httptest.ResponseRecorder { return get(h, uri) }, "moof")
	if !isStreamCopy(h, caps) {
		t.Error("the title was failed for it")
	}
	// The limit was waited for once: the segment is not tried again at once.
	if retryable(&os.PathError{Op: "read", Path: film, Err: storage.ErrAway}) {
		t.Error("a given-up read is tried again at once")
	}
}

// A read given up while a file without Cues is read through: no index is kept
// of what was read, and a later session has it read again.
func TestAScanReadShortIsNotKept(t *testing.T) {
	const limit = 100 * time.Millisecond
	ffmpeg, ffprobe := realFFmpeg(t)
	captureLog(t)
	root, film := plainFilm(t, ffmpeg, 14, 14, false)
	voidCues(t, film)
	other, _ := secondRoot(t)
	src := &source{key: "i1", file: film, probe: mustProbe(t, ffprobe, film)}
	s := slowRoots(t, root+":"+other, limit, nil)
	var delay func(string, int) time.Duration
	beforeBuild = func() { s.set(delay) }
	t.Cleanup(func() { beforeBuild = nil })
	// session has the file read through, which its first session asks for.
	session := func(h *HLSHandler) {
		eventually(t, "the file is to be read through", func() bool {
			_, state, _ := h.streamIndex(context.Background(), src)
			return state == indexPending
		})
		h.streamIndexes.jobs.Wait()
	}
	h := ownHLS(t, &HLSHandler{})
	session(h)
	scan := s.calls("film.mkv")
	whole, state, why := h.streamIndex(context.Background(), src)
	if whole == nil || scan < 4 {
		t.Fatalf("not indexed in %d calls: %d %s", scan, state, why)
	}
	for n := 1; n <= scan; n++ {
		h := ownHLS(t, &HLSHandler{})
		delay = nth("film.mkv", n, 5*limit)
		session(h)
		delay = nil
		if entries, _ := os.ReadDir(h.indexDir()); len(entries) != 0 {
			t.Errorf("call %d of %d: %d indexes kept", n, scan, len(entries))
		}
		s.set(nil)
		eventually(t, "the calls end", func() bool { return !storage.Away(film) })
		session(h)
		ix, _, why := h.streamIndex(context.Background(), src)
		if ix == nil || !slices.Equal(ix.Keyframes, whole.Keyframes) {
			t.Errorf("call %d of %d: the index after it is not the whole file's (%s)", n, scan, why)
		}
	}
}

// An MP4 original the decoder could not read for its root is not remembered as
// one that cannot be read.
func TestAnMP4ReadShortIsNotTheFilesFault(t *testing.T) {
	const limit = 60 * time.Millisecond
	ffmpeg, ffprobe := realFFmpeg(t)
	captureLog(t)
	root, mkvFilm := plainFilm(t, ffmpeg, 14, 14, false)
	film := filepath.Join(root, "film.mp4")
	run(t, ffmpeg, "-nostdin", "-v", "error", "-i", mkvFilm, "-map", "0", "-c", "copy", film)
	probe := mustProbe(t, ffprobe, film)
	other, _ := secondRoot(t)
	s := slowRoots(t, root+":"+other, limit, nil)
	ix, err := buildCopyIndex(film, probe.DurationMs, probe.StartTimeNs)
	if err != nil {
		t.Fatal(err)
	}
	calls, whole := s.calls("film.mp4"), len(ix.plan.Segments)
	for n := 1; n <= calls; n++ {
		s.set(nth("film.mp4", n, 5*limit))
		if _, err := buildCopyIndex(film, probe.DurationMs, probe.StartTimeNs); !errors.Is(err, storage.ErrAway) || permanentCopyError(err) {
			t.Errorf("call %d of %d: %v, want storage-away", n, calls, err)
		}
		eventually(t, "the call ends", func() bool { return !storage.Away(film) })
	}
	// Nor is its session one that cannot be copied.
	s.set(nth("film.mp4", 2, 5*limit))
	if _, err := sourceCopyIndex(&source{key: "i1", file: film, probe: probe}); !errors.Is(err, storage.ErrAway) {
		t.Errorf("%v, want storage-away", err)
	}
	eventually(t, "the file is indexed", func() bool {
		ix, err := loadCopyIndex(film, probe.DurationMs, probe.StartTimeNs)
		return err == nil && len(ix.plan.Segments) == whole
	})
}

// The scan of a whole file goes on over a late read, and takes no keyframes
// from one whose root went away: ffprobe makes of a cut input what it can.
func TestAWholeFileScanAndALateRead(t *testing.T) {
	const limit = 100 * time.Millisecond
	captureLog(t)
	root := t.TempDir()
	film := filepath.Join(root, "film.ts")
	if err := os.WriteFile(film, make([]byte, 8<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	other, _ := secondRoot(t)
	s := slowRoots(t, root+":"+other, limit, nil)
	const listed = "cat >/dev/null\necho 'pts_time=1.000000|size=10|flags=K__'"
	list := func(script string) (int, error) {
		kf, err := listKeyframes(context.Background(), fakeBin(t, "ffprobe", script), film, 1<<30)
		return len(kf), err
	}
	s.set(nth("film.ts", 5, limit*3/2))
	if n, err := list(listed); n != 1 || err != nil {
		t.Errorf("over a late read: %d keyframes, %v", n, err)
	}
	// However ffprobe ends at the cut.
	for _, ends := range []string{"", "\nexit 1"} {
		s.set(nil)
		eventually(t, "the calls end", func() bool { return !storage.Away(film) })
		s.set(nth("film.ts", 5, 5*limit))
		if n, err := list(listed + ends); n != 0 || !errors.Is(err, storage.ErrAway) {
			t.Errorf("of a read given up: %d keyframes, %v", n, err)
		}
	}
}

// Calls that are late end no encode that reads its input well: neither a late
// open of the same file nor another request's.
func TestALateCallEndsNoRunningEncode(t *testing.T) {
	const limit = 300 * time.Millisecond
	captureLog(t)
	other, film := secondRoot(t)
	first := t.TempDir()
	state := t.TempDir()
	started := filepath.Join(state, "started")
	inner := windowFFmpeg(t, state, 0, 10, "")
	h := &HLSHandler{Catalog: fakeKatalog(t, film), MediaRoot: first + ":" + other, FFprobeBin: probeFFprobe(t, hevcFilm), CacheDir: t.TempDir(),
		FFmpegBin:       fakeBin(t, "ffmpeg", "touch '"+started+"'\nsleep 1\nexec '"+inner+"' \"$@\""),
		TranscodePreset: "veryfast"}
	ownHLS(t, h)
	s := slowRoots(t, h.MediaRoot, limit, nil)
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() { answered <- get(h, "/api/play/i1/high/0.m4s") }()
	eventually(t, "ffmpeg starts", func() bool { _, err := os.Stat(started); return err == nil })
	s.set(func(_ string, n int) time.Duration {
		if n%2 == 1 {
			return limit * 3 / 2
		}
		return 0
	})
	go func() { _, _ = statMedia(film) }()
	if w := <-answered; w.Code != 200 {
		t.Errorf("the segment: %d %q", w.Code, w.Body)
	}
}

// For a client that has left no file is read.
func TestForAClientThatLeftNoFileIsRead(t *testing.T) {
	captureLog(t)
	l := stageLibrary(t)
	other, film := secondRoot(t)
	roots := l.root + ":" + other
	s := slowRoots(t, roots, time.Second, nil)
	gone, leave := context.WithCancel(context.Background())
	leave()
	req := httptest.NewRequest(http.MethodGet, "/seg.m4s", nil).WithContext(gone)
	servePackagedStatic(httptest.NewRecorder(), req, film, "video/iso.segment", "segment not found")
	st, err := os.Stat(film)
	if err != nil {
		t.Fatal(err)
	}
	serveMediaFile(httptest.NewRecorder(), req, film, st)
	if n := s.calls("film.mkv"); n != 0 {
		t.Errorf("%d calls on its file", n)
	}
}

// A web player gives a segment up when no byte of it came and asks again. The
// read under way goes on: a segment that takes longer than the player waits is
// there for a later try.
func TestASegmentAPlayerGaveUpIsThereWhenItAsksAgain(t *testing.T) {
	const limit = 800 * time.Millisecond
	captureLog(t)
	l := stageLibrary(t)
	other, _ := secondRoot(t)
	roots := l.root + ":" + other
	// an open and five reads of 1 MiB at most: 1.5 limits
	writeFiles(t, map[string]string{filepath.Join(l.version(libNew), "hls", "v0", "seg-00002.m4s"): strings.Repeat("x", 5<<20-1)})
	s := slowRoots(t, roots, limit, nil)
	h := &HLSHandler{Catalog: catalog.New(l.katalog.srv.URL), Packages: l.packages, MediaRoot: roots}
	url := "/api/play/" + libItem + "/v0/seg-00002.m4s"
	if w := get(h, "/api/play/"+libItem+"/v0/playlist.m3u8"); w.Code != 200 {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
	s.set(func(path string, _ int) time.Duration {
		if strings.HasSuffix(path, "seg-00002.m4s") {
			return limit / 4
		}
		return 0
	})
	router := chi.NewRouter()
	router.Route("/api/play/{itemId}", h.Routes)
	for try := 1; try <= 3; try++ {
		ctx, leave := context.WithCancel(context.Background())
		patience := time.AfterFunc(limit, leave)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx))
		gaveUp := !patience.Stop()
		leave()
		if !gaveUp {
			if w.Code != 200 || w.Body.Len() != 5<<20-1 || s.calls("seg-00002.m4s") != 6 {
				t.Errorf("try %d: %d, %d bytes, %d calls", try, w.Code, w.Body.Len(), s.calls("seg-00002.m4s"))
			}
			return
		}
		time.Sleep(limit / 10)
	}
	t.Error("not served in three tries")
}

// A segment removed between its stat and its read was there: with one media
// root it is 500, never 404. A read that was given up stays 503.
func TestASegmentRemovedBetweenStatAndReadIsNotCalledMissing(t *testing.T) {
	captureLog(t)
	l := stageLibrary(t)
	seg := filepath.Join(l.version(libNew), "hls", "v0", "seg-00002.m4s")
	NameRoots(l.root)
	t.Cleanup(func() { storage.SetRoots(nil) })
	var calls atomic.Int32
	t.Cleanup(storage.SetBefore(func(path string) {
		if strings.HasSuffix(path, "v0/seg-00002.m4s") && calls.Add(1) == 2 {
			if err := os.Remove(seg); err != nil {
				t.Error(err)
			}
		}
	}))
	h := &HLSHandler{Catalog: catalog.New(l.katalog.srv.URL), Packages: l.packages, MediaRoot: l.root}
	w := get(h, "/api/play/"+libItem+"/v0/seg-00002.m4s")
	if w.Code != 500 || w.Body.String() != "read failed\n" || w.Header().Get("Cache-Control") != "" || calls.Load() != 2 {
		t.Errorf("%d %q cached %q after %d calls, want 500", w.Code, w.Body, w.Header().Get("Cache-Control"), calls.Load())
	}
	w = httptest.NewRecorder()
	mediaError(w, readError{&os.PathError{Op: "read", Path: seg, Err: storage.ErrAway}}, "segment not found")
	refusedAway(t, "a read given up", w)
}

// A file that is there and cannot be read is no missing one, with one media
// root and with several: 500, without the right to it too (403 would say the
// viewer may not play the title), and nothing of the file's own headers is kept
// with the refusal. Where http.ServeFile answers, with one root, it says 403.
func TestAFileThatCannotBeReadIsNotCalledMissing(t *testing.T) {
	captureLog(t)
	root := t.TempDir()
	other, _ := secondRoot(t)
	writeFiles(t, map[string]string{filepath.Join(root, "closed.vtt"): "WEBVTT\n", filepath.Join(root, "dir.vtt", "x"): ""})
	if err := os.Chmod(filepath.Join(root, "closed.vtt"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop.vtt", filepath.Join(root, "loop.vtt")); err != nil {
		t.Fatal(err)
	}
	for _, roots := range []string{root, root + ":" + other} {
		NameRoots(roots)
		t.Cleanup(func() { storage.SetRoots(nil) })
		for name, status := range map[string]int{"closed.vtt": 500, "loop.vtt": 500, "none.vtt": 404} {
			if name == "closed.vtt" && os.Geteuid() == 0 {
				continue // root reads a file of mode 0
			}
			file := filepath.Join(root, name)
			for how, serve := range map[string]func(http.ResponseWriter, *http.Request){
				"a package file": func(w http.ResponseWriter, r *http.Request) {
					servePackagedStatic(w, r, file, "text/vtt", "not found")
				},
				"a file served as it is": func(w http.ResponseWriter, r *http.Request) {
					st, err := statMedia(file)
					if err != nil {
						mediaError(w, err, "not found")
						return
					}
					serveMediaFile(w, r, file, st)
				},
			} {
				want := status
				if name == "closed.vtt" && how == "a file served as it is" && storage.Further() == 0 {
					want = 403 // http.ServeFile's own answer
				}
				w := httptest.NewRecorder()
				for _, h := range []string{"Cache-Control", "ETag", "Last-Modified"} {
					w.Header().Set(h, "of the file")
				}
				serve(w, httptest.NewRequest(http.MethodGet, "/"+name, nil))
				if w.Code != want {
					t.Errorf("%d roots: %s, %s: %d %q, want %d", 1+storage.Further(), name, how, w.Code, w.Body, want)
				}
				for _, h := range []string{"Cache-Control", "ETag", "Last-Modified"} {
					if v := w.Header().Get(h); v != "" {
						t.Errorf("%d roots: %s, %s: a %d with %s %q", 1+storage.Further(), name, how, w.Code, h, v)
					}
				}
				if strings.Contains(w.Body.String(), root) {
					t.Errorf("%s: %q names the path", name, w.Body)
				}
			}
		}
	}
}

// A file replaced between its stat and its open is served as the one that was
// opened, whole and with its own size and tag.
func TestAFileReplacedBetweenStatAndOpenIsServedWhole(t *testing.T) {
	other, _ := secondRoot(t)
	for _, several := range []bool{false, true} {
		for _, now := range []string{"0123456789ABCDEF", "01"} {
			root := t.TempDir()
			file := filepath.Join(root, "a.vtt")
			writeFiles(t, map[string]string{file: "01234567"})
			st, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			if several {
				NameRoots(root + ":" + other)
			} else {
				NameRoots(root)
			}
			t.Cleanup(func() { storage.SetRoots(nil) })
			writeFiles(t, map[string]string{file + ".new": now})
			if err := os.Rename(file+".new", file); err != nil {
				t.Fatal(err)
			}
			was := fileTag(st.Size(), st.ModTime())
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", was)
				serveMediaFile(w, r, file, st)
			}))
			res, err := http.Get(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			var body bytes.Buffer
			_, err = body.ReadFrom(res.Body)
			_ = res.Body.Close()
			srv.Close()
			if err != nil || body.String() != now || res.ContentLength != int64(len(now)) {
				t.Errorf("several roots %v: %q of %d, %v; the file is %q", several, body.String(), res.ContentLength, err, now)
			}
			if several && res.Header.Get("ETag") == was {
				t.Error("tagged as the file before it")
			}
		}
	}
}
