package play

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/catalog"
)

// answeringKatalog is a katalog-api answering every /asset lookup with the
// status asset and every /playback lookup, an item's or an extra's, with the
// status playback; with 200 for asset the file at path.
func answeringKatalog(t *testing.T, asset int, path string, playback int) *catalog.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := playback
		if strings.HasSuffix(r.URL.Path, "/asset") {
			status = asset
		}
		if status != http.StatusOK {
			http.Error(w, "boom", status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/asset") {
			_, _ = w.Write([]byte(`{"path":"` + path + `","isPrimary":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"itemId":"i1"}`)) // no package
	}))
	t.Cleanup(srv.Close)
	return catalog.New(srv.URL)
}

// On the fly, a title without a package whose lookup katalog-api fails is
// answered 502 try-again, which a player tries again; 404 stays for what the
// catalog does not have (#37).
func TestIssue37OnTheFlyACatalogThatCannotBeAskedIsTryAgain(t *testing.T) {
	const down, none, ok = http.StatusInternalServerError, http.StatusNotFound, http.StatusOK
	root := t.TempDir()
	gone := filepath.Join(root, "gone.mkv")
	if _, err := os.Stat(gone); err == nil {
		t.Fatal("the file is there")
	}
	const extra = "/extras/e0000000-0000-4000-8000-000000000001"
	routes := []string{
		"/master.m3u8", "/high/index.m3u8", "/high/init.mp4", "/high/1.m4s",
		"/copy/index.m3u8", "/copy/init.mp4", "/copy/1.m4s",
		"/video/index.m3u8", "/audiocopy0/index.m3u8", "/surround0/index.m3u8",
		"/audio/0/index.m3u8", "/audio/0/init.mp4", "/audio/0/1.m4s",
	}
	for _, c := range []struct {
		name            string
		asset, playback int
		under           string // "" the title's routes, else an extra's
		status          int
		body            string
	}{
		{"neither can be asked", down, down, "", 502, "try-again\n"},
		{"the original cannot be asked", down, none, "", 502, "try-again\n"},
		{"the original cannot be asked, no package", down, ok, "", 502, "try-again\n"},
		{"no original, the package cannot be asked", none, down, "", 502, "try-again\n"},
		{"the original gone, the package cannot be asked", ok, down, "", 502, "try-again\n"},
		{"an extra that cannot be asked", none, down, extra, 502, "try-again\n"},
		{"a title the catalog does not have", none, none, "", 404, "source unavailable\n"},
		{"an extra the catalog does not have", none, none, extra, 404, "extra not found\n"},
	} {
		katalog := answeringKatalog(t, c.asset, gone, c.playback)
		packages := NewResolver(katalog)
		h := ownHLS(t, &HLSHandler{Catalog: katalog, Packages: packages, MediaRoot: root})
		t.Cleanup(packages.lookups.Wait)
		for _, route := range routes {
			// An extra has its ladder and audio routes only.
			if c.under != "" && (strings.HasPrefix(route, "/copy/") || strings.HasPrefix(route, "/video/") ||
				strings.HasPrefix(route, "/audiocopy") || strings.HasPrefix(route, "/surround")) {
				continue
			}
			w := get(h, "/api/play/i1"+c.under+route)
			if w.Code != c.status || w.Body.String() != c.body {
				t.Errorf("%s, %s: %d %q, want %d %q", c.name, route, w.Code, w.Body, c.status, c.body)
			}
		}
	}
}

// /info and the embedded subtitles answer a title with no original to read
// try-again while katalog-api cannot say whether it has a package; 404 stays for
// a title that has neither (#39).
func TestIssue39InfoAndSubtitlesAreTryAgainWhereThePackageCannotBeAsked(t *testing.T) {
	const down, none, ok = http.StatusInternalServerError, http.StatusNotFound, http.StatusOK
	root := t.TempDir()
	gone := filepath.Join(root, "gone.mkv")
	for _, c := range []struct {
		name            string
		asset, playback int
		status          int
		body            string
	}{
		{"no original, the package cannot be asked", none, down, 502, "try-again\n"},
		{"the original gone, the package cannot be asked", ok, down, 502, "try-again\n"},
		{"no original, no package", none, ok, 404, "not-found\n"},
		{"a title the catalog does not have", none, none, 404, "not-found\n"},
		{"the original gone, no package", ok, ok, 404, "file missing on filesystem\n"},
		{"the original gone, a title the catalog has no playback of", ok, none, 404, "file missing on filesystem\n"},
	} {
		katalog := answeringKatalog(t, c.asset, gone, c.playback)
		packages := NewResolver(katalog)
		h := ownPlay(t, &Handler{Catalog: katalog, Packages: packages, MediaRoot: root})
		router := chi.NewRouter()
		router.Get("/api/play/{itemId}/info", h.Info)
		router.Get("/api/play/{itemId}/subtitles/{streamIndex}.vtt", h.EmbeddedSubtitle)
		for _, route := range []string{"/info", "/subtitles/0.vtt"} {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/play/i1"+route, nil))
			if w.Code != c.status || w.Body.String() != c.body {
				t.Errorf("%s, %s: %d %q, want %d %q", c.name, route, w.Code, w.Body, c.status, c.body)
			}
		}
	}
}

// An original that cannot be asked for does not stop a package that plays: the
// title plays on the fly from it (#37).
func TestIssue37APackagePlaysWhereTheOriginalCannotBeAsked(t *testing.T) {
	l := stageLibrary(t)
	katalog := answeringKatalog(t, http.StatusInternalServerError, "", http.StatusInternalServerError)
	h := ownHLS(t, &HLSHandler{Catalog: katalog, Packages: l.packages,
		FFmpegBin: windowFFmpeg(t, t.TempDir(), 0, 4, ""), TranscodePreset: "veryfast"})
	for _, route := range []string{"master.m3u8", "high/index.m3u8"} {
		w := get(h, "/api/play/"+libItem+"/"+route+"?caps=avc,aac")
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), "#EXTM3U") {
			t.Errorf("%s: %d %q, want the playlist", route, w.Code, w.Body)
		}
	}
}
