package play

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/catalog"
)

// extraTrailer is a trailer of pkgStereoLadder under testdata/packages/extras,
// as the packager's extras mode lays it out with EXTRA_LADDER=720p:h264,
// 480p:h264: pkgStereoLadder's H.264 rungs, v0 720p and v1 480p, and its
// English stereo track, their media playlists as the packager wrote them
// there; the master as the packager assembles it for them; a manifest naming
// the title the extra belongs to (parentId) and its kind (extraKind), without
// trickplay.
const extraTrailer = "7a11e700-0000-4000-8000-000000000009"

// extraURL is the path of route under the extra extra of the title item.
func extraURL(item, extra, route string) string {
	return "/api/play/" + item + "/extras/" + extra + "/" + route
}

// An extra's master is the client's share of its ladder, as an item's is, its
// URIs carrying the request's query (the stream token, caps, q) so every
// rendition fetch is authorised and answered for the same client. A client
// that decodes none of its rungs is served the live path from the extra's
// package, as an item's package has (TestAnExtraPlaysOnTheFlyFromItsPackage).
func TestExtraMasterIsTheClientsShareOfItsLadder(t *testing.T) {
	h := &HLSHandler{Packages: usePackages(t, filepath.Join("testdata", "packages")),
		CacheDir: t.TempDir(), FFmpegBin: fakeBin(t, "ffmpeg", "exit 1")}
	ownHLS(t, h)
	captureLog(t)
	const query = "?stream=dXNlci0xfDE3OTEwNjI5NDM.c2ln&caps=avc,aac"
	w := get(h, extraURL(pkgStereoLadder, extraTrailer, "master.m3u8"+query))
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/vnd.apple.mpegurl" {
		t.Fatalf("master: %d %q %q", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
	body := w.Body.String()
	if got := servedVariants(body); !reflect.DeepEqual(got, []string{"v0/audio", "v1/audio"}) {
		t.Errorf("variants %v:\n%s", got, body)
	}
	for _, uri := range []string{"\nv0/playlist.m3u8" + query + "\n", "\nv1/playlist.m3u8" + query + "\n",
		`URI="a0/playlist.m3u8` + query + `"`, `URI="v0/iframes.m3u8` + query + `"`, `URI="v1/iframes.m3u8` + query + `"`} {
		if !strings.Contains(body, uri) {
			t.Errorf("master lacks %q:\n%s", uri, body)
		}
	}

	both := []string{"v0/audio", "v1/audio"}
	for _, tc := range []struct {
		name, query string
		variants    []string
	}{
		{"H.264 capped at 480: the 480p rung", "?caps=avc:480,aac", []string{"v1/audio"}},
		{"a quality pick", "?caps=avc,aac&q=v0", []string{"v0/audio"}},
		{"no caps (the default set): H.264", "", both},
		{"an HEVC client: the H.264 ladder", "?caps=avc,hvc,aac,eac3", both},
		{"a client that says it decodes no H.264: on the fly", "?caps=hvc,aac", []string{"high/aud"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := get(h, extraURL(pkgStereoLadder, extraTrailer, "master.m3u8"+tc.query))
			if w.Code != 200 {
				t.Fatalf("master: %d %q", w.Code, w.Body)
			}
			if got := servedVariants(w.Body.String()); !reflect.DeepEqual(got, tc.variants) {
				t.Errorf("variants %v, want %v:\n%s", got, tc.variants, w.Body)
			}
			var rungs []string
			for _, v := range tc.variants {
				if strings.HasSuffix(v, "/audio") {
					rungs = append(rungs, strings.TrimSuffix(v, "/audio"))
				}
			}
			if got := servedIFrames(w.Body.String()); !reflect.DeepEqual(got, rungs) {
				t.Errorf("I-frame playlists %v, want %v", got, rungs)
			}
		})
	}
}

// An extra's renditions are served as an item's are: the media playlists,
// their URIs carrying the request's query, the init segments and the media
// segments (ranges and all), the I-frame playlists, and a WebVTT rendition
// where the package has one. What the package has not, and the routes of an
// item that an extra has none of (trickplay), are 404.
func TestExtraRenditionsAreServed(t *testing.T) {
	h := &HLSHandler{Packages: stagePackages(t, nil, extraTrailer)}
	const query = "?stream=dXNlci0xfDE3OTEwNjI5NDM.c2ln&caps=avc,aac"
	url := func(route string) string { return extraURL(pkgStereoLadder, extraTrailer, route) }
	for _, rend := range []string{"v0", "v1", "a0"} {
		w := get(h, url(rend+"/playlist.m3u8"+query))
		if w.Code != 200 || w.Header().Get("Content-Type") != "application/vnd.apple.mpegurl" {
			t.Fatalf("%s playlist: %d %q %q", rend, w.Code, w.Header().Get("Content-Type"), w.Body)
		}
		// the init named by its own version as well (serveRenditionPlaylist)
		for _, uri := range []string{`#EXT-X-MAP:URI="init.mp4` + query + `&init=`, "\nseg-00001.m4s" + query + "\n", "\nseg-00004.m4s" + query + "\n"} {
			if !strings.Contains(w.Body.String(), uri) {
				t.Errorf("%s playlist lacks %q:\n%s", rend, uri, w.Body)
			}
		}
		for file, ctype := range map[string]string{"init.mp4": "video/mp4", "seg-00001.m4s": "video/iso.segment", "seg-00004.m4s": "video/iso.segment"} {
			w := get(h, url(rend+"/"+file+query))
			if w.Code != 200 || w.Header().Get("Content-Type") != ctype || w.Body.String() != "media "+file {
				t.Errorf("%s/%s: %d %q %q", rend, file, w.Code, w.Header().Get("Content-Type"), w.Body)
			}
		}
	}
	for _, rend := range []string{"v0", "v1"} {
		w := get(h, url(rend+"/iframes.m3u8"+query))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "#EXT-X-I-FRAMES-ONLY") ||
			!strings.Contains(w.Body.String(), "\nseg-00001.m4s"+query+"\n") {
			t.Errorf("%s I-frames: %d %q", rend, w.Code, w.Body)
		}
	}

	// A range of a segment.
	r := chi.NewRouter()
	r.Route("/api/play/{itemId}", h.Routes)
	req := httptest.NewRequest(http.MethodGet, url("v0/seg-00002.m4s"), nil)
	req.Header.Set("Range", "bytes=0-4")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusPartialContent || w.Body.String() != "media" {
		t.Errorf("range: %d %q", w.Code, w.Body)
	}

	// A WebVTT rendition, as an extra with a subtitle track has one.
	root := filepath.Join(testPackagesRoot, "extras", extraTrailer[:2], extraTrailer, "hls", "s0")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	const cue = "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello.\n"
	for name, body := range map[string]string{
		"playlist.m3u8": "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.000,\nseg-00001.vtt\n#EXT-X-ENDLIST\n",
		"seg-00001.vtt": cue,
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if w := get(h, url("s0/playlist.m3u8"+query)); w.Code != 200 || !strings.Contains(w.Body.String(), "\nseg-00001.vtt"+query+"\n") {
		t.Errorf("s0 playlist: %d %q", w.Code, w.Body)
	}
	if w := get(h, url("s0/seg-00001.vtt"+query)); w.Code != 200 || w.Header().Get("Content-Type") != "text/vtt; charset=utf-8" || w.Body.String() != cue {
		t.Errorf("s0 segment: %d %q %q", w.Code, w.Header().Get("Content-Type"), w.Body)
	}

	for _, route := range []string{
		"v2/playlist.m3u8", "a1/init.mp4", "v0/seg-00009.m4s", "v1/seg-00001.vtt", "s0/init.mp4", "s1/seg-00001.vtt",
		"a0/iframes.m3u8", "trickplay/thumbnails.vtt", "trickplay/sprite-1.jpg", "info/x", "master.m3u8/x",
	} {
		if w := get(h, url(route)); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", route, w.Code)
		}
	}
}

// An extra plays only under its own title, once it is complete: every route
// of it, its /info too, is 404 under another title than the one katalog-api
// answers it as an extra of (a packaged one, one without a package, the
// extra's own id), for an extra katalog-api does not know (not packaged,
// removed) or answers with no title, while its package is not complete
// (.complete missing), and for an id that is no UUID or the id of an item's
// package. When katalog-api answers it as another title's, that title's it
// is from the next lookup on; while katalog-api cannot say, 502.
func TestAnExtraIsServedOnlyUnderItsTitle(t *testing.T) {
	routes := []string{"master.m3u8", "info", "v0/playlist.m3u8", "a0/playlist.m3u8", "v0/iframes.m3u8", "v0/init.mp4",
		"v0/seg-00001.m4s", "a0/seg-00004.m4s"}
	var h *HLSHandler
	codes := func(item, extra string) map[string]int {
		out := map[string]int{}
		for _, route := range routes {
			out[route] = get(h, extraURL(item, extra, route)).Code
		}
		return out
	}
	all := func(code int) map[string]int {
		out := map[string]int{}
		for _, route := range routes {
			out[route] = code
		}
		return out
	}
	check := func(t *testing.T, item, extra string, want int) {
		t.Helper()
		if got := codes(item, extra); !reflect.DeepEqual(got, all(want)) {
			t.Errorf("/api/play/%s/extras/%s: %v, want %d", item, extra, got, want)
		}
	}

	h = &HLSHandler{Packages: stagePackages(t, nil, extraTrailer)}
	check(t, pkgStereoLadder, extraTrailer, http.StatusOK)
	for _, other := range []string{pkgLadder, "00000000-0000-4000-8000-000000000000", extraTrailer, strings.ToUpper(pkgStereoLadder)} {
		check(t, other, extraTrailer, http.StatusNotFound)
	}
	for _, id := range []string{
		"7", "7a11e700", "7a11e700-0000-4000-8000-00000000000", "7a11e700-0000-4000-8000-0000000000091",
		"7a11e700-0000-4000-8000-00000000000g", "7a11e700_0000_4000_8000_000000000009", "..",
		"..%2F..%2Fmovies%2F57%2F" + pkgStereoLadder, pkgStereoLadder,
		"7a11e700-0000-4000-8000-00000000000a", // a UUID katalog-api knows no extra of
	} {
		check(t, pkgStereoLadder, id, http.StatusNotFound)
	}

	// Not complete: its package is in place, its .complete not yet.
	dir := filepath.Join(testPackagesRoot, "extras", extraTrailer[:2], extraTrailer)
	if err := os.Remove(filepath.Join(dir, ".complete")); err != nil {
		t.Fatal(err)
	}
	check(t, pkgStereoLadder, extraTrailer, http.StatusNotFound)

	// katalog-api names no title.
	f := newFakeLibrary(t)
	h = &HLSHandler{Packages: f.resolver()}
	stagePackages(t, nil, extraTrailer)
	dir = filepath.Join(testPackagesRoot, "extras", extraTrailer[:2], extraTrailer)
	f.setExtra(catalog.ExtraPlayback{ExtraID: extraTrailer, Dir: dir, Record: "manifest.json"})
	check(t, pkgStereoLadder, extraTrailer, http.StatusNotFound)

	// katalog-api answers it as another title's: that one's from the next
	// lookup on — the title in its manifest no longer counts.
	now := time.Now()
	h = &HLSHandler{Packages: f.resolver()}
	h.Packages.now = func() time.Time { return now }
	f.setExtra(catalog.ExtraPlayback{ExtraID: extraTrailer, ItemID: pkgStereoLadder, Dir: dir, Record: "manifest.json"})
	check(t, pkgStereoLadder, extraTrailer, http.StatusOK)
	f.setExtra(catalog.ExtraPlayback{ExtraID: extraTrailer, ItemID: pkgLadder, Dir: dir, Record: "manifest.json"})
	now = now.Add(resolveFresh + time.Second)
	get(h, extraURL(pkgLadder, extraTrailer, "master.m3u8")) // the stale answer, revalidated meanwhile
	waitLookups(t, h.Packages)
	check(t, pkgStereoLadder, extraTrailer, http.StatusNotFound)
	check(t, pkgLadder, extraTrailer, http.StatusOK)

	// katalog-api down, nothing cached.
	captureLog(t)
	f.setDown(true)
	h = &HLSHandler{Packages: f.resolver()}
	check(t, pkgLadder, extraTrailer, http.StatusBadGateway)
}

// An extra in the library (<title>/extras/<extraId>/, read by its
// package.json) is served as one in the package store is.
func TestALibraryExtraIsServed(t *testing.T) {
	l := stageLibrary(t)
	dir := filepath.Join(l.item, "extras", libExtra)
	l.katalog.setExtra(catalog.ExtraPlayback{ExtraID: libExtra, ItemID: libItem, Dir: dir, Record: "package.json"})
	h := &HLSHandler{Packages: l.packages}
	w := get(h, extraURL(libItem, libExtra, "master.m3u8?caps=avc,aac"))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "\nv0/playlist.m3u8?caps=avc,aac\n") {
		t.Fatalf("master: %d\n%s", w.Code, w.Body)
	}
	if w := get(h, extraURL(libItem, libExtra, "v1/seg-00002.m4s")); w.Code != 200 || w.Body.String() != "e3e3e3e3 seg-00002.m4s" {
		t.Errorf("segment: %d %q", w.Code, w.Body)
	}
	if w := get(h, extraURL(libExtra, libExtra, "master.m3u8")); w.Code != 404 {
		t.Errorf("under its own id: %d", w.Code)
	}
}

// extraInfo is GET /api/play/{item}/extras/{extra}/info{query} on h: its
// fields as a client reads them, and each as it is on the wire.
func extraInfo(t *testing.T, h *HLSHandler, item, extra, query string) (playInfo, map[string]json.RawMessage) {
	t.Helper()
	w := get(h, extraURL(item, extra, "info"+query))
	var info playInfo
	var raw map[string]json.RawMessage
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" ||
		json.Unmarshal(w.Body.Bytes(), &info) != nil || json.Unmarshal(w.Body.Bytes(), &raw) != nil {
		t.Fatalf("info%s: %d %q %q", query, w.Code, w.Header().Get("Content-Type"), w.Body)
	}
	return info, raw
}

// An extra's /info is a title's /play/info of its package, for the client
// its master serves: packaged for one that decodes a rung of it (the rung it
// starts on or picked with q, the rungs it may pick, the extra's own title),
// on the fly for one that decodes none, by the same caps and q. Its
// pictureArea is the extra's own answer's, of the frame served, the same
// fractions on each rung; none where katalog-api answers none. An extra in
// the library names no title, as its title's records are not its own. Under
// another title, 404, as on every route of the extra.
func TestAnExtrasInfoIsItsPackagesAsItsMasterServesIt(t *testing.T) {
	stagePackages(t, nil, extraTrailer)
	dir := filepath.Join(testPackagesRoot, "extras", extraTrailer[:2], extraTrailer)
	f := newFakeLibrary(t)
	// The trailer's 1280x720 frame, letterboxed as letterbox is in 1920x1080.
	area := &catalog.PictureArea{FrameWidth: 1280, FrameHeight: 720, Y: 92, Width: 1280, Height: 536}
	f.setExtra(catalog.ExtraPlayback{ExtraID: extraTrailer, ItemID: pkgStereoLadder, Dir: dir, Record: "manifest.json", PictureArea: area})
	h := &HLSHandler{Packages: f.resolver()}
	ladder := []string{"auto Auto", "v0 Medium (720p)", "v1 Low (480p)"}
	for _, tc := range []struct {
		name, query, mode, codec string
		w, h                     int
		qualities                []string
	}{
		{"packaged", "?caps=avc,aac", "packaged", "avc1.64001f", 1280, 720, ladder},
		{"a rung picked", "?caps=avc,aac&q=v1", "packaged", "avc1.64001e", 854, 480, ladder},
		{"no caps (the default set)", "", "packaged", "avc1.64001f", 1280, 720, ladder},
		{"a client that decodes no H.264: on the fly", "?caps=hvc,aac", "transcode", "h264", 1280, 720,
			[]string{"high Medium (720p)", "medium Medium (720p)", "low Low (480p)"}},
	} {
		info, raw := extraInfo(t, h, pkgStereoLadder, extraTrailer, tc.query)
		if info.Mode != tc.mode || info.VideoCodec != tc.codec || info.Width != tc.w || info.Height != tc.h {
			t.Errorf("%s: %s %s %dx%d, want %s %s %dx%d", tc.name, info.Mode, info.VideoCodec, info.Width, info.Height, tc.mode, tc.codec, tc.w, tc.h)
		}
		if got := qualityNames(info.Qualities); !reflect.DeepEqual(got, tc.qualities) {
			t.Errorf("%s: qualities %v, want %v", tc.name, got, tc.qualities)
		}
		if got := names(t, info.AudioTracks); !reflect.DeepEqual(got, []string{"English"}) {
			t.Errorf("%s: audio tracks %v", tc.name, got)
		}
		if string(raw["filename"]) != `"Trailer"` || string(raw["pictureArea"]) != letterboxInfo {
			t.Errorf("%s: filename %s, pictureArea %s, want \"Trailer\", %s", tc.name, raw["filename"], raw["pictureArea"], letterboxInfo)
		}
	}
	if w := get(h, extraURL(pkgLadder, extraTrailer, "info?caps=avc,aac")); w.Code != http.StatusNotFound {
		t.Errorf("under another title: %d %q, want 404", w.Code, w.Body)
	}

	// No area answered: none said.
	f.setExtra(catalog.ExtraPlayback{ExtraID: extraTrailer, ItemID: pkgStereoLadder, Dir: dir, Record: "manifest.json"})
	h = &HLSHandler{Packages: f.resolver()}
	for _, query := range []string{"?caps=avc,aac", "?caps=hvc,aac"} {
		if _, raw := extraInfo(t, h, pkgStereoLadder, extraTrailer, query); raw["pictureArea"] != nil {
			t.Errorf("%s without an area: pictureArea %s", query, raw["pictureArea"])
		}
	}

	// A record that cannot be read: the master is served as packaged, and
	// the extra described by it alone - its rungs, no frame to say an area
	// of.
	captureLog(t)
	f.setExtra(catalog.ExtraPlayback{ExtraID: extraTrailer, ItemID: pkgStereoLadder, Dir: dir, Record: "manifest.json", PictureArea: area})
	h = &HLSHandler{Packages: f.resolver()}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if info, raw := extraInfo(t, h, pkgStereoLadder, extraTrailer, "?caps=avc,aac"); info.Mode != "packaged" ||
		!reflect.DeepEqual(qualityNames(info.Qualities), ladder) || raw["pictureArea"] != nil {
		t.Errorf("an unreadable record: %+v, pictureArea %s", info, raw["pictureArea"])
	}

	// In the library: no title of its own on the storage, never its title's.
	l := stageLibrary(t)
	l.katalog.setExtra(catalog.ExtraPlayback{ExtraID: libExtra, ItemID: libItem, Dir: filepath.Join(l.item, "extras", libExtra),
		Record: "package.json", PictureArea: area})
	h = &HLSHandler{Packages: l.packages}
	for _, query := range []string{"?caps=avc,aac", "?caps=hvc,aac"} {
		if info, raw := extraInfo(t, h, libItem, libExtra, query); string(raw["filename"]) != `""` ||
			string(raw["pictureArea"]) != letterboxInfo || info.Width != 1280 {
			t.Errorf("a library extra%s: filename %s, pictureArea %s, %dx%d", query, raw["filename"], raw["pictureArea"], info.Width, info.Height)
		}
	}
}

// An extra is no item: its package is not among the packaged ids (the Zap
// pager's instant-start set) nor in the Zap pool, and the item routes of its
// id find no package of it — the master asks the catalog, which knows no
// such item.
func TestExtrasAreNoItems(t *testing.T) {
	packages := usePackages(t, filepath.Join("testdata", "packages"))
	packages.PackagedIDs()
	waitPackagedIDs(t, packages)
	want := []string{pkgLegacy, pkgLegacyHDR, pkgLegacyHDRNoRange, pkgLadder, pkgHEVCLadder, pkgUHD, pkgSingle, pkgStereoLadder}
	sort.Strings(want)
	if ids := packages.PackagedIDs(); !reflect.DeepEqual(ids, want) {
		t.Errorf("packaged ids %v, want the items' %v", ids, want)
	}
	if p, _, err := packages.itemPackage(context.Background(), extraTrailer, "", true); p != nil || !errors.Is(err, catalog.ErrNotFound) {
		t.Errorf("the extra's package is found as an item's: %+v %v", p, err)
	}
	if e := warmOneZapItem(&HLSHandler{Packages: packages}, extraTrailer); e != nil {
		t.Errorf("the extra is a Zap pool entry: %+v", e)
	}

	katalog := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(katalog.Close)
	h := &HLSHandler{Catalog: catalog.New(katalog.URL), Packages: packages}
	for _, route := range []string{"master.m3u8", "v0/playlist.m3u8", "v0/init.mp4", "v0/seg-00001.m4s"} {
		if w := get(h, "/api/play/"+extraTrailer+"/"+route); w.Code != http.StatusNotFound {
			t.Errorf("/api/play/%s/%s: %d %q, want 404", extraTrailer, route, w.Code, w.Body)
		}
	}
}
