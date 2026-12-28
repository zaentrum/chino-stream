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

// An original outside the media roots (its volume no longer listed) is as one
// that is not there: the package plays. It is still never opened.

// outsideOriginals is an original in a folder that is no root, as written, by
// way of "..", and through a link that lies in a root; roots are two, so
// links are followed.
func outsideOriginals(t *testing.T) (roots, outside string, paths map[string]string) {
	t.Helper()
	at, link := volumes(t)
	link("vol/arch/out.mkv", at("outside/film.mkv"))
	link("vol/arch/out", at("outside"))
	return at("katalog") + ":" + at("vol/arch"), at("outside"), map[string]string{
		"written so":            at("outside/film.mkv"),
		"through dots":          at("vol/arch") + "/../../outside/film.mkv",
		"through a link":        at("vol/arch/out.mkv"),
		"through a folder link": at("vol/arch/out/film.mkv"),
	}
}

// outsideRoutes are the routes that look an original up, each as a session
// asks it, plain and held to a highest quality.
func outsideRoutes() []string {
	var out []string
	for _, route := range []string{
		"master.m3u8?caps=avc,aac",
		"high/index.m3u8?caps=avc,aac",
		"high/init.mp4?caps=avc,aac",
		"high/0.m4s?caps=avc,aac",
		"audio/0/index.m3u8?caps=avc,aac",
		"audio/0/init.mp4?caps=avc,aac",
		"audio/0/0.m4s?caps=avc,aac",
		"copy/index.m3u8?caps=avc,aac",
		"video/index.m3u8?caps=avc,aac",
		"info?caps=avc,aac",
		"subtitles/0.vtt?caps=avc,aac",
		"subtitles/9.vtt?caps=avc,aac",
	} {
		out = append(out, route, route+"&max_height=480")
	}
	return out
}

// outsidePlay runs route against both handlers over the staged library, its
// asset answered by c, and returns the answer and every run of ffmpeg and
// ffprobe it made.
func outsidePlay(t *testing.T, l *library, c *catalog.Client, roots, route string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	state := t.TempDir()
	ffmpeg := windowFFmpeg(t, state, 0, 4, "")
	ran := filepath.Join(state, "probed")
	ffprobe := fakeBin(t, "ffprobe", `printf '%s\n' "$*" >> '`+ran+`'
echo '{"streams":[{"codec_type":"video","codec_name":"h264","width":1280,"height":720}],"format":{"duration":"10"}}'`)
	cache := t.TempDir()
	hls := &HLSHandler{Catalog: c, Packages: l.packages, MediaRoot: roots, FFmpegBin: ffmpeg, FFprobeBin: ffprobe,
		CacheDir: cache, TranscodePreset: "veryfast"}
	ownHLS(t, hls)
	h := ownPlay(t, &Handler{Catalog: c, Packages: l.packages, MediaRoot: roots, FFmpegBin: ffmpeg, FFprobeBin: ffprobe, CacheDir: cache})
	r := chi.NewRouter()
	r.Route("/api/play/{itemId}", func(r chi.Router) {
		r.Get("/info", h.Info)
		r.Get("/subtitles/{streamIndex}.vtt", h.EmbeddedSubtitle)
		hls.Routes(r)
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/play/"+libItem+"/"+route, nil))
	hls.copyWork.Wait()
	runs, err := os.ReadFile(filepath.Join(state, "args"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	probes, err := os.ReadFile(ran)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return w, string(runs) + string(probes)
}

// Every route answers a packaged title whose original is outside the roots as
// it answers one whose original is missing — the package, its limit included
// — and reads nothing of that original.
func TestAnOriginalOutsideTheRootsPlaysFromThePackage(t *testing.T) {
	roots, outside, paths := outsideOriginals(t)
	l := stageLibrary(t)
	for _, route := range outsideRoutes() {
		want, _ := outsidePlay(t, l, noAsset(t), roots, route)
		for how, path := range paths {
			w, ran := outsidePlay(t, l, fakeKatalog(t, path), roots, route)
			if w.Code != want.Code || w.Body.String() != want.Body.String() {
				t.Errorf("%s, %s: %d %q; without an original %d %q", how, route, w.Code, w.Body, want.Code, want.Body)
			}
			for _, not := range []string{outside, path} {
				if strings.Contains(ran, not) {
					t.Errorf("%s, %s: the original was opened:\n%s", how, route, ran)
				}
			}
		}
	}
	// What is compared is playback, not a shared error.
	for _, route := range []string{"master.m3u8?caps=avc,aac", "high/0.m4s?caps=avc,aac", "audio/0/0.m4s?caps=avc,aac", "info?caps=avc,aac"} {
		if w, ran := outsidePlay(t, l, fakeKatalog(t, paths["written so"]), roots, route); w.Code != http.StatusOK ||
			strings.HasPrefix(route, "high/0") && !strings.Contains(ran, l.version(libNew)) {
			t.Errorf("%s: %d %q\n%s", route, w.Code, w.Body, ran)
		}
	}
}

// A title with no package to play keeps the error that names the media root:
// none at all, or one katalog-api names that cannot be read (its original is
// not retired, so it is not said to be).
func TestAnOriginalOutsideTheRootsWithoutAPackageStaysAnError(t *testing.T) {
	roots, outside, paths := outsideOriginals(t)
	for name, pkg := range map[string]*catalog.PackageRef{
		"no package":       nil,
		"a broken package": {VersionID: libNew, Dir: filepath.Join(t.TempDir(), "gone"), Record: "package.json"},
	} {
		l := stageLibrary(t)
		l.katalog.setItem(catalog.Playback{ItemID: libItem, Package: pkg})
		for how, path := range paths {
			for _, route := range []string{"master.m3u8", "high/0.m4s", "audio/0/init.mp4", "info", "subtitles/0.vtt"} {
				w, ran := outsidePlay(t, l, fakeKatalog(t, path), roots, route)
				if w.Code < 400 || !strings.Contains(w.Body.String(), "outside the configured media root") {
					t.Errorf("%s, %s, %s: %d %q", name, how, route, w.Code, w.Body)
				}
				if strings.Contains(ran, outside) || strings.Contains(ran, path) {
					t.Errorf("%s, %s, %s: the original was opened:\n%s", name, how, route, ran)
				}
			}
		}
	}
}
