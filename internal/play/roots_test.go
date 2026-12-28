package play

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/catalog"
)

// Change L.C4 of the specification: MEDIA_ROOT takes several roots.

func TestLC4MediaRootsAreSeparatedAsTheLiveWorkersAre(t *testing.T) {
	for value, want := range map[string][]string{
		"":                 nil,
		"/var/lib/katalog": {"/var/lib/katalog"},
		"/var/lib/katalog:/var/lib/katalog-volumes/archive": {"/var/lib/katalog", "/var/lib/katalog-volumes/archive"},
		" /a : :/b:": {"/a", "/b"},
		":":          nil,
	} {
		if got := mediaRoots(value); !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", value, got, want)
		}
	}
}

// volumes are a library's share and further volumes beside it, one's name the
// start of another's, one inside another, and a folder that is no root; each
// holds film.mkv.
func volumes(t *testing.T) (at func(path string) string, link func(from, to string)) {
	t.Helper()
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at = func(path string) string { return filepath.Join(top, path) }
	for _, dir := range []string{"katalog/media", "vol/arch", "vol/archive/inner", "outside"} {
		if err := os.MkdirAll(at(dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at(dir+"/film.mkv"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link = func(from, to string) {
		t.Helper()
		if err := os.Symlink(to, at(from)); err != nil {
			t.Fatal(err)
		}
	}
	return at, link
}

func TestLC4APathLiesInOneOfTheRootsOnceItsLinksAreFollowed(t *testing.T) {
	at, link := volumes(t)
	link("vol/arch/out.mkv", at("outside/film.mkv"))
	link("vol/arch/out", at("outside"))
	link("vol/arch/up", "../archive")
	link("vol/arch/across.mkv", at("katalog/media/film.mkv"))
	link("vol/arch/gone.mkv", at("vol/arch/nothing.mkv"))
	link("linked", at("vol/arch"))

	list := func(roots ...string) string {
		for i := range roots {
			roots[i] = at(roots[i])
		}
		return strings.Join(roots, ":")
	}
	two := list("katalog", "vol/arch")
	for _, tc := range []struct {
		name, roots, path string
		file              string // the file to open; "" where the path is refused
	}{
		{"in the first root", two, at("katalog/media/film.mkv"), at("katalog/media/film.mkv")},
		{"in the second", two, at("vol/arch/film.mkv"), at("vol/arch/film.mkv")},
		{"outside both", two, at("outside/film.mkv"), ""},
		{"a root whose name another folder's starts with", two, at("vol/archive/inner/film.mkv"), ""},
		{"roots one the start of the other", list("vol/arch", "vol/archive"), at("vol/archive/inner/film.mkv"), at("vol/archive/inner/film.mkv")},
		{"a root inside another", list("vol/archive", "vol/archive/inner"), at("vol/archive/inner/film.mkv"), at("vol/archive/inner/film.mkv")},
		{"beside the inner root", list("vol/archive/inner", "katalog"), at("vol/archive/film.mkv"), ""},
		{"a root itself", two, at("vol/arch"), ""},
		{"dots that leave a root", two, at("vol/arch") + "/../../outside/film.mkv", ""},
		{"dots that stay", two, at("vol/arch") + "/x/../film.mkv", at("vol/arch/film.mkv")},
		{"dots from one root into another", two, at("katalog") + "/../vol/arch/film.mkv", at("vol/arch/film.mkv")},
		{"dots written as an encoding are a name", two, at("vol/arch") + "/%2e%2e/%2e%2e/outside/film.mkv", at("vol/arch") + "/%2e%2e/%2e%2e/outside/film.mkv"},
		{"a link out", two, at("vol/arch/out.mkv"), ""},
		{"a folder's link out", two, at("vol/arch/out/film.mkv"), ""},
		{"a link to a folder beside the root", two, at("vol/arch/up/inner/film.mkv"), ""},
		{"a link into another root", two, at("vol/arch/across.mkv"), at("katalog/media/film.mkv")},
		{"a link to nothing", two, at("vol/arch/gone.mkv"), at("vol/arch/gone.mkv")},
		{"a file that is not there", two, at("vol/arch/other.mkv"), at("vol/arch/other.mkv")},
		{"a root that is a link", list("katalog", "linked"), at("linked/film.mkv"), at("vol/arch/film.mkv")},
		{"a root that is not there", list("katalog", "unmounted"), at("katalog/media/film.mkv"), at("katalog/media/film.mkv")},
		{"a relative path", two, "vol/arch/film.mkv", ""},
		{"no path", two, "", ""},
		{"a list that names no root", ":", at("katalog/media/film.mkv"), ""},

		// One root, as it always was: the path alone counts.
		{"one root: inside", at("katalog"), at("katalog/media/film.mkv"), at("katalog/media/film.mkv")},
		{"one root: outside", at("katalog"), at("vol/arch/film.mkv"), ""},
		{"one root: a link out", at("vol/arch"), at("vol/arch/out.mkv"), at("vol/arch/out.mkv")},
		{"one root: dots", at("vol/arch"), at("vol/arch") + "/../../outside/film.mkv", ""},
		{"no root", "", at("outside/film.mkv"), at("outside/film.mkv")},
	} {
		file, ok, _ := underMediaRoot(tc.roots, tc.path)
		if ok != (tc.file != "") || ok && file != tc.file {
			t.Errorf("%s: %q, %v; want %q", tc.name, file, ok, tc.file)
		}
	}
}

// Everything that opens an original does so under each root and nowhere
// else: a session's source, /play/info and an embedded subtitle.
func TestLC4AnOriginalIsOpenedUnderEachRoot(t *testing.T) {
	at, link := volumes(t)
	link("vol/arch/out.mkv", at("outside/film.mkv"))
	roots := at("katalog") + ":" + at("vol/arch")
	probe := probeFFprobe(t, `{"streams":[{"codec_type":"video","codec_name":"h264","width":1280,"height":720}],"format":{"duration":"10"}}`)
	for path, opened := range map[string]bool{
		"katalog/media/film.mkv":     true,
		"vol/arch/film.mkv":          true,
		"vol/archive/inner/film.mkv": false,
		"vol/arch/out.mkv":           false,
		"outside/film.mkv":           false,
	} {
		c := fakeKatalog(t, at(path))
		hls := &HLSHandler{Catalog: c, MediaRoot: roots, FFprobeBin: probe, FFmpegBin: fakeBin(t, "ffmpeg", "echo WEBVTT"), CacheDir: t.TempDir()}
		ownHLS(t, hls)
		src, err := hls.resolveSource(context.Background(), "i1", "", "")
		if opened && (err != nil || src.file != at(path)) || !opened && err == nil {
			t.Errorf("%s: source %+v, %v", path, src, err)
		}

		h := ownPlay(t, &Handler{Catalog: c, MediaRoot: roots, FFprobeBin: probe, FFmpegBin: hls.FFmpegBin, CacheDir: hls.CacheDir, HLS: hls})
		r := chi.NewRouter()
		r.Get("/api/play/{itemId}/info", h.Info)
		r.Get("/api/play/{itemId}/subs/{streamIndex}.vtt", h.EmbeddedSubtitle)
		for _, url := range []string{"/api/play/i1/info", "/api/play/i1/subs/0.vtt"} {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
			refused := w.Code == http.StatusInternalServerError && strings.Contains(w.Body.String(), "outside the configured media root")
			if opened && w.Code != http.StatusOK || !opened && !refused {
				t.Errorf("%s of %s: %d %q", url, path, w.Code, w.Body)
			}
		}
	}
}

// /play/info names a linked original as the catalog does, whichever file of
// another root its link leads to.
func TestLC4InfoNamesAnOriginalAsTheCatalogDoes(t *testing.T) {
	at, link := volumes(t)
	link("vol/arch/A Film (2001).mkv", at("katalog/media/film.mkv"))
	h := &Handler{Catalog: fakeKatalog(t, at("vol/arch/A Film (2001).mkv")), MediaRoot: at("katalog") + ":" + at("vol/arch"),
		FFprobeBin: probeFFprobe(t, `{"streams":[{"codec_type":"video","codec_name":"h264","width":1280,"height":720}],"format":{"duration":"10"}}`)}
	r := chi.NewRouter()
	r.Get("/api/play/{itemId}/info", h.Info)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/play/i1/info", nil))
	var body struct{ Filename string }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Filename != "A Film (2001).mkv" {
		t.Errorf("%d: filename %q, %v", w.Code, body.Filename, err)
	}
}

// A subtitle beside an original is served from each root, and through no link
// that leaves them; with one root its links are not followed, as before.
func TestLC4ASubtitleBesideAnOriginalIsServedFromEachRoot(t *testing.T) {
	at, link := volumes(t)
	for _, dir := range []string{"vol/arch", "outside"} {
		if err := os.WriteFile(at(dir+"/film.en.vtt"), []byte("WEBVTT\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link("vol/arch/out.en.vtt", at("outside/film.en.vtt"))
	serve := func(roots, path string) int {
		katalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"itemId": "i1", "path": at(path), "format": "webvtt", "lang": "eng"})
		}))
		defer katalog.Close()
		h := &Handler{Catalog: catalog.New(katalog.URL), MediaRoot: roots}
		r := chi.NewRouter()
		r.Get("/api/play/subs/{subID}.vtt", h.SidecarSubtitle)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/play/subs/s1.vtt", nil))
		return w.Code
	}
	two := at("katalog") + ":" + at("vol/arch")
	for _, tc := range []struct {
		roots, path string
		want        int
	}{
		{two, "vol/arch/film.en.vtt", http.StatusOK},
		{two, "vol/arch/out.en.vtt", http.StatusForbidden},
		{two, "outside/film.en.vtt", http.StatusForbidden},
		{at("vol/arch"), "vol/arch/out.en.vtt", http.StatusOK},
		{at("katalog"), "vol/arch/film.en.vtt", http.StatusForbidden},
	} {
		if got := serve(tc.roots, tc.path); got != tc.want {
			t.Errorf("%s under %s: %d, want %d", tc.path, tc.roots, got, tc.want)
		}
	}
}
