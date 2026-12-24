package play

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/catalog"
)

// A limit compares the height a quality is named by, so a wide picture
// counts as the 16:9 frame as wide, and what has no known size is over every
// limit. (highest quality)
func TestALimitComparesTheNamedHeight(t *testing.T) {
	cases := []struct {
		w, h, limit int
		want        bool
	}{
		{1920, 1080, 1080, true},
		{1920, 800, 1080, true}, // a scope film is 1080p
		{1920, 800, 720, false}, // not the 720p its height alone would pass
		{1920, 818, 1080, true},
		{3840, 1606, 1080, false}, // 2160p, not the 1606 lines
		{2560, 1080, 1080, false}, // 1440p
		{3840, 2160, 2160, true},
		{4096, 2160, 2160, true},
		{854, 480, 480, true},
		{1280, 720, 480, false},
		{0, 720, 720, true}, // width not known: the height is the step
		{1920, 0, 2160, false},
		{0, 0, 2160, false},
		{0, 0, 0, true}, // no limit
		{7680, 4320, 0, true},
	}
	for _, tc := range cases {
		if got := (Caps{Limit: tc.limit}).fits(tc.w, tc.h); got != tc.want {
			t.Errorf("%dx%d within %d: %v, want %v", tc.w, tc.h, tc.limit, got, tc.want)
		}
	}
}

// The master of a package leaves out every rung over the limit, its I-frame
// playlist with it, and a q that names one plays the ladder. (highest
// quality)
func TestALimitedMasterHasNoTallerRung(t *testing.T) {
	h := &HLSHandler{Packages: usePackages(t, filepath.Join("testdata", "packages")), CacheDir: t.TempDir()}
	cases := []struct {
		name, query string
		rungs       []string
	}{
		{"no limit: the HEVC top rung", "?caps=avc,hvc,aac", []string{"v0"}},
		{"1080: the H.264 rungs, the HEVC one being 2160p", "?caps=avc,hvc,aac&max_height=1080", []string{"v1", "v2"}},
		{"720", "?caps=avc,hvc,aac&max_height=720", []string{"v2"}},
		{"q naming a taller rung plays the ladder", "?caps=avc,hvc,aac&max_height=1080&q=v0", []string{"v1", "v2"}},
		{"q naming a rung within it", "?caps=avc,hvc,aac&max_height=1080&q=v2", []string{"v2"}},
		{"2160", "?caps=avc,hvc,aac&max_height=2160", []string{"v0"}},
		{"the strictest of two", "?caps=avc,hvc,aac&max_height=2160&max_height=720", []string{"v2"}},
	}
	for _, tc := range cases {
		// twice: the second is the cached one
		for range 2 {
			w := get(h, "/api/play/"+pkgUHD+"/master.m3u8"+tc.query)
			if w.Code != http.StatusOK {
				t.Fatalf("%s: %d %q", tc.name, w.Code, w.Body)
			}
			var got []string
			for _, v := range parseMaster(w.Body.String()).variants {
				if !slices.Contains(got, v.rung) {
					got = append(got, v.rung)
				}
			}
			if !reflect.DeepEqual(got, tc.rungs) {
				t.Errorf("%s: rungs %v, want %v\n%s", tc.name, got, tc.rungs, w.Body)
			}
			for _, r := range servedIFrames(w.Body.String()) {
				if !slices.Contains(tc.rungs, r) {
					t.Errorf("%s: I-frame playlist of %s\n%s", tc.name, r, w.Body)
				}
			}
		}
	}
}

// A packaged playlist a client may keep is kept for its own credential's
// header: one address, two people, two lists. The 304 that renews it says so
// too. (highest quality)
func TestAKeptPlaylistVariesByCredential(t *testing.T) {
	h := &HLSHandler{Packages: usePackages(t, filepath.Join("testdata", "packages")), CacheDir: t.TempDir()}
	router := chi.NewRouter()
	router.Route("/api/play/{itemId}", h.Routes)
	for _, route := range []string{"master.m3u8?caps=avc", "v1/playlist.m3u8"} {
		w := get(h, "/api/play/"+pkgUHD+"/"+route)
		if w.Code != 200 || w.Header().Get("Vary") != "Authorization" || w.Header().Get("Cache-Control") != "private, max-age=60" {
			t.Errorf("%s: %d, %v", route, w.Code, w.Header())
		}
		renew := httptest.NewRequest(http.MethodGet, "/api/play/"+pkgUHD+"/"+route, nil)
		renew.Header.Set("If-None-Match", w.Header().Get("ETag"))
		again := httptest.NewRecorder()
		router.ServeHTTP(again, renew)
		if again.Code != http.StatusNotModified || again.Header().Get("Vary") != "Authorization" {
			t.Errorf("%s renewed: %d, %v", route, again.Code, again.Header())
		}
	}
}

// A master that is served as it is packaged — one rung and one audio group
// left, or a client that decodes none of them — has no taller rung either.
// (highest quality)
func TestAMasterServedAsPackagedHasNoTallerRung(t *testing.T) {
	body := "#EXTM3U\n" +
		`#EXT-X-STREAM-INF:BANDWIDTH=8000000,CODECS="avc1.640028",RESOLUTION=1920x1080` + "\nv0/playlist.m3u8\n" +
		`#EXT-X-STREAM-INF:BANDWIDTH=700000,CODECS="avc1.64001e",RESOLUTION=854x480` + "\nv1/playlist.m3u8\n" +
		`#EXT-X-STREAM-INF:BANDWIDTH=600000,CODECS="avc1.64001e"` + "\nv2/playlist.m3u8\n" +
		`#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1,CODECS="avc1.640028",RESOLUTION=1920x1080,URI="v0/iframes.m3u8"` + "\n"
	for name, caps := range map[string]Caps{
		"one rung left":   {Video: map[string]bool{"h264": true}, Limit: 720},
		"it decodes none": {Video: map[string]bool{}, Limit: 720},
	} {
		served := serveLadder(body, caps, "v0", nil).body
		if !strings.Contains(served, "v1/playlist.m3u8") || strings.Contains(served, "v0/") || strings.Contains(served, "v2/") {
			t.Errorf("%s: a rung over 720, or of no known size:\n%s", name, served)
		}
	}
}

// /play/info of a limited request lists no taller rung and describes one
// within the limit. (highest quality)
func TestALimitedInfoHasNoTallerRung(t *testing.T) {
	packages := usePackages(t, filepath.Join("testdata", "packages"))
	all, _ := getInfo(t, packages, pkgUHD, "?caps=avc,hvc,aac")
	if all.Height != 2160 {
		t.Fatalf("no limit: %dx%d", all.Width, all.Height)
	}
	for _, query := range []string{"?caps=avc,hvc,aac&max_height=1080", "?caps=avc,hvc,aac&max_height=1080&q=v0"} {
		info, _ := getInfo(t, packages, pkgUHD, query)
		if info.Mode != "packaged" || info.Width != 1920 || info.Height != 1080 || info.VideoCodec != "avc1.640028" {
			t.Errorf("%s: %s %dx%d %s", query, info.Mode, info.Width, info.Height, info.VideoCodec)
		}
		var ids []string
		for _, q := range info.Qualities {
			ids = append(ids, q["name"].(string))
		}
		if !reflect.DeepEqual(ids, []string{"auto", "v1", "v2"}) {
			t.Errorf("%s: qualities %v", query, ids)
		}
	}
	// The record's first rung is the taller one: what is described is not it,
	// even with the client decoding only rungs the ladder would not start on.
	info, _ := getInfo(t, packages, pkgUHD, "?caps=avc,hvc,aac&max_height=720")
	if info.Height != 720 || len(info.Qualities) != 0 {
		t.Errorf("720: %dx%d, qualities %v", info.Width, info.Height, info.Qualities)
	}
}

// A playlist, an I-frame playlist, the init and a segment of a taller rung
// answer 403 by their own addresses; a rung within the limit and the audio
// do not. (highest quality)
func TestATallerRenditionAnswers403ByItsOwnAddress(t *testing.T) {
	h := &HLSHandler{Packages: usePackages(t, filepath.Join("testdata", "packages")), CacheDir: t.TempDir()}
	base := "/api/play/" + pkgUHD + "/"
	for _, file := range []string{"playlist.m3u8", "iframes.m3u8", "init.mp4", "seg-00001.m4s"} {
		// cached first without a limit
		unlimited := get(h, base+"v0/"+file).Code
		if unlimited == http.StatusForbidden {
			t.Errorf("v0/%s without a limit: 403", file)
		}
		for rend, want := range map[string]bool{"v0": true, "v1": false, "v2": false, "a0": false, "v7": true} {
			code := get(h, base+rend+"/"+file+"?max_height=1080").Code
			if (code == http.StatusForbidden) != want {
				t.Errorf("%s/%s held to 1080: %d, want 403 %v", rend, file, code, want)
			}
		}
		if code := get(h, base+"v1/"+file+"?max_height=720").Code; code != http.StatusForbidden {
			t.Errorf("v1/%s held to 720: %d", file, code)
		}
	}
}

// An extra is held as a title is: its master and /info without the taller
// rung, the rung's own addresses 403. (highest quality)
func TestAnExtraIsHeldToTheLimit(t *testing.T) {
	h := &HLSHandler{Packages: usePackages(t, filepath.Join("testdata", "packages")),
		CacheDir: t.TempDir(), FFmpegBin: fakeBin(t, "ffmpeg", "exit 1")}
	captureLog(t)
	url := func(route, query string) string { return extraURL(pkgStereoLadder, extraTrailer, route) + query }
	w := get(h, url("master.m3u8", "?caps=avc,aac&max_height=480"))
	if w.Code != 200 || strings.Contains(w.Body.String(), "v0/") || !strings.Contains(w.Body.String(), "v1/") {
		t.Errorf("master held to 480: %d\n%s", w.Code, w.Body)
	}
	info, _ := extraInfo(t, h, pkgStereoLadder, extraTrailer, "?caps=avc,aac&max_height=480")
	if info.Height != 480 || len(info.Qualities) != 0 {
		t.Errorf("info held to 480: %dx%d %v", info.Width, info.Height, info.Qualities)
	}
	for _, file := range []string{"playlist.m3u8", "iframes.m3u8", "init.mp4", "seg-00001.m4s"} {
		if code := get(h, url("v0/"+file, "?max_height=480")).Code; code != http.StatusForbidden {
			t.Errorf("v0/%s held to 480: %d", file, code)
		}
		if code := get(h, url("v1/"+file, "?max_height=480")).Code; code == http.StatusForbidden {
			t.Errorf("v1/%s held to 480: 403", file)
		}
		if code := get(h, url("v0/"+file, "?max_height=720")).Code; code == http.StatusForbidden {
			t.Errorf("v0/%s held to 720: 403", file)
		}
	}
}

// A title whose package holds nothing within the limit plays from what is
// made as it plays, within the limit. (highest quality)
func TestAPackageWithNothingWithinTheLimitPlaysOnTheFly(t *testing.T) {
	h, ph, _ := unionPackage(t, false, commentaryFirst.stereo, commentaryFirst.surround)
	state := t.TempDir()
	h.FFmpegBin = windowFFmpeg(t, state, 0, 10, "")
	quiesce(t, h)
	base := "/api/play/" + unionItem + "/"
	w := get(h, base+"master.m3u8?caps=avc,hvc,aac&max_height=720")
	_, variants := copyMaster(w.Body.String())
	if w.Code != 200 || len(variants) != 1 || variants[0]["RESOLUTION"] != "1280x720" ||
		variants[0]["uri"] != "high/index.m3u8?caps=avc,hvc,aac&max_height=720" {
		t.Fatalf("master: %d\n%s", w.Code, w.Body)
	}
	if code := get(h, base+"v0/playlist.m3u8?max_height=720").Code; code != http.StatusForbidden {
		t.Errorf("the package's rung: %d", code)
	}
	if code := get(h, base+"high/0.m4s?caps=avc,hvc,aac&max_height=720").Code; code != http.StatusOK {
		t.Fatalf("a segment of the ladder: %d", code)
	}
	waitProductions(t, h)
	for _, run := range ffmpegRuns(t, state) {
		if vf := argAfter(run, "-vf"); vf != "" && !strings.Contains(vf, "1280:720") {
			t.Errorf("encodes %q, not the 720 box", vf)
		}
	}
	got := getPlay(ph, base+"info?caps=avc,hvc,aac&max_height=720")
	if got.Code != 200 || !strings.Contains(got.Body.String(), `"mode":"transcode"`) ||
		strings.Contains(got.Body.String(), "1080p") || !strings.Contains(got.Body.String(), "Medium (720p)") {
		t.Errorf("info: %d %s", got.Code, got.Body)
	}
}

// An original over the limit is not played as it is: no master sends there,
// its copy routes answer 403, and the ladder encodes within the limit.
// (highest quality)
func TestAnOriginalOverTheLimitIsNeverCopied(t *testing.T) {
	inPlaceWarms(t)
	captureLog(t)
	probe := liveProbe("mov,mp4,m4a,3gp,3g2,mj2", "h264", 3840, 2160, "aac", "20.021")
	h, _, file := liveOriginal(t, probe, nil, LiveWorkerOff)
	ph := &Handler{Catalog: h.Catalog, MediaRoot: h.MediaRoot, FFprobeBin: h.FFprobeBin, CacheDir: h.CacheDir, HLS: h}
	plannedCopy(t, h, file)
	const caps = "?caps=avc,aac"
	if body := get(h, "/api/play/i1/master.m3u8"+caps).Body.String(); !strings.Contains(body, "copy/index.m3u8") {
		t.Fatalf("no limit: %s", body)
	}
	waitProductions(t, h)
	w := get(h, "/api/play/i1/master.m3u8"+caps+"&max_height=1080")
	_, variants := copyMaster(w.Body.String())
	if w.Code != 200 || len(variants) != 1 || variants[0]["RESOLUTION"] != "1920x1080" || !strings.HasPrefix(variants[0]["uri"], "high/") {
		t.Errorf("master held to 1080: %d\n%s", w.Code, w.Body)
	}
	for _, route := range []string{"copy/index.m3u8", "copy/init.mp4", "copy/0.m4s", "video/index.m3u8", "video/init.mp4", "video/0.m4s",
		"audiocopy0/index.m3u8"} {
		if code := get(h, "/api/play/i1/"+route+caps+"&max_height=1080").Code; code != http.StatusForbidden {
			t.Errorf("%s held to 1080: %d", route, code)
		}
		if code := get(h, "/api/play/i1/"+route+caps+"&max_height=2160").Code; code == http.StatusForbidden {
			t.Errorf("%s held to 2160: 403", route)
		}
	}
	got := getPlay(ph, "/api/play/i1/info"+caps+"&max_height=1080")
	if got.Code != 200 || !strings.Contains(got.Body.String(), `"mode":"transcode"`) || strings.Contains(got.Body.String(), "2160p") {
		t.Errorf("info held to 1080: %d %s", got.Code, got.Body)
	}
}

// With the original's size not known nothing made of it is within a limit:
// the ladder answers 403. (highest quality)
func TestASourceOfUnknownSizeIsNotEncodedForALimitedRequest(t *testing.T) {
	inPlaceWarms(t)
	captureLog(t)
	h, _, _ := liveOriginal(t, liveProbe("matroska,webm", "hevc", 0, 0, "aac", "20.021"), nil, LiveWorkerOff)
	for _, route := range []string{"high/index.m3u8", "high/init.mp4", "medium/0.m4s"} {
		if code := get(h, "/api/play/i1/"+route+"?max_height=1080").Code; code != http.StatusForbidden {
			t.Errorf("%s held to 1080: %d", route, code)
		}
		if code := get(h, "/api/play/i1/"+route).Code; code != http.StatusOK {
			t.Errorf("%s with no limit: %d", route, code)
		}
	}
}

// What the transcode ladder makes for a limited request is no taller than the
// limit: for a segment, an init and a prewarm. (highest quality)
func TestTheLadderEncodesWithinTheLimit(t *testing.T) {
	for _, tc := range []struct{ route, limit, scale string }{
		{"high/0.m4s", "720", "scale=1280:720,"}, // high is 1080 without a limit
		{"high/init.mp4", "720", "scale=1280:720,"},
		{"prewarm", "480", "scale=854:480,"},
	} {
		t.Run(tc.route, func(t *testing.T) {
			inPlaceWarms(t)
			captureLog(t)
			probe := liveProbe("matroska,webm", "h264", 3840, 2160, "aac", "20.021")
			h, state, _ := liveOriginal(t, probe, nil, LiveWorkerOff)
			url := "/api/play/i1/" + tc.route + "?max_height=" + tc.limit
			if tc.route == "prewarm" { // a POST, unlike the player's requests
				router := chi.NewRouter()
				router.Route("/api/play/{itemId}", h.Routes)
				router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, url, nil))
			} else {
				get(h, url)
			}
			waitProductions(t, h)
			args, err := os.ReadFile(filepath.Join(state, "args"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(args), tc.scale) {
				t.Errorf("held to %s, encoded without %q:\n%s", tc.limit, tc.scale, args)
			}
		})
	}
}

// A file gone from the folder answered is looked for once more: in the folder
// found then, a rendition of the same id is held to the limit as well.
// (highest quality)
func TestAFileFoundAnewIsHeldToo(t *testing.T) {
	const item = "6c6c6c6c-0000-4000-8000-00000000006c"
	pkg := func(resolution, width, height string) string {
		dir := filepath.Join(t.TempDir(), item)
		for name, body := range map[string]string{
			".complete": "done\n",
			"manifest.json": `{"version":2,"itemId":"` + item + `","renditions":{"video":[{"id":"v0","dir":"hls/v0",` +
				`"codec":"avc1.640028","width":` + width + `,"height":` + height + `}],"audio":[]}}`,
			"hls/master.m3u8": "#EXTM3U\n" + `#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS="avc1.640028",RESOLUTION=` + resolution +
				"\nv0/playlist.m3u8\n",
			"hls/v0/playlist.m3u8": "#EXTM3U\n#EXT-X-ENDLIST\n",
		} {
			p := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	small, tall := pkg("1280x720", "1280", "720"), pkg("1920x1080", "1920", "1080")
	usePackages(t, t.TempDir())
	f := newFakeLibrary(t)
	f.setItem(catalog.Playback{ItemID: item, Package: &catalog.PackageRef{Dir: small, Record: "manifest.json"}})
	packages := f.resolver()
	now := time.Now()
	packages.now = func() time.Time { return now }
	h := &HLSHandler{Catalog: noAsset(t), Packages: packages, CacheDir: t.TempDir()}
	url := "/api/play/" + item + "/v0/playlist.m3u8?max_height=720"
	if code := get(h, url).Code; code != http.StatusOK {
		t.Fatalf("the 720p rung held to 720: %d", code)
	}
	if err := os.Remove(filepath.Join(small, "hls", "v0", "playlist.m3u8")); err != nil {
		t.Fatal(err)
	}
	f.setItem(catalog.Playback{ItemID: item, Package: &catalog.PackageRef{Dir: tall, Record: "manifest.json"}})
	now = now.Add(2 * resolveRefetchMin) // a missing file asks again
	if w := get(h, url); w.Code != http.StatusNotFound {
		t.Errorf("the 1080p rung found anew, held to 720: %d %q", w.Code, w.Body)
	}
}
