package play

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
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
	"github.com/zaentrum/live-worker/api"

	"github.com/zaentrum/chino-stream/internal/catalog"
	rule "github.com/zaentrum/chino-stream/internal/names"
	"github.com/zaentrum/chino-stream/internal/storage"
)

// Files the catalog names by their names (named.go). The catalog of these tests
// writes "media:/…" where the other writes the library's folder, so what is
// served from a name is compared with what is served from the full path.

func tableOf(t *testing.T, places map[string]string) rule.Table {
	t.Helper()
	table, err := rule.NewTable(places)
	if err != nil {
		t.Fatal(err)
	}
	return table
}

// asNames is h answering names to a client that asks for them: every path of a
// file below root by its name on the volume media.
func asNames(root string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Zaentrum-File-Names") != "1" {
			h.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		maps.Copy(w.Header(), rec.Header())
		if rec.Code == http.StatusOK {
			w.Header().Set("Zaentrum-File-Names", "1")
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(bytes.ReplaceAll(rec.Body.Bytes(), []byte(`"`+root+`/`), []byte(`"media:/`)))
	})
}

// defaultMediaRoot is MEDIA_ROOT where it is not set.
const defaultMediaRoot = "/var/lib/katalog/media"

// Every title of TestFullPathsAreServedAsBefore is answered, logged and played
// by names as by full paths: from its package, its extra, from the original on
// the fly, with another audio track, with subtitles made from the file, and its
// subtitle and font files.
func TestNamedFilesAreServedAsFullPaths(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("testdata", "golden", "full-paths.txt"))
	if err != nil {
		t.Fatal(err)
	}
	// The live worker's lines, apart from the answers.
	split := func(text string) (answers, worker string) {
		var a, w strings.Builder
		for line := range strings.Lines(text) {
			if strings.HasPrefix(line, "== the live worker: ") {
				w.WriteString(line)
			} else {
				a.WriteString(line)
			}
		}
		return a.String(), w.String()
	}
	wantAnswers, fullSources := split(string(want))
	namedSources := strings.ReplaceAll(fullSources, `"{root}/`, `"media:/`)

	for _, tc := range []struct {
		name          string
		names         bool // the catalog answers names
		set           bool // MEDIA_ROOT is set, to the library's root
		reads, refuse bool // the worker says it reads names, and refuses them
		sources       string
	}{
		{name: "names, MEDIA_ROOT set, a worker from before names", names: true, set: true, sources: fullSources},
		{name: "names, MEDIA_ROOT set, a worker that reads names", names: true, set: true, reads: true, sources: namedSources},
		{name: "names, MEDIA_ROOT not set", names: true, reads: true, sources: namedSources},
		{name: "full paths, a worker that reads names", set: true, reads: true, sources: namedSources},
		{name: "names, a worker gone back to before names", names: true, set: true, reads: true, refuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var table rule.Table
			how := titles{
				roots: func(root string) string {
					mediaRoot, set := defaultMediaRoot, ""
					if tc.set {
						mediaRoot, set = root, root
					}
					table = tableOf(t, map[string]string{"media": root})
					NameRoots(mediaRoot)
					t.Cleanup(NameVolumes(table, set, mediaRoot))
					return mediaRoot
				},
				client: func(c *catalog.Client) { c.SetVolumes(table) },
				worker: func(root string, f *fakeWorker) {
					if !tc.reads {
						return
					}
					f.names = true
					if !tc.refuse {
						// The worker mounts the volume elsewhere.
						elsewhere := filepath.Join(t.TempDir(), "srv")
						if err := os.Symlink(root, elsewhere); err != nil {
							t.Fatal(err)
						}
						mount := tableOf(t, map[string]string{"media": elsewhere})
						f.mount = &mount
					}
				},
			}
			if tc.names {
				how.katalog = asNames
			}
			answers, sources := split(strings.ReplaceAll(playTitles(t, how), defaultMediaRoot, "{root}"))
			if answers != wantAnswers {
				t.Errorf("answered and logged otherwise than with full paths:\n%s", differing(wantAnswers, answers))
			}
			if tc.refuse {
				// Each job was asked by its name, or by its path at once
				// after one was refused; every one was answered.
				if !strings.Contains(sources, `"{root}/`) || !strings.Contains(sources, `"media:/`) {
					t.Errorf("sources sent:\n%s", sources)
				}
			} else if sources != tc.sources {
				t.Errorf("sources sent:\n%swant:\n%s", sources, tc.sources)
			}
		})
	}
}

// differing are the lines of got and want from the first that differs.
func differing(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	i := 0
	for i < len(w) && i < len(g) && w[i] == g[i] {
		i++
	}
	from := max(0, i-3)
	return "--- want\n" + strings.Join(w[from:min(len(w), i+5)], "\n") + "\n--- got\n" + strings.Join(g[from:min(len(g), i+5)], "\n")
}

// namedWorld is a server of files the catalog names: each entry of answers is
// what it answers for a path, with names.
type namedWorld struct {
	h      *HLSHandler
	routes http.Handler
	worker *fakeWorker
	log    *bytes.Buffer

	mu      sync.Mutex
	answers map[string]any
}

func (n *namedWorld) get(path string) *httptest.ResponseRecorder { return fetch(n.routes, path, nil) }

func (n *namedWorld) set(path string, answer any) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.answers[path] = answer
}

func (n *namedWorld) original(id, name string) {
	n.set("/api/v1/items/"+id+"/asset", map[string]any{"path": name, "isPrimary": true})
}

func (n *namedWorld) packaged(id, name string) {
	n.set("/api/v1/items/"+id+"/playback", catalog.Playback{ItemID: id,
		Package: &catalog.PackageRef{VersionID: libNew, Dir: name, Record: "package.json"}})
}

func (n *namedWorld) subtitle(id, item, name, format string) {
	n.set("/api/v1/subtitles/"+id+"/asset", map[string]any{"itemId": item, "path": name, "format": format})
}

// newNamedWorld serves with the table of places, nil: the default table; set is
// MEDIA_ROOT as set.
func newNamedWorld(t *testing.T, places map[string]string, set string) *namedWorld {
	t.Helper()
	n := &namedWorld{log: captureLog(t), answers: map[string]any{}, worker: newFakeWorker(t)}
	inPlaceWarms(t)
	usePackages(t, t.TempDir())
	table := rule.DefaultTable()
	if places != nil {
		table = tableOf(t, places)
	}
	n.worker.names, n.worker.mount = true, &table
	mediaRoot := set
	if set == "" {
		mediaRoot = defaultMediaRoot
	}
	NameRoots(mediaRoot)
	t.Cleanup(func() { storage.SetRoots(nil) })
	t.Cleanup(NameVolumes(table, set, mediaRoot))

	katalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		a, ok := n.answers[r.URL.Path]
		n.mu.Unlock()
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Zaentrum-File-Names", r.Header.Get("Zaentrum-File-Names"))
		_ = json.NewEncoder(w).Encode(a)
	}))
	t.Cleanup(katalog.Close)
	c := catalog.New(katalog.URL)
	c.SetVolumes(table)
	res := NewResolver(c)
	state := t.TempDir()
	n.h = ownHLS(t, &HLSHandler{Catalog: c, Packages: res, MediaRoot: mediaRoot, FFmpegBin: windowFFmpeg(t, state, 0, 10, ""),
		FFprobeBin: probeFFprobe(t, hevcFilm), TranscodePreset: "veryfast", Live: n.worker.live(LiveWorkerOn)})
	h := ownPlay(t, &Handler{Catalog: c, Packages: res, MediaRoot: mediaRoot, FFmpegBin: n.h.FFmpegBin,
		FFprobeBin: n.h.FFprobeBin, CacheDir: n.h.CacheDir, Live: n.h.Live, HLS: n.h})
	r := chi.NewRouter()
	r.Get("/api/play/{itemId}/info", h.Info)
	r.Get("/api/play/{itemId}/subtitles/{streamIndex}.vtt", h.EmbeddedSubtitle)
	r.Get("/api/play/subs/{subID}.vtt", h.SidecarSubtitle)
	r.Get("/api/play/subs/{subID}.ass", h.StyledSubtitle)
	r.Get("/api/play/subs/{subID}.sub", h.SidecarSubtitle)
	r.Get("/api/play/fonts/{fontID}.ttf", h.Font)
	r.Route("/api/play/{itemId}", func(r chi.Router) { n.h.Routes(r) })
	n.routes = r
	return n
}

// noFileNamed fails for an answer that names a volume, a path or a file.
func noFileNamed(t *testing.T, what, body string) {
	t.Helper()
	for _, word := range []string{"media:", "fast:", "archive", "/films", "/var/", ".mkv", ".vtt", ".ttf", ".ass"} {
		if strings.Contains(body, word) {
			t.Errorf("%s: the answer holds %q: %s", what, word, body)
		}
	}
}

const (
	named1 = "c0000000-0000-4000-8000-000000000001"
	named2 = "c0000000-0000-4000-8000-000000000002"
	named3 = "c0000000-0000-4000-8000-000000000003"
)

// A volume that is not in the table, and one whose folder is not there, are
// storage-away on every route, and the log names the volume; nothing is said
// of a file, and no other way to play is chosen.
func TestAVolumeThatIsNotHereIsStorageAway(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct{ volume, place, why string }{
		{volume: "archive", why: "not-mounted"},
		{volume: "fast", place: filepath.Join(t.TempDir(), "gone"), why: "storage-away"},
		{volume: "media", place: filepath.Join(t.TempDir(), "gone"), why: "storage-away"},
	} {
		t.Run(tc.volume+" "+tc.why, func(t *testing.T) {
			places := map[string]string{"media": root}
			if tc.place != "" {
				places[tc.volume] = tc.place
			}
			n := newNamedWorld(t, places, "")
			at := tc.volume + ":"
			n.original(named1, at+"/films/a.mkv")
			n.packaged(named2, at+"/films/b")
			n.subtitle("plain", named1, at+"/films/a.vtt", "webvtt")
			n.set("/api/v1/subtitles/styled/asset", map[string]any{"itemId": named1, "path": at + "/films/a.vtt",
				"format": "webvtt", "styledPath": at + "/films/a.ass", "styledFormat": "ass"})
			n.set("/api/v1/fonts/font/asset", map[string]any{"itemId": named1, "path": at + "/films/a.ttf", "format": "ttf"})
			n.set("/api/v1/extras/"+libExtra+"/playback",
				catalog.ExtraPlayback{ExtraID: libExtra, ItemID: named2, Dir: at + "/films/x", Record: "package.json"})
			for _, path := range []string{
				"/api/play/" + named1 + "/info",
				"/api/play/" + named1 + "/master.m3u8?caps=avc,aac",
				"/api/play/" + named1 + "/high/1.m4s?caps=avc,aac&lw=1",
				"/api/play/" + named1 + "/subtitles/0.vtt",
				"/api/play/" + named2 + "/info",
				"/api/play/" + named2 + "/master.m3u8?caps=avc,hvc,aac",
				"/api/play/" + named2 + "/v0/seg-00001.m4s",
				"/api/play/" + named2 + "/extras/" + libExtra + "/master.m3u8?caps=avc,hvc,aac",
				"/api/play/subs/plain.vtt",
				"/api/play/subs/styled.ass",
				"/api/play/fonts/font.ttf",
			} {
				n.log.Reset()
				w := n.get(path)
				if w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) != "storage-away" {
					t.Errorf("%s: %d %q, want 503 storage-away", path, w.Code, w.Body)
				}
				noFileNamed(t, path, w.Body.String())
				if want := "volume " + tc.volume + ": " + tc.why; !strings.Contains(n.log.String(), want) {
					t.Errorf("%s: the log says nothing of %q:\n%s", path, want, n.log)
				}
			}
			if calls := n.worker.got(""); len(calls) != 0 {
				t.Errorf("the live worker was asked %d times", len(calls))
			}
		})
	}
}

// A name that leads out of the roots is refused as a path outside them is, also
// with one media root, where a full path's links are not followed; a name that
// is none is refused likewise; a file that is not there is missing.
func TestWhatANameIsRefusedAs(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeFiles(t, map[string]string{filepath.Join(outside, "a.mkv"): "", filepath.Join(outside, "a.vtt"): "WEBVTT\n",
		filepath.Join(root, "films", "kept"): ""})
	for _, link := range []string{"a.mkv", "a.vtt"} {
		if err := os.Symlink(filepath.Join(outside, link), filepath.Join(root, "films", link)); err != nil {
			t.Fatal(err)
		}
	}
	n := newNamedWorld(t, map[string]string{"media": root}, root)
	n.original(named1, "media:/films/a.mkv")
	n.original(named2, "media:/films/../a.mkv")
	n.original(named3, "media:/films/gone.mkv")
	n.subtitle("out", named1, "media:/films/a.vtt", "webvtt")
	n.subtitle("bad", named1, "films/a.vtt", "webvtt")
	for path, want := range map[string]struct {
		status int
		body   string
	}{
		"/api/play/" + named1 + "/info":                         {500, outsideRootsAnswer},
		"/api/play/" + named1 + "/master.m3u8?caps=avc,aac":     {404, outsideRootsAnswer},
		"/api/play/" + named1 + "/high/1.m4s?caps=avc,aac&lw=1": {404, outsideRootsAnswer},
		"/api/play/" + named2 + "/info":                         {500, outsideRootsAnswer},
		"/api/play/" + named3 + "/info":                         {404, "file missing on filesystem"},
		"/api/play/subs/out.vtt":                                {403, "subtitle path outside allowed roots"},
		"/api/play/subs/bad.vtt":                                {403, "subtitle path outside allowed roots"},
	} {
		w := n.get(path)
		if w.Code != want.status || strings.TrimSpace(w.Body.String()) != want.body {
			t.Errorf("%s: %d %q, want %d %q", path, w.Code, w.Body, want.status, want.body)
		}
		noFileNamed(t, path, w.Body.String())
	}
}

// Two volumes hold the same path: each name is its own file, at the place of
// its volume, and the live worker is sent it with its volume. A volume whose
// storage hangs, or is not mounted, takes nothing from the other.
func TestTwoVolumesWithTheSamePath(t *testing.T) {
	media, fast := t.TempDir(), t.TempDir()
	cue := "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nOn "
	for place, volume := range map[string]string{media: "media", fast: "fast"} {
		writeFiles(t, map[string]string{filepath.Join(place, "films", "a.mkv"): "",
			filepath.Join(place, "films", "a.vtt"): cue + volume + ".\n", filepath.Join(place, storage.Mark): "{}"})
	}
	n := newNamedWorld(t, map[string]string{"media": media, "fast": fast}, "")
	n.original(named1, "media:/films/a.mkv")
	n.original(named2, "fast:/films/a.mkv")
	n.original(named3, "fast:/films/gone.mkv")
	n.subtitle("on-media", named1, "media:/films/a.vtt", "webvtt")
	n.subtitle("on-fast", named2, "fast:/films/a.vtt", "webvtt")
	if storage.Further() != 1 {
		t.Fatalf("%d further storages, want the volume fast", storage.Further())
	}
	for _, volume := range []string{"media", "fast"} {
		if w := n.get("/api/play/subs/on-" + volume + ".vtt"); w.Code != 200 || w.Body.String() != cue+volume+".\n" {
			t.Errorf("subtitles on %s: %d %q", volume, w.Code, w.Body)
		}
	}
	for _, id := range []string{named1, named2} {
		if w := n.get("/api/play/" + id + "/high/1.m4s?caps=avc,aac&lw=1"); w.Code != 200 {
			t.Fatalf("%s: segment %d %q", id, w.Code, w.Body)
		}
		settle(t, n.h.Live)
	}
	sent := map[string]bool{}
	for _, call := range n.worker.got("/v1/segment") {
		sent[call.req.Source.Path] = true
	}
	if len(sent) != 2 || !sent["media:/films/a.mkv"] || !sent["fast:/films/a.mkv"] {
		t.Errorf("the live worker was sent %v", sent)
	}
	if w := n.get("/api/play/" + named3 + "/info"); w.Code != 404 {
		t.Errorf("a file that is not there on a storage with its mark: %d %q", w.Code, w.Body)
	}

	// The storage hangs.
	held := make(chan struct{})
	t.Cleanup(storage.SetLimit(200 * time.Millisecond))
	t.Cleanup(storage.SetBefore(func(path string) {
		if strings.HasPrefix(path, fast) {
			<-held
		}
	}))
	defer close(held)
	for path, status := range map[string]int{
		"/api/play/" + named2 + "/info": 503, "/api/play/subs/on-fast.vtt": 503,
		"/api/play/" + named1 + "/info": 200, "/api/play/subs/on-media.vtt": 200,
	} {
		if w := n.get(path); w.Code != status {
			t.Errorf("%s with the storage hung: %d %q, want %d", path, w.Code, w.Body, status)
		}
	}
}

// A named original is looked at once: one more call of the storage than for its
// full path when it is opened, and none for a segment after that. Another file
// in its place is looked at again.
func TestANamedFileIsLookedAtOnce(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	film := filepath.Join(root, "films", "a.mkv")
	writeFiles(t, map[string]string{film: "", filepath.Join(outside, "a.mkv"): "another"})
	var mu sync.Mutex
	calls := 0
	resolve := func(t *testing.T, name string) (first, later int, n *namedWorld) {
		n = newNamedWorld(t, map[string]string{"media": root}, root)
		n.original(named1, name)
		t.Cleanup(storage.SetBefore(func(string) {
			mu.Lock()
			calls++
			mu.Unlock()
		}))
		count := func() int {
			mu.Lock()
			calls = 0
			mu.Unlock()
			start := time.Now()
			if _, err := n.h.resolveSource(context.Background(), named1, "", ""); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s resolved in %v", name, time.Since(start))
			mu.Lock()
			defer mu.Unlock()
			return calls
		}
		first = count()
		count() // the probe is kept from here on
		return first, count(), n
	}
	var fullFirst, fullLater int
	t.Run("full path", func(t *testing.T) { fullFirst, fullLater, _ = resolve(t, film) })
	t.Run("name", func(t *testing.T) {
		first, later, n := resolve(t, "media:/films/a.mkv")
		if first != fullFirst+1 || later != fullLater {
			t.Errorf("calls of the storage: first %d, later %d; with the full path %d and %d", first, later, fullFirst, fullLater)
		}
		// A link that leads out takes the file's place.
		if err := os.Remove(film); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "a.mkv"), film); err != nil {
			t.Fatal(err)
		}
		if _, err := n.h.resolveSource(context.Background(), named1, "", ""); err == nil ||
			!strings.Contains(err.Error(), "outside the configured media root") {
			t.Errorf("after a link took its place: %v", err)
		}
	})
}

// A package folder from before the library is served without a look at its
// .complete, a library version by its .complete alone: named, both are looked
// at all the same, and one that leads out of the roots is not served.
func TestANamedPackageFolderThatLeadsOut(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	for _, dir := range []string{filepath.Join(root, "in"), filepath.Join(outside, "pkg")} {
		writeFiles(t, map[string]string{filepath.Join(dir, "hls", "v0", "seg-00001.m4s"): "a segment",
			filepath.Join(dir, ".complete"): ""})
	}
	if err := os.Symlink(filepath.Join(outside, "pkg"), filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	for _, record := range []string{"manifest.json", "package.json"} {
		t.Run(record, func(t *testing.T) {
			n := newNamedWorld(t, map[string]string{"media": root}, "")
			for id, dir := range map[string]string{named1: "media:/in", named2: "media:/out", named3: "archive:/in"} {
				n.set("/api/v1/items/"+id+"/playback",
					catalog.Playback{ItemID: id, Package: &catalog.PackageRef{Dir: dir, Record: record}})
			}
			for id, status := range map[string]int{named1: 200, named2: 404, named3: 503} {
				if w := n.get("/api/play/" + id + "/v0/seg-00001.m4s"); w.Code != status {
					t.Errorf("%s: %d %q, want %d", id, w.Code, w.Body, status)
				}
			}
		})
	}
}

// With MEDIA_ROOT set, a named file is held to it, not to its volume's place.
func TestANamedFileIsHeldToMediaRoot(t *testing.T) {
	top := t.TempDir()
	writeFiles(t, map[string]string{filepath.Join(top, "in", "a.mkv"): "", filepath.Join(top, "out", "a.mkv"): "",
		filepath.Join(top, "out", "a.vtt"): "WEBVTT\n"})
	n := newNamedWorld(t, map[string]string{"media": top}, filepath.Join(top, "in"))
	n.original(named1, "media:/in/a.mkv")
	n.original(named2, "media:/out/a.mkv")
	n.subtitle("out", named1, "media:/out/a.vtt", "webvtt")
	for path, want := range map[string]struct {
		status int
		body   string
	}{
		"/api/play/" + named1 + "/info": {200, ""},
		"/api/play/" + named2 + "/info": {500, outsideRootsAnswer},
		"/api/play/subs/out.vtt":        {403, "subtitle path outside allowed roots"},
	} {
		if w := n.get(path); w.Code != want.status || want.body != "" && strings.TrimSpace(w.Body.String()) != want.body {
			t.Errorf("%s: %d %q, want %d %q", path, w.Code, w.Body, want.status, want.body)
		}
	}
}

// The package store is a root of every named package folder, as it is of a full
// path's.
func TestANamedPackageFolderMayLeadIntoThePackageStore(t *testing.T) {
	root, store := t.TempDir(), t.TempDir()
	old := legacyPackageStore
	legacyPackageStore = store
	t.Cleanup(func() { legacyPackageStore = old })
	writeFiles(t, map[string]string{filepath.Join(store, "pkg", "hls", "v0", "seg-00001.m4s"): "a segment",
		filepath.Join(root, "films", "kept"): ""})
	if err := os.Symlink(filepath.Join(store, "pkg"), filepath.Join(root, "films", "pkg")); err != nil {
		t.Fatal(err)
	}
	n := newNamedWorld(t, map[string]string{"media": root}, "")
	n.set("/api/v1/items/"+named1+"/playback",
		catalog.Playback{ItemID: named1, Package: &catalog.PackageRef{Dir: "media:/films/pkg", Record: "manifest.json"}})
	if w := n.get("/api/play/" + named1 + "/v0/seg-00001.m4s"); w.Code != 200 || w.Body.String() != "a segment" {
		t.Errorf("%d %q", w.Code, w.Body)
	}
}

// A version the catalog still lists on a volume that is not mounted: whether a
// file is that title's, nothing can tell.
func TestAnOlderVersionOnAVolumeThatIsNotMounted(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, map[string]string{filepath.Join(root, "films", "a.ttf"): "a font",
		filepath.Join(root, "films", "b", ".complete"): ""})
	n := newNamedWorld(t, map[string]string{"media": root}, "")
	n.set("/api/v1/items/"+named1+"/playback", catalog.Playback{ItemID: named1,
		Package:  &catalog.PackageRef{VersionID: libNew, Dir: "media:/films/b", Record: "package.json"},
		Previous: []catalog.PackageRef{{VersionID: libOld, Dir: "archive:/films/b", Record: "package.json"}}})
	n.set("/api/v1/fonts/font/asset", map[string]any{"itemId": named1, "path": "media:/films/a.ttf", "format": "ttf"})
	w := n.get("/api/play/fonts/font.ttf")
	if w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) != "storage-away" {
		t.Errorf("%d %q, want 503 storage-away", w.Code, w.Body)
	}
}

// A VobSub's .sub is looked at by its own name: one that leads out of the roots
// is not served beside an .idx that lies within them.
func TestTheSubOfANamedVobSubIsLookedAt(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeFiles(t, map[string]string{filepath.Join(root, "films", "a.idx"): "an index",
		filepath.Join(outside, "a.sub"): "pictures"})
	if err := os.Symlink(filepath.Join(outside, "a.sub"), filepath.Join(root, "films", "a.sub")); err != nil {
		t.Fatal(err)
	}
	n := newNamedWorld(t, map[string]string{"media": root}, "")
	n.subtitle("x", named1, "media:/films/a.idx", "vobsub")
	if w := n.get("/api/play/subs/x.sub"); w.Code != http.StatusForbidden {
		t.Errorf("%d %q, want 403", w.Code, w.Body)
	}
}

// A further volume of the default table, which no start could know of, has its
// own limit: a storage that does not answer is storage-away.
func TestAFurtherVolumeOfTheDefaultTableHasItsOwnLimit(t *testing.T) {
	n := newNamedWorld(t, nil, "")
	n.original(named1, "fast:/a.mkv")
	held := make(chan struct{})
	t.Cleanup(storage.SetLimit(200 * time.Millisecond))
	t.Cleanup(storage.SetBefore(func(path string) {
		if strings.HasPrefix(path, "/var/lib/katalog-volumes/fast/") {
			<-held
		}
	}))
	defer close(held)
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() { answered <- n.get("/api/play/" + named1 + "/info") }()
	select {
	case w := <-answered:
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%d %q, want 503", w.Code, w.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer while the storage hangs")
	}
}

// A package's rendition is sent to the live worker by its name, as an original
// is.
func TestANamedPackagesRenditionIsSentByItsName(t *testing.T) {
	media, err := filepath.Abs(filepath.Join("testdata", "media"))
	if err != nil {
		t.Fatal(err)
	}
	n := newNamedWorld(t, map[string]string{"media": media}, "")
	dir := "media:/movies/" + mediaItem[:2] + "/" + mediaItem + "/versions/" + mediaVersion
	n.set("/api/v1/items/"+mediaItem+"/playback", catalog.Playback{ItemID: mediaItem,
		Package: &catalog.PackageRef{VersionID: mediaVersion, Dir: dir, Record: "package.json"}})
	if w := n.get("/api/play/" + mediaItem + "/high/0.m4s?caps=avc,aac&lw=1&v=" + mediaVersion); w.Code != 200 {
		t.Fatalf("segment: %d %q", w.Code, w.Body)
	}
	settle(t, n.h.Live)
	calls := n.worker.got("/v1/segment")
	if len(calls) == 0 || calls[0].req.Source.Rendition != dir+"/hls/v0/playlist.m3u8" {
		t.Errorf("the live worker was sent %+v", calls)
	}
}

// A file on one volume is looked at against the roots it lies in: another
// volume's place, whose storage may hang, is not asked.
func TestAnotherVolumesPlaceIsNotAsked(t *testing.T) {
	media, fast := t.TempDir(), t.TempDir()
	writeFiles(t, map[string]string{filepath.Join(media, "a.vtt"): "WEBVTT\n",
		filepath.Join(fast, storage.Mark): "{}"})
	n := newNamedWorld(t, map[string]string{"media": media, "fast": fast}, "")
	n.subtitle("a", named1, "media:/a.vtt", "webvtt")
	var mu sync.Mutex
	var asked []string
	old := ruleCheck
	ruleCheck = func(table rule.Table, name string, roots []string, mark rule.Mark) (string, error) {
		mu.Lock()
		asked = append(asked, roots...)
		mu.Unlock()
		return old(table, name, roots, mark)
	}
	t.Cleanup(func() { ruleCheck = old })
	if w := n.get("/api/play/subs/a.vtt"); w.Code != 200 {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) == 0 || slices.Contains(asked, fast) {
		t.Errorf("the roots asked: %q", asked)
	}
}

// lockedFolder is a folder under root whose package folders lib, old and extra
// cannot be looked at: an error of the system, neither there nor not there.
func lockedFolder(t *testing.T, root string) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("root reads a folder whatever its rights")
	}
	locked := filepath.Join(root, "locked")
	for _, dir := range []string{"lib", "old", "extra"} {
		writeFiles(t, map[string]string{filepath.Join(locked, dir, ".complete"): "",
			filepath.Join(locked, dir, "hls", "v0", "seg-00001.m4s"): "a segment"})
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
}

// A named package folder whose look ends in an error of the system is neither
// served nor missing: a title with an original plays that, one without is
// answered 500, and the log names the title and the volume, no path.
func TestAPackageFolderThatCannotBeReadIsNotMissing(t *testing.T) {
	root := t.TempDir()
	lockedFolder(t, root)
	writeFiles(t, map[string]string{filepath.Join(root, "films", "a.mkv"): ""})
	n := newNamedWorld(t, map[string]string{"media": root}, "")
	for id, ref := range map[string]catalog.PackageRef{
		named1: {VersionID: libNew, Dir: "media:/locked/lib", Record: "package.json"},
		named2: {Dir: "media:/locked/old", Record: "manifest.json"},
		named3: {VersionID: libNew, Dir: "media:/locked/lib", Record: "package.json"},
	} {
		n.set("/api/v1/items/"+id+"/playback", catalog.Playback{ItemID: id, Package: &ref})
	}
	n.original(named3, "media:/films/a.mkv")
	n.set("/api/v1/extras/"+libExtra+"/playback",
		catalog.ExtraPlayback{ExtraID: libExtra, ItemID: named2, Dir: "media:/locked/extra", Record: "package.json"})

	routes := []string{"/info", "/master.m3u8?caps=avc,aac", "/high/1.m4s?caps=avc,aac&lw=1"}
	type asked struct{ path, title string }
	var cases []asked
	for _, id := range []string{named1, named2} {
		for _, route := range append([]string{"/v0/seg-00001.m4s", "/subtitles/0.vtt"}, routes...) {
			cases = append(cases, asked{"/api/play/" + id + route, id})
		}
	}
	cases = append(cases, asked{"/api/play/" + named2 + "/extras/" + libExtra + "/master.m3u8?caps=avc,hvc,aac",
		named2 + " extra " + libExtra})
	for _, tc := range cases {
		n.log.Reset()
		w := n.get(tc.path)
		if w.Code != http.StatusInternalServerError || strings.TrimSpace(w.Body.String()) != "read failed" {
			t.Errorf("%s: %d %q, want 500 read failed", tc.path, w.Code, w.Body)
		}
		if want := "item " + tc.title + ": volume media: the package folder: permission denied"; !strings.Contains(n.log.String(), want) {
			t.Errorf("%s: the log says nothing of %q:\n%s", tc.path, want, n.log)
		}
		if strings.Contains(n.log.String(), root) || strings.Contains(n.log.String(), "locked") {
			t.Errorf("%s: the log names a path:\n%s", tc.path, n.log)
		}
	}
	for _, route := range routes {
		if w := n.get("/api/play/" + named3 + route); w.Code != 200 {
			t.Errorf("with an original, %s: %d %q", route, w.Code, w.Body)
		}
		settle(t, n.h.Live)
	}
}

// A file missing from a folder asks for the title again: a folder answered then
// that cannot be read is not a missing file.
func TestAPackageFolderThatCannotBeReadIsNotAMissingFile(t *testing.T) {
	root := t.TempDir()
	lockedFolder(t, root)
	writeFiles(t, map[string]string{filepath.Join(root, "ok", ".complete"): "",
		filepath.Join(root, "ok", "hls", "v0", "seg-00001.m4s"): "a segment"})
	n := newNamedWorld(t, map[string]string{"media": root}, "")
	var later atomic.Int64
	n.h.Packages.now = func() time.Time { return time.Now().Add(time.Duration(later.Load())) }
	item := func(dir string) {
		n.set("/api/v1/items/"+named1+"/playback", catalog.Playback{ItemID: named1,
			Package: &catalog.PackageRef{VersionID: libNew, Dir: dir, Record: "package.json"}})
	}
	extra := func(dir string) {
		n.set("/api/v1/extras/"+libExtra+"/playback",
			catalog.ExtraPlayback{ExtraID: libExtra, ItemID: named1, Dir: dir, Record: "package.json"})
	}
	item("media:/ok")
	extra("media:/ok")
	paths := []string{"/api/play/" + named1, "/api/play/" + named1 + "/extras/" + libExtra}
	for _, path := range paths {
		if w := n.get(path + "/v0/seg-00001.m4s"); w.Code != 200 {
			t.Fatalf("%s: %d %q", path, w.Code, w.Body)
		}
	}
	item("media:/locked/lib")
	extra("media:/locked/extra")
	later.Store(int64(2 * time.Second))
	for _, path := range paths {
		if w := n.get(path + "/v0/seg-00002.m4s"); w.Code != http.StatusInternalServerError {
			t.Errorf("%s: %d %q, want 500", path, w.Code, w.Body)
		}
	}
}

// A request a worker refuses by its name and by its full path alike was not
// refused for the name: names are still sent.
func TestARequestBadByNameAndByPathKeepsNamesOn(t *testing.T) {
	root := t.TempDir()
	film := filepath.Join(root, "films", "a.mkv")
	writeFiles(t, map[string]string{film: ""})
	n := newNamedWorld(t, map[string]string{"media": root}, "")
	n.original(named1, "media:/films/a.mkv")
	n.worker.set(func(f *fakeWorker) {
		f.answer = func(workerCall) (int, api.ErrorBody) {
			return http.StatusBadRequest, api.ErrorBody{Error: "no such stream", Class: api.ClassBad}
		}
	})
	n.get("/api/play/" + named1 + "/subtitles/0.vtt")
	n.worker.set(func(f *fakeWorker) { f.answer = nil })
	if w := n.get("/api/play/" + named1 + "/subtitles/0.vtt?t=6"); w.Code != 200 {
		t.Fatalf("subtitles: %d %q", w.Code, w.Body)
	}
	var sent []string
	for _, call := range n.worker.got("/v1/subtitle") {
		sent = append(sent, call.sub.Source.Path)
	}
	if want := []string{"media:/films/a.mkv", film, "media:/films/a.mkv"}; !slices.Equal(sent, want) {
		t.Errorf("sent %q, want %q", sent, want)
	}
}

// The worker's status is asked by one caller at a time: only while it has not
// been answered yet do the others wait, after that they go by the last answer.
// A status that cannot be read leaves what was said of names.
func TestTheWorkersStatusIsAskedByOneAtATime(t *testing.T) {
	captureLog(t)
	f := newFakeWorker(t)
	f.names = true
	lw := f.live(LiveWorkerOn)
	lw.laneTTL = time.Nanosecond // every caller asks anew
	ctx := context.Background()
	var mu sync.Mutex
	held, code := make(chan struct{}), 0
	arrived := make(chan struct{}, 8)
	f.set(func(f *fakeWorker) {
		f.onStatus = func() int {
			mu.Lock()
			wait, answer := held, code
			mu.Unlock()
			arrived <- struct{}{}
			<-wait
			return answer
		}
	})
	release := sync.OnceFunc(func() { close(held) })
	t.Cleanup(release)
	ask := func() chan bool {
		said := make(chan bool, 1)
		go func() { said <- lw.readsNames(ctx) }()
		return said
	}

	first := ask()
	<-arrived
	second := ask()
	select {
	case names := <-second:
		t.Fatalf("answered %v before the status was ever read", names)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if !<-first || !<-second {
		t.Fatal("the names it says it reads are not read")
	}

	// The next question hangs: the others do not wait for it.
	again := make(chan struct{})
	mu.Lock()
	held, code = again, http.StatusBadGateway
	mu.Unlock()
	asking := ask()
	<-arrived
	select {
	case names := <-ask():
		if !names {
			t.Error("the last answer is not gone by")
		}
	case <-time.After(liveGrace / 2):
		t.Error("waited behind another's question")
	}
	close(again)
	if !<-asking {
		t.Error("a status that cannot be read turned names off")
	}

	// None read yet, and none to be read: full paths.
	mu.Lock()
	held = make(chan struct{})
	close(held)
	mu.Unlock()
	other := f.live(LiveWorkerOn)
	if other.readsNames(ctx) {
		t.Error("names before any status")
	}
}

// A worker that says it reads names and refuses one - an older release behind
// the same address - is asked again with the full path at once, and sent no
// more names until its status is asked again.
func TestAWorkerThatRefusesANameIsSentThePath(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, map[string]string{filepath.Join(root, "films", "a.mkv"): ""})
	n := newNamedWorld(t, map[string]string{"media": root}, "")
	n.worker.set(func(f *fakeWorker) { f.mount = nil })
	n.original(named1, "media:/films/a.mkv")
	if w := n.get("/api/play/" + named1 + "/subtitles/0.vtt"); w.Code != 200 {
		t.Fatalf("subtitles: %d %q", w.Code, w.Body)
	}
	var sent []string
	for _, call := range n.worker.got("/v1/subtitle") {
		sent = append(sent, call.sub.Source.Path)
	}
	if want := []string{"media:/films/a.mkv", filepath.Join(root, "films", "a.mkv")}; strings.Join(sent, " ") != strings.Join(want, " ") {
		t.Errorf("sent %q, want %q", sent, want)
	}
	if w := n.get("/api/play/" + named1 + "/subtitles/0.vtt?t=6"); w.Code != 200 {
		t.Fatalf("subtitles again: %d %q", w.Code, w.Body)
	}
	if calls := n.worker.got("/v1/subtitle"); len(calls) != 3 {
		t.Errorf("%d calls, want no name tried again", len(calls))
	}
}
