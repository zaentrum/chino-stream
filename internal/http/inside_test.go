package http

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zaentrum/chino-stream/internal/catalog"
	"github.com/zaentrum/chino-stream/internal/play"
	"github.com/zaentrum/chino-stream/internal/storage"
)

// What an app is answered names no file, no path and no address of the
// platform's inside (#31). These tests walk the routes of the router with a
// title that is packaged and one that is not, with each kind of failure behind
// them.

const (
	// flyItem is a title that has its original and no package.
	flyItem = "0f10f100-0000-4000-8000-000000000004"
	// arrived is in the name of every original here, and inner in every
	// text a failing service says: neither may be in an answer.
	arrived = "arrival copy"
	inner   = "inner.example"
)

// insideStage is the files of the two titles under base: heldItem packaged, by
// a manifest that names no title but the file it was made from, with a
// subtitle, a font and an extra; flyItem as its original alone.
type insideStage struct {
	base, root, pkg, extra, packagedOriginal, original, cache string
}

func stageInside(t *testing.T) *insideStage {
	t.Helper()
	// Not t.TempDir: warming goes on writing the cache after a test.
	base, err := os.MkdirTemp("", "inside-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if base, err = filepath.EvalSymlinks(base); err != nil {
		t.Fatal(err)
	}
	s := &insideStage{base: base, root: filepath.Join(base, "library"), cache: filepath.Join(base, "cache")}
	s.pkg = filepath.Join(s.root, "movies", heldItem[:2], heldItem)
	s.extra = filepath.Join(s.root, "extras", heldExtra[:2], heldExtra)
	s.packagedOriginal = filepath.Join(s.root, "arrivals", "Sintel (2010) "+arrived+".mkv")
	s.original = filepath.Join(s.root, "arrivals", "Big Buck Bunny (2008) "+arrived+".mkv")
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := filepath.Join("..", "play", "testdata", "packages", "movies", heldItem[:2], heldItem)
	err = filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		write(filepath.Join(s.pkg, rel), string(b))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(s.pkg, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "title")
	m["source"] = map[string]any{"path": s.packagedOriginal, "durationMs": 60000}
	m["subtitles"] = []any{map[string]any{"id": "s1", "language": "eng", "path": "subs/0.vtt", "format": "webvtt", "hls": "hls/s0"}}
	if raw, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(s.pkg, "manifest.json"), string(raw))
	for _, r := range []string{"v0", "v1", "v2", "a0", "a1", "a2"} {
		write(filepath.Join(s.pkg, "hls", r, "init.mp4"), "init")
		write(filepath.Join(s.pkg, "hls", r, "seg-00001.m4s"), "segment")
	}
	write(filepath.Join(s.pkg, "trickplay", "thumbnails.vtt"), "WEBVTT\n\n00:00:00.000 --> 00:00:10.000\nsprite-1.jpg#xywh=0,0,160,90\n")
	write(filepath.Join(s.pkg, "trickplay", "sprite-1.jpg"), "jpg")
	write(filepath.Join(s.pkg, "subs", "0.vtt"), "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello.\n")
	write(filepath.Join(s.pkg, "subs", "0.ass"), "[Script Info]\n")
	write(filepath.Join(s.pkg, "subs", "fonts", "0.ttf"), "font")
	for name, body := range map[string]string{
		".complete":            "done\n",
		"manifest.json":        `{"version":2,"itemId":"` + heldExtra + `","type":"extra","parentId":"` + heldItem + `","renditions":{"video":[],"audio":[]}}`,
		"hls/master.m3u8":      "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS=\"avc1.64001f,mp4a.40.2\",RESOLUTION=1280x720\nv0/playlist.m3u8\n",
		"hls/v0/playlist.m3u8": "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.000,\nseg-00001.m4s\n#EXT-X-ENDLIST\n",
		"hls/v0/init.mp4":      "init",
		"hls/v0/seg-00001.m4s": "moof",
	} {
		write(filepath.Join(s.extra, filepath.FromSlash(name)), body)
	}
	write(s.packagedOriginal, "not a film")
	write(s.original, "not a film either")
	return s
}

// answers are what katalog-api says of the two titles.
func (s *insideStage) answers() map[string]any {
	asset := func(path string) map[string]any { return map[string]any{"path": path, "isPrimary": true} }
	return map[string]any{
		"/api/v1/items/" + heldItem + "/playback": map[string]any{"itemId": heldItem, "type": "movie",
			"package": map[string]any{"versionId": nil, "dir": s.pkg, "record": "manifest.json"}, "previous": []any{}, "original": nil},
		"/api/v1/items/" + flyItem + "/playback": map[string]any{"itemId": flyItem, "type": "movie",
			"package": nil, "previous": []any{}, "original": map[string]any{"path": s.original}},
		"/api/v1/items/" + heldItem + "/asset": asset(s.packagedOriginal),
		"/api/v1/items/" + flyItem + "/asset":  asset(s.original),
		"/api/v1/extras/" + heldExtra + "/playback": map[string]any{"extraId": heldExtra, "itemId": heldItem, "dir": s.extra,
			"record": "manifest.json", "packagedAt": "2026-10-06T08:00:00Z"},
		"/api/v1/subtitles/s1/asset": map[string]any{"itemId": heldItem, "path": filepath.Join(s.pkg, "subs", "0.vtt"),
			"format": "webvtt", "styledPath": filepath.Join(s.pkg, "subs", "0.ass"), "styledFormat": "ass"},
		"/api/v1/fonts/f1/asset": map[string]any{"itemId": heldItem, "path": filepath.Join(s.pkg, "subs", "fonts", "0.ttf"), "format": "ttf"},
		"/api/v1/packaged-ids":   map[string]any{"ids": []string{heldItem}},
	}
}

func insideKatalog(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func answering(answers map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, ok := answers[r.URL.Path]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(a)
	}
}

// goneAddress is the address of a service that is not there.
func goneAddress() string {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return srv.URL
}

func script(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

const (
	insideEncoders = `case "$*" in *-encoders*) echo ' A....D aac   AAC'; exit 0;; esac
`
	insideProbe = `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","profile":"High","pix_fmt":"yuv420p","width":1280,"height":720},` +
		`{"index":1,"codec_type":"audio","codec_name":"ac3","channels":6,"tags":{"language":"eng"}},` +
		`{"index":2,"codec_type":"subtitle","codec_name":"subrip","tags":{"language":"eng"}}],` +
		`"format":{"format_name":"matroska,webm","duration":"60.0"}}`
)

// insideRouter is the router over s as change makes its deps: by default every
// file is there, katalog-api answers, and ffmpeg and ffprobe stand-ins do.
func insideRouter(t *testing.T, s *insideStage, change func(d *Deps)) http.Handler {
	t.Helper()
	subs := play.NewSubtitleJobs()
	t.Cleanup(subs.Close)
	d := Deps{
		MediaRoot: s.root,
		FFmpegBin: script(t, "ffmpeg", insideEncoders+`for last; do :; done
case "$last" in
*.m3u8) out=$(dirname "$last"); echo init > "$out/init.mp4"; for i in 0 1 2 3 4 5 6 7 8 9; do echo seg > "$out/seg_$i.m4s"; done;;
*) printf 'WEBVTT\n';;
esac`),
		FFprobeBin:  script(t, "ffprobe", "cat <<'EOF'\n"+insideProbe+"\nEOF"),
		HLSCacheDir: s.cache,
		Subtitles:   subs,
	}
	change(&d)
	if d.Catalog == nil {
		d.Catalog = catalog.New(insideKatalog(t, answering(s.answers())))
	}
	h, err := NewRouter(d)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// logged collects the log while a test runs.
type logged struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logged) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func logOf(t *testing.T) *logged {
	t.Helper()
	l := &logged{}
	log.SetOutput(l)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return l
}

// walkInside asks every route of h that takes a credential, for both titles
// and as clients that play a title as it is and ones that have it encoded, and
// fails for an answer that says anything of the inside.
func walkInside(t *testing.T, h http.Handler, s *insideStage, with func(*http.Request), secrets ...string) map[string]*httptest.ResponseRecorder {
	t.Helper()
	secrets = append(secrets, s.base, arrived, inner, "127.0.0.1", "manifest.json", "subs/", `"filename"`, `"path"`)
	out := map[string]*httptest.ResponseRecorder{}
	for _, rt := range routesOf(t, h) {
		if routeClasses[rt.String()] == openRoute {
			continue
		}
		for _, item := range []string{heldItem, flyItem} {
			path := target(t, h, rt, item)
			for _, query := range []string{"caps=avc,hvc,aac,ac3", "caps=avc,aac,aacmc&q=medium&t=6"} {
				req := httptest.NewRequest(rt.method, path+"?"+query, nil)
				if with != nil {
					with(req)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				out[rt.method+" "+path+"?"+query] = w
				var head bytes.Buffer
				_ = w.Header().Write(&head)
				said := head.String() + w.Body.String()
				for _, secret := range secrets {
					if strings.Contains(said, secret) {
						t.Errorf("%s %s?%s: %d says %q: %q", rt.method, path, query, w.Code, secret, said)
					}
				}
			}
		}
	}
	return out
}

func TestIssue31NoAnswerNamesAFileAPathOrAnAddress(t *testing.T) {
	logOf(t)
	cases := []struct {
		name  string
		setup func(t *testing.T, s *insideStage) func(d *Deps)
	}{
		{"everything there", func(*testing.T, *insideStage) func(*Deps) { return func(*Deps) {} }},
		{"the catalog is not there", func(*testing.T, *insideStage) func(*Deps) {
			return func(d *Deps) { d.Catalog = catalog.New(goneAddress()) }
		}},
		{"the catalog fails", func(t *testing.T, s *insideStage) func(*Deps) {
			u := insideKatalog(t, func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "dial db."+inner+":5432: open "+s.original+": refused", http.StatusInternalServerError)
			})
			return func(d *Deps) { d.Catalog = catalog.New(u) }
		}},
		{"the catalog answers no JSON", func(t *testing.T, _ *insideStage) func(*Deps) {
			u := insideKatalog(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>" + inner)) })
			return func(d *Deps) { d.Catalog = catalog.New(u) }
		}},
		{"the catalog knows nothing", func(t *testing.T, _ *insideStage) func(*Deps) {
			u := insideKatalog(t, answering(nil))
			return func(d *Deps) { d.Catalog = catalog.New(u) }
		}},
		{"the files are gone", func(t *testing.T, s *insideStage) func(*Deps) {
			if err := os.RemoveAll(s.root); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(s.root, 0o755); err != nil {
				t.Fatal(err)
			}
			return func(*Deps) {}
		}},
		{"the files cannot be read", func(t *testing.T, s *insideStage) func(*Deps) {
			// A folder where a file is: it opens, and no read of it succeeds.
			for _, p := range []string{s.original, s.packagedOriginal, filepath.Join(s.pkg, "subs", "0.vtt"),
				filepath.Join(s.pkg, "subs", "0.ass"), filepath.Join(s.pkg, "subs", "fonts", "0.ttf"),
				filepath.Join(s.pkg, "hls", "v0", "seg-00001.m4s"), filepath.Join(s.pkg, "trickplay", "sprite-1.jpg")} {
				if err := os.RemoveAll(p); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(p, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			return func(*Deps) {}
		}},
		{"the records are damaged", func(t *testing.T, s *insideStage) func(*Deps) {
			for _, p := range []string{filepath.Join(s.pkg, "manifest.json"), filepath.Join(s.extra, "manifest.json")} {
				if err := os.WriteFile(p, []byte("{"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			return func(*Deps) {}
		}},
		{"the files are outside the media root", func(t *testing.T, s *insideStage) func(*Deps) {
			other := filepath.Join(s.base, "elsewhere")
			if err := os.MkdirAll(other, 0o755); err != nil {
				t.Fatal(err)
			}
			return func(d *Deps) { d.MediaRoot = other }
		}},
		{"ffmpeg and ffprobe fail", func(t *testing.T, _ *insideStage) func(*Deps) {
			fail := insideEncoders + `for a; do echo "$a: Invalid data found when processing input" >&2; done; exit 1`
			return func(d *Deps) {
				d.FFmpegBin, d.FFprobeBin = script(t, "ffmpeg", fail), script(t, "ffprobe", fail)
			}
		}},
		{"the storage fails a read", func(t *testing.T, _ *insideStage) func(*Deps) {
			fail := insideEncoders + `for a; do echo "$a: Input/output error" >&2; done; exit 1`
			return func(d *Deps) {
				d.FFmpegBin, d.FFprobeBin = script(t, "ffmpeg", fail), script(t, "ffprobe", fail)
			}
		}},
		{"the live worker fails", func(t *testing.T, s *insideStage) func(*Deps) {
			u := insideKatalog(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/readyz" {
					return
				}
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]any{"class": "internal", "error": "open " + s.original + " on worker." + inner})
			})
			return func(d *Deps) { d.LiveWorkerURL, d.LiveWorkerMode = u, play.LiveWorkerOn }
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := stageInside(t)
			change := c.setup(t, s)
			got := walkInside(t, insideRouter(t, s, change), s, nil)
			if c.name != "everything there" {
				return
			}
			// The walk reaches what it is meant to: these were answered.
			for _, u := range []string{
				"/api/play/" + heldItem + "/info", "/api/play/" + flyItem + "/info",
				"/api/play/" + heldItem + "/extras/" + heldExtra + "/info",
			} {
				w := got["GET "+u+"?caps=avc,hvc,aac,ac3"]
				if w.Code != 200 || !strings.Contains(w.Body.String(), `"subtitle_tracks":`) {
					t.Errorf("%s: %d %q", u, w.Code, w.Body)
				}
			}
			if w := got["GET /api/play/"+heldItem+"/info?caps=avc,hvc,aac,ac3"]; !strings.Contains(w.Body.String(), `"hls":"hls/s0"`) {
				t.Errorf("the packaged title's subtitle is not listed: %q", w.Body)
			}
		})
	}
}

// With a media root whose server does not answer, what an app is told is that
// the storage is away, and no more (#31).
func TestIssue31AStorageThatIsAwayIsSaidWithoutItsPath(t *testing.T) {
	logOf(t)
	s := stageInside(t)
	other := filepath.Join(s.base, "second")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	h := insideRouter(t, s, func(d *Deps) { d.MediaRoot = other + ":" + s.root })
	away := make(chan struct{})
	restoreLimit := storage.SetLimit(20 * time.Millisecond)
	restoreHook := storage.SetBefore(func(path string) {
		if strings.HasPrefix(path, s.root) {
			<-away
		}
	})
	t.Cleanup(func() {
		close(away)
		restoreHook()
		restoreLimit()
		storage.SetRoots(nil)
	})
	got := walkInside(t, h, s, nil)
	w := got["GET /api/play/subs/s1.vtt?caps=avc,hvc,aac,ac3"]
	if w.Code != 503 || w.Body.String() != "storage-away\n" {
		t.Errorf("subtitle: %d %q, want 503 storage-away", w.Code, w.Body)
	}
}

// A lookup that katalog-api fails answers a code; the cause, with the address
// asked, goes to the log (#31).
func TestIssue31ACatalogFailureIsACode(t *testing.T) {
	s := stageInside(t)
	down := goneAddress()
	routes := map[string]int{
		"/api/play/subs/s1.vtt":                      502,
		"/api/play/subs/s1.ass":                      502,
		"/api/play/fonts/f1.ttf":                     502,
		"/api/play/" + flyItem + "/subtitles/0.vtt":  500,
		"/api/play/" + flyItem + "/info":             500,
		"/api/play/" + flyItem + "/v0/seg-00001.m4s": 502,
	}
	for _, c := range []struct {
		name, katalog, code string
		status              func(failed int) int
		logged              bool
	}{
		{"not there", down, "try-again\n", func(failed int) int { return failed }, true},
		{"knows nothing", insideKatalog(t, answering(nil)), "not-found\n", func(int) int { return 404 }, false},
	} {
		h := insideRouter(t, s, func(d *Deps) { d.Catalog = catalog.New(c.katalog) })
		for path, failed := range routes {
			// A package that is not there is said by its own words.
			if c.katalog != down && strings.Contains(path, "/v0/") {
				continue
			}
			l := logOf(t)
			w := ask(h, http.MethodGet, path, "", "", nil)
			if w.Code != c.status(failed) || w.Body.String() != c.code {
				t.Errorf("%s, %s: %d %q, want %d %q", c.name, path, w.Code, w.Body, c.status(failed), c.code)
			}
			if c.logged && !strings.Contains(l.String(), down) {
				t.Errorf("%s, %s: the log does not say what was asked: %q", c.name, path, l)
			}
		}
	}
}

// A sign-in that cannot be checked, its keys out of reach, is refused without
// the address they are asked at (#31).
func TestIssue31ATokenThatCannotBeCheckedSaysNoAddress(t *testing.T) {
	l := logOf(t)
	s := stageInside(t)
	keys := goneAddress() + "/keys"
	var issuer string
	issuer = insideKatalog(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "jwks_uri": keys,
			"authorization_endpoint": issuer + "/a", "token_endpoint": issuer + "/t",
			"id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	h := insideRouter(t, s, func(d *Deps) {
		d.AuthEnabled, d.OIDCIssuer, d.OIDCAudience, d.StreamSigningKey = true, issuer, "chino-web", signingKey
	})
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	signed := enc([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + enc([]byte(`{"iss":"`+issuer+`","aud":"chino-web","exp":`+
		strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)+`}`))
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	got := walkInside(t, h, s, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+signed+"."+enc(sig)) })
	for u, w := range got {
		if w.Code != 401 || w.Body.String() != "invalid token\n" {
			t.Fatalf("%s: %d %q, want 401 invalid token", u, w.Code, w.Body)
		}
	}
	if !strings.Contains(l.String(), keys) {
		t.Errorf("the log does not say where the keys were asked: %q", l)
	}
}
