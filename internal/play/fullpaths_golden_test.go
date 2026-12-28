package play

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/catalog"
	"github.com/zaentrum/chino-stream/internal/storage"
)

// What a viewer is answered, what the log says and what the live worker is
// sent where the catalog answers full paths and there is one media root, byte
// for byte: testdata/golden/full-paths.txt was written by this test run
// against the code from before files were also taken by their names.
func TestFullPathsAreServedAsBefore(t *testing.T) {
	golden(t, "full-paths.txt", playTitles(t, titles{}))
}

// titles changes how playTitles sets up its titles; the zero value is the
// catalog of full paths, one media root and a live worker from before names.
type titles struct {
	// roots sets the roots up for the library's root, and answers the
	// handlers' MediaRoot.
	roots func(root string) string
	// katalog is put before the catalog, and client changes its client.
	katalog func(root string, h http.Handler) http.Handler
	client  func(c *catalog.Client)
	// worker changes the fake live worker.
	worker func(root string, f *fakeWorker)
}

// playTitles plays a library in every way and answers what was answered, logged
// and sent to the live worker, with the places of this run written as words.
func playTitles(t *testing.T, how titles) string {
	t.Helper()
	logged := captureLog(t)
	flags := log.Flags()
	log.SetFlags(0)
	t.Cleanup(func() { log.SetFlags(flags) })
	inPlaceWarms(t)

	l := stageLibrary(t)
	outside := t.TempDir()
	mediaRoot := l.root
	t.Cleanup(func() { storage.SetRoots(nil) })
	if how.roots != nil {
		mediaRoot = how.roots(l.root)
	} else {
		NameRoots(l.root)
	}

	film := filepath.Join(l.root, "films", "film.mkv")
	side := filepath.Join(l.root, "films", "film.en.vtt")
	index := filepath.Join(l.root, "films", "film.idx")
	away := filepath.Join(outside, "away.mkv")
	awaySub := filepath.Join(outside, "away.vtt")
	vtt := "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nA line.\n"
	subs := filepath.Join(l.version(libNew), "subs")
	writeFiles(t, map[string]string{film: "", side: vtt, away: "", awaySub: vtt,
		index: "an index", filepath.Join(l.root, "films", "film.sub"): "pictures",
		filepath.Join(subs, "0.vtt"): vtt, filepath.Join(subs, "0.ass"): assSample,
		filepath.Join(subs, "fonts", "a.ttf"): "a font"})

	const (
		fly     = "f0000000-0000-4000-8000-000000000001"
		out     = "f0000000-0000-4000-8000-000000000002"
		gone    = "f0000000-0000-4000-8000-000000000003"
		broken  = "f0000000-0000-4000-8000-000000000004"
		badPkg  = "f0000000-0000-4000-8000-000000000005"
		nothing = "f0000000-0000-4000-8000-000000000006"
	)
	sub := func(path, styled string) map[string]any {
		m := map[string]any{"itemId": libItem, "path": path, "format": "webvtt"}
		if styled != "" {
			m["styledPath"], m["styledFormat"] = styled, "ass"
		}
		return m
	}
	assets := map[string]any{
		"/api/v1/items/" + fly + "/asset":  map[string]any{"path": film, "isPrimary": true},
		"/api/v1/items/" + out + "/asset":  map[string]any{"path": away, "isPrimary": true},
		"/api/v1/items/" + gone + "/asset": map[string]any{"path": filepath.Join(l.root, "films", "gone.mkv"), "isPrimary": true},
		"/api/v1/subtitles/side/asset":     sub(side, ""),
		"/api/v1/subtitles/vob/asset":      map[string]any{"itemId": libItem, "path": index, "format": "vobsub"},
		"/api/v1/subtitles/out/asset":      sub(awaySub, ""),
		"/api/v1/subtitles/gone/asset":     sub(filepath.Join(l.root, "films", "gone.vtt"), ""),
		"/api/v1/subtitles/styled/asset":   sub(filepath.Join(subs, "0.vtt"), filepath.Join(subs, "0.ass")),
		"/api/v1/subtitles/beside/asset":   sub(filepath.Join(subs, "0.vtt"), awaySub),
		"/api/v1/fonts/font/asset":         map[string]any{"itemId": libItem, "path": filepath.Join(subs, "fonts", "a.ttf"), "format": "ttf"},
		"/api/v1/fonts/outfont/asset":      map[string]any{"itemId": libItem, "path": awaySub, "format": "ttf"},
	}
	l.katalog.setItem(catalog.Playback{ItemID: badPkg, Package: &catalog.PackageRef{VersionID: libNew, Dir: filepath.Join(outside, "pkg"), Record: "package.json"}})
	l.katalog.setExtra(catalog.ExtraPlayback{ExtraID: libExtra, ItemID: libItem, Dir: l.version(libOld), Record: "package.json"})
	var serve http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, broken) {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		if a, ok := assets[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(a)
			return
		}
		l.katalog.ServeHTTP(w, r)
	})
	if how.katalog != nil {
		serve = how.katalog(l.root, serve)
	}
	katalog := httptest.NewServer(serve)
	t.Cleanup(katalog.Close)
	c := catalog.New(katalog.URL)
	if how.client != nil {
		how.client(c)
	}
	res := NewResolver(c)

	state := t.TempDir()
	fw := newFakeWorker(t)
	if how.worker != nil {
		how.worker(l.root, fw)
	}
	hls := ownHLS(t, &HLSHandler{Catalog: c, Packages: res, MediaRoot: mediaRoot, FFmpegBin: windowFFmpeg(t, state, 0, 10, ""),
		FFprobeBin: probeFFprobe(t, hevcFilm), TranscodePreset: "veryfast", Live: fw.live(LiveWorkerOn)})
	h := ownPlay(t, &Handler{Catalog: c, Packages: res, MediaRoot: mediaRoot, FFmpegBin: hls.FFmpegBin,
		FFprobeBin: hls.FFprobeBin, CacheDir: hls.CacheDir, Live: hls.Live, HLS: hls})
	r := chi.NewRouter()
	r.Get("/api/play/packaged-ids", hls.PackagedIDs)
	r.Get("/api/play/{itemId}/info", h.Info)
	r.Get("/api/play/{itemId}/subtitles/{streamIndex}.vtt", h.EmbeddedSubtitle)
	r.Get("/api/play/subs/{subID}.vtt", h.SidecarSubtitle)
	r.Get("/api/play/subs/{subID}.sub", h.SidecarSubtitle)
	r.Get("/api/play/subs/{subID}.ass", h.StyledSubtitle)
	r.Get("/api/play/fonts/{fontID}.ttf", h.Font)
	r.Route("/api/play/{itemId}", func(r chi.Router) { hls.Routes(r) })

	var got strings.Builder
	record := func(path string) {
		t.Helper()
		logged.Reset()
		w := fetch(r, path, nil)
		fmt.Fprintf(&got, "== %s\n%d\n", path, w.Code)
		for _, k := range []string{"Content-Type", "Cache-Control", "Retry-After"} {
			if v := w.Header().Get(k); v != "" {
				fmt.Fprintf(&got, "%s: %s\n", k, v)
			}
		}
		if body := w.Body.Bytes(); utf8.Valid(body) && !strings.ContainsRune(string(body), 0) {
			fmt.Fprintf(&got, "%s\n", strings.TrimRight(string(body), "\n"))
		} else {
			fmt.Fprintf(&got, "%d bytes %x\n", len(body), sha256.Sum256(body))
		}
		waitProductions(t, hls)
		settle(t, hls.Live)
		hls.copyWork.Wait()
		hls.streamIndexes.jobs.Wait()
		// What runs beside a request logs in no fixed order.
		lines := strings.Split(strings.TrimRight(logged.String(), "\n"), "\n")
		sort.Strings(lines)
		for _, line := range lines {
			if line != "" {
				fmt.Fprintf(&got, "log: %s\n", line)
			}
		}
	}
	extra := "/api/play/" + libItem + "/extras/" + libExtra
	for _, path := range []string{
		"/api/play/packaged-ids",
		// From the package.
		"/api/play/" + libItem + "/master.m3u8?caps=avc,hvc,aac",
		"/api/play/" + libItem + "/v0/playlist.m3u8",
		"/api/play/" + libItem + "/v0/init.mp4",
		"/api/play/" + libItem + "/v0/seg-00002.m4s",
		"/api/play/" + libItem + "/a1/seg-00001.m4s",
		"/api/play/" + libItem + "/s2/seg-00001.vtt",
		"/api/play/" + libItem + "/info",
		// An extra, its trailer.
		extra + "/master.m3u8?caps=avc,hvc,aac",
		extra + "/v0/seg-00001.m4s",
		extra + "/info",
		// From the original, on the fly, by the live worker.
		"/api/play/" + fly + "/info",
		"/api/play/" + fly + "/master.m3u8?caps=avc,aac",
		"/api/play/" + fly + "/high/index.m3u8?caps=avc,aac&lw=1",
		"/api/play/" + fly + "/high/init.mp4?caps=avc,aac&lw=1",
		"/api/play/" + fly + "/high/1.m4s?caps=avc,aac&lw=1",
		"/api/play/" + fly + "/audio/1/1.m4s?caps=avc,aac&lw=1",
		"/api/play/" + fly + "/subtitles/0.vtt",
		// Subtitles and fonts by their ids.
		"/api/play/subs/side.vtt",
		"/api/play/subs/vob.sub",
		"/api/play/subs/out.vtt",
		"/api/play/subs/gone.vtt",
		"/api/play/subs/styled.ass",
		"/api/play/subs/beside.ass",
		"/api/play/fonts/font.ttf",
		"/api/play/fonts/outfont.ttf",
		// What cannot be played.
		"/api/play/" + out + "/info",
		"/api/play/" + out + "/master.m3u8?caps=avc,aac",
		"/api/play/" + out + "/high/1.m4s?caps=avc,aac",
		"/api/play/" + gone + "/info",
		"/api/play/" + gone + "/master.m3u8?caps=avc,aac",
		"/api/play/" + broken + "/info",
		"/api/play/" + broken + "/master.m3u8?caps=avc,aac",
		"/api/play/" + badPkg + "/info",
		"/api/play/" + badPkg + "/master.m3u8?caps=avc,aac",
		"/api/play/" + badPkg + "/v0/seg-00001.m4s",
		"/api/play/" + nothing + "/info",
		"/api/play/" + nothing + "/master.m3u8?caps=avc,aac",
	} {
		record(path)
	}
	// Each source a call of the live worker named, once: how many segments are
	// asked for ahead depends on timing.
	sent := map[string]bool{}
	for _, call := range fw.got("") {
		source := call.req.Source
		if call.path == "/v1/subtitle" {
			source = call.sub.Source
		}
		b, err := json.Marshal(source)
		if err != nil {
			t.Fatal(err)
		}
		sent[fmt.Sprintf("== the live worker: %s %s\n", call.path, b)] = true
	}
	for _, line := range slices.Sorted(maps.Keys(sent)) {
		got.WriteString(line)
	}

	text := got.String()
	resolved := func(p string) string {
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, p := range []struct{ path, as string }{
		{resolved(l.root), "{root}"}, {resolved(outside), "{outside}"}, {l.root, "{root}"}, {outside, "{outside}"},
		{katalog.URL, "{katalog}"}, {fw.srv.URL, "{worker}"}, {resolved(hls.CacheDir), "{cache}"}, {hls.CacheDir, "{cache}"},
	} {
		text = strings.ReplaceAll(text, p.path, p.as)
	}
	// What is measured differs from run to run.
	text = regexp.MustCompile(`\b[0-9]+(\.[0-9]+)?(µs|ms|s)\b`).ReplaceAllString(text, "{time}")
	if _, err := os.Stat(film); err != nil {
		t.Fatal(err)
	}
	return text
}
