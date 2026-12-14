package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zaentrum/chino-stream/internal/auth"
	"github.com/zaentrum/chino-stream/internal/catalog"
	"github.com/zaentrum/chino-stream/internal/play"
)

const (
	// heldItem is the title the passes of these tests are held to: the
	// ladder package (sessioncache_test.go), with an extra, trickplay, a
	// subtitle and a font of its own.
	heldItem = ladderItem
	// heldExtra is heldItem's extra.
	heldExtra = "e8e8e800-0000-4000-8000-000000000002"
	// otherItem is another title.
	otherItem = "0ee0ee00-0000-4000-8000-000000000003"
)

// castUser is the user part chino-api gives a cast session's pass held to
// item: the sender, the session, the item mark, then the marks of the
// sender's rights, the cap's last.
func castUser(item string) string {
	return "sender-1;cast=42;item=" + item + ";libraries=lib1;max_height=1080;max_rating=16"
}

// pass mints a pass for the user part user, valid for an hour.
func pass(t *testing.T, user string) string {
	t.Helper()
	return userToken(t, user, time.Now().Add(time.Hour))
}

// katalogLog is what the test's katalog-api was asked: each request's
// target and Authorization.
type katalogLog struct {
	mu   sync.Mutex
	seen []string
}

func (k *katalogLog) all() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return strings.Join(k.seen, "\n")
}

// heldRouter is the router serving heldItem — a copy of the ladder package,
// its renditions given an init and a segment, with trickplay, a subtitle
// (s1, its styled original beside it) and a font (f1) in its subs/ — and
// heldExtra, from a katalog-api that logs what it is asked.
func heldRouter(t *testing.T) (http.Handler, *katalogLog) {
	t.Helper()
	root := t.TempDir()
	src := filepath.Join("..", "play", "testdata", "packages", "movies", heldItem[:2], heldItem)
	dir := filepath.Join(root, "movies", heldItem[:2], heldItem)
	write := func(name, body string) {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	err := filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		write(filepath.ToSlash(rel), string(b))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"v0", "v1", "v2", "a0", "a1", "a2"} {
		write("hls/"+r+"/init.mp4", "the init of "+r)
		write("hls/"+r+"/seg-00001.m4s", "a segment of "+r)
	}
	write("trickplay/thumbnails.vtt", "WEBVTT\n\n00:00:00.000 --> 00:00:10.000\nsprite-1.jpg#xywh=0,0,160,90\n")
	write("trickplay/sprite-1.jpg", "\xff\xd8\xff\xe0")
	write("subs/0.vtt", "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello.\n")
	write("subs/0.ass", "[Script Info]\n")
	write("subs/fonts/0.ttf", "\x00\x01\x00\x00")

	xdir := filepath.Join(root, "extras", heldExtra[:2], heldExtra)
	for name, body := range map[string]string{
		".complete":            "done\n",
		"manifest.json":        `{"version":2,"itemId":"` + heldExtra + `","type":"extra","parentId":"` + heldItem + `","extraKind":"trailer","renditions":{"video":[],"audio":[]}}`,
		"hls/master.m3u8":      "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS=\"avc1.64001f,mp4a.40.2\",RESOLUTION=1280x720\nv0/playlist.m3u8\n",
		"hls/v0/playlist.m3u8": "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.000,\nseg-00001.m4s\n#EXT-X-ENDLIST\n",
		"hls/v0/iframes.m3u8":  "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-I-FRAMES-ONLY\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.000,\n#EXT-X-BYTERANGE:4@0\nseg-00001.m4s\n#EXT-X-ENDLIST\n",
		"hls/v0/init.mp4":      "init",
		"hls/v0/seg-00001.m4s": "moof",
	} {
		p := filepath.Join(xdir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	answers := map[string]any{
		"/api/v1/items/" + heldItem + "/playback": map[string]any{"itemId": heldItem, "type": "movie",
			"package": map[string]any{"versionId": nil, "dir": dir, "record": "manifest.json"}, "previous": []any{}, "original": nil},
		"/api/v1/extras/" + heldExtra + "/playback": map[string]any{"extraId": heldExtra, "itemId": heldItem, "dir": xdir,
			"record": "manifest.json", "packagedAt": "2026-10-06T08:00:00Z"},
		"/api/v1/subtitles/s1/asset": map[string]any{"itemId": heldItem, "path": filepath.Join(dir, "subs", "0.vtt"),
			"format": "webvtt", "styledPath": filepath.Join(dir, "subs", "0.ass"), "styledFormat": "ass"},
		"/api/v1/fonts/f1/asset": map[string]any{"itemId": heldItem, "path": filepath.Join(dir, "subs", "fonts", "0.ttf"), "format": "ttf"},
	}
	log := &katalogLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.mu.Lock()
		log.seen = append(log.seen, r.URL.String()+" "+r.Header.Get("Authorization"))
		log.mu.Unlock()
		a, ok := answers[r.URL.Path]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(a)
	}))
	t.Cleanup(srv.Close)
	h, err := NewRouter(Deps{
		Catalog:    catalog.New(srv.URL),
		MediaRoot:  root,
		OIDCIssuer: oidcIssuer(t), OIDCAudience: "chino-web", AuthEnabled: true,
		StreamSigningKey: signingKey, FFmpegBin: "ffmpeg", FFprobeBin: "ffprobe", HLSCacheDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return h, log
}

// samples are the values a route's parameters take in these tests, by the
// parameter as its pattern spells it. A parameter added to a route needs
// one here.
var samples = map[string]string{
	"{extraId}":                   heldExtra,
	"{subID}":                     "s1",
	"{fontID}":                    "f1",
	"{streamIndex}":               "0",
	"{quality:(high|medium|low)}": "high",
	"{seg:[0-9]+}":                "00001",
	"{audioIdx:[0-9]+}":           "0",
	"{track:audiocopy[0-9]+}":     "audiocopy0",
	"{track:surround[0-9]+}":      "surround0",
	"{rendId:[va][0-9]+}":         "v0",
	"{rendId:s[0-9]+}":            "s0",
	"{rendId:[vas][0-9]+}":        "v0",
	"{n:[0-9]+}":                  "1",
}

var param = regexp.MustCompile(`\{[^}]*\}`)

// route is one route of the router, as chi.Walk names it.
type route struct{ method, pattern string }

func (r route) String() string { return r.method + " " + r.pattern }

// routesOf are the routes of the router h, sorted.
func routesOf(t *testing.T, h http.Handler) []route {
	t.Helper()
	var all []route
	if err := chi.Walk(h.(chi.Routes), func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		all = append(all, route{method, pattern})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].String() < all[j].String() })
	return all
}

// target is the path of rt for the title item, every parameter its sample;
// the test fails where one has none, or where the router routes the path
// to another route.
func target(t *testing.T, h http.Handler, rt route, item string) string {
	t.Helper()
	path := param.ReplaceAllStringFunc(rt.pattern, func(p string) string {
		if p == "{itemId}" {
			return item
		}
		v, ok := samples[p]
		if !ok {
			t.Fatalf("%s: no sample value for %s (add one to samples)", rt, p)
		}
		return v
	})
	rctx := chi.NewRouteContext()
	if !h.(*chi.Mux).Match(rctx, rt.method, path) || rctx.RoutePattern() != rt.pattern {
		t.Fatalf("%s: the sample %s is routed to %q", rt, path, rctx.RoutePattern())
	}
	return path
}

// carriers are the two ways a request brings its pass.
var carriers = []struct {
	name string
	with func(req *http.Request, pass string)
}{
	{"?stream=", func(req *http.Request, pass string) {
		q := req.URL.RawQuery
		if q != "" {
			q += "&"
		}
		req.URL.RawQuery = q + "stream=" + pass
	}},
	{"Authorization: Stream", func(req *http.Request, pass string) { req.Header.Set("Authorization", "Stream "+pass) }},
}

// ask is h's answer to method path?query with the pass brought by with (no
// pass for a nil with).
func ask(h http.Handler, method, path, query, pass string, with func(*http.Request, string)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.URL.RawQuery = query
	req.RequestURI = ""
	if with != nil {
		with(req, pass)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// Every route of the router is classified (routeClasses), and is held as its
// class says: a route of a title answers a pass held to another title 403,
// whatever spelling of its own title the other is (a prefix, another case,
// one longer) and also a pass held to no title (two item marks, an empty
// one), and answers a pass held to its own title as it answers one without
// a mark; a subtitle's or a font's route the same, by the title katalog-api
// answers for the subtitle or font; a route of no title refuses every
// marked pass and answers an unmarked one as before; a route that takes no
// credential answers the same with any pass or none. In ?stream= and in the
// header alike. A route added to the router without a class fails here, and
// so does a class for a route the router no longer has. (#8)
func TestEveryRouteIsHeldToItsTitle(t *testing.T) {
	h, _ := heldRouter(t)
	routes := routesOf(t, h)
	walked := map[string]bool{}
	for _, rt := range routes {
		walked[rt.String()] = true
		if routeClasses[rt.String()] == unclassified {
			t.Errorf("%s has no class in routeClasses: say whether it serves one title (titleRoute), a subtitle's or a font's file (assetRoute), no title (noTitleRoute) or takes no credential (openRoute)", rt)
		}
	}
	for name := range routeClasses {
		if !walked[name] {
			t.Errorf("routeClasses names %s, which the router does not have", name)
		}
	}
	if t.Failed() {
		return
	}

	unmarked := pass(t, "user-1")
	own := pass(t, castUser(heldItem))
	notOwn := map[string]string{
		"another title":         pass(t, castUser(otherItem)),
		"a prefix of the title": pass(t, castUser(heldItem[:8])),
		"the title upper-cased": pass(t, castUser(strings.ToUpper(heldItem))),
		"the title and more":    pass(t, castUser(heldItem+"0")),
		"two item marks":        pass(t, "sender-1;cast=42;item="+heldItem+";item="+heldItem),
		"an empty item mark":    pass(t, "sender-1;cast=42;item=;max_rating=16"),
	}
	const query = "caps=avc,hvc,aac,eac3&q=medium"
	counted := map[routeClass]int{}
	for _, rt := range routes {
		class := routeClasses[rt.String()]
		counted[class]++
		path := target(t, h, rt, heldItem)
		for _, c := range carriers {
			before := ask(h, rt.method, path, query, unmarked, c.with)
			mine := ask(h, rt.method, path, query, own, c.with)
			switch class {
			case titleRoute, assetRoute:
				if before.Code == http.StatusForbidden || mine.Code != before.Code {
					t.Errorf("%s, %s: a pass held to the title %d %q, one without a mark %d %q", rt, c.name, mine.Code, mine.Body, before.Code, before.Body)
				}
				for name, p := range notOwn {
					if w := ask(h, rt.method, path, query, p, c.with); w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != play.OtherTitle {
						t.Errorf("%s, %s, a pass held to %s: %d %q, want 403 %q", rt, c.name, name, w.Code, w.Body, play.OtherTitle)
					}
				}
				if class == titleRoute {
					// The path names the title in another spelling than
					// the mark's.
					upper := target(t, h, rt, strings.ToUpper(heldItem))
					if w := ask(h, rt.method, upper, query, own, c.with); w.Code != http.StatusForbidden {
						t.Errorf("%s, %s: the title upper-cased in the path, a pass held to it: %d %q, want 403", rt, c.name, w.Code, w.Body)
					}
				}
			case noTitleRoute:
				if before.Code == http.StatusForbidden {
					t.Errorf("%s, %s: a pass without a mark %d %q", rt, c.name, before.Code, before.Body)
				}
				for name, p := range map[string]string{"its title": own, "another title": notOwn["another title"]} {
					if w := ask(h, rt.method, path, query, p, c.with); w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != noTitle {
						t.Errorf("%s, %s, a pass held to %s: %d %q, want 403 %q", rt, c.name, name, w.Code, w.Body, noTitle)
					}
				}
			case openRoute:
				none := ask(h, rt.method, path, query, "", nil)
				for _, p := range []string{unmarked, own, notOwn["another title"]} {
					if w := ask(h, rt.method, path, query, p, c.with); w.Code != none.Code {
						t.Errorf("%s, %s: %d with a pass, %d without", rt, c.name, w.Code, none.Code)
					}
				}
			}
		}
	}
	if counted[titleRoute] == 0 || counted[assetRoute] == 0 || counted[noTitleRoute] == 0 {
		t.Errorf("routes by class: %v", counted)
	}
}

// heldOK are routes of heldItem that answer 200 with heldRouter's
// packages, by the class's pattern: what makes TestAHeaderPassIsInNoAnswer
// read answers, not only refusals.
var heldOK = []string{
	"GET /api/play/{itemId}/master.m3u8",
	"GET /api/play/{itemId}/info",
	"GET /api/play/{itemId}/{rendId:[va][0-9]+}/playlist.m3u8",
	"GET /api/play/{itemId}/{rendId:[va][0-9]+}/iframes.m3u8",
	"GET /api/play/{itemId}/{rendId:[va][0-9]+}/init.mp4",
	"GET /api/play/{itemId}/{rendId:[va][0-9]+}/seg-{seg:[0-9]+}.m4s",
	"GET /api/play/{itemId}/{rendId:s[0-9]+}/playlist.m3u8",
	"GET /api/play/{itemId}/{rendId:s[0-9]+}/seg-{seg:[0-9]+}.vtt",
	"GET /api/play/{itemId}/trickplay/thumbnails.vtt",
	"GET /api/play/{itemId}/trickplay/sprite-{n:[0-9]+}.jpg",
	"GET /api/play/{itemId}/extras/{extraId}/master.m3u8",
	"GET /api/play/{itemId}/extras/{extraId}/{rendId:[vas][0-9]+}/playlist.m3u8",
	"GET /api/play/subs/{subID}.vtt",
	"GET /api/play/subs/{subID}.ass",
	"GET /api/play/fonts/{fontID}.ttf",
	"GET /api/play/packaged-ids",
	"GET /api/play/zap-feed",
}

// holds reports whether s holds the pass p in any spelling a request or an
// answer could carry it: as it is, percent-encoded, or its signature alone
// (which no other encoding of the pass leaves out).
func holds(s, p string) bool {
	sig := p[strings.IndexByte(p, '.')+1:]
	return strings.Contains(s, p) || strings.Contains(s, url.QueryEscape(p)) || strings.Contains(s, url.PathEscape(p)) ||
		strings.Contains(s, sig)
}

// A pass that comes in the header is in no answer: on every route, with or
// without an item mark, no body and no header of the answer holds it — nor
// a request to katalog-api — also when the request brings it in its query
// as well (?stream=, spelt %73tream, ?token=): the handlers get the request
// without it, so no playlist copies it into its URIs. The playlists still
// carry the rest of the query. With the pass in ?stream= the playlists carry
// it as before. (#8)
func TestAHeaderPassIsInNoAnswer(t *testing.T) {
	h, katalog := heldRouter(t)
	header := carriers[1].with
	ok := map[string]bool{}
	for _, user := range []string{"user-1", castUser(heldItem)} {
		p := pass(t, user)
		for _, query := range []string{
			"caps=avc,hvc,aac,eac3&q=medium",
			"caps=avc,hvc,aac,eac3&q=medium&stream=" + p,
			"%73tream=" + url.QueryEscape(p) + "&caps=avc,hvc,aac,eac3&q=medium",
			"token=" + p + "&caps=avc,hvc,aac,eac3&q=medium&t=12",
		} {
			for _, rt := range routesOf(t, h) {
				path := target(t, h, rt, heldItem)
				w := ask(h, rt.method, path, query, p, header)
				if w.Code == http.StatusOK || w.Code == http.StatusAccepted {
					ok[rt.String()] = true
				}
				if holds(w.Body.String(), p) {
					t.Errorf("%s ?%s, %s: the body holds the pass: %q", rt, query, user, w.Body)
				}
				for name, vs := range w.Header() {
					for _, v := range vs {
						if holds(v, p) {
							t.Errorf("%s ?%s, %s: the header %s holds the pass: %q", rt, query, user, name, v)
						}
					}
				}
				if strings.HasSuffix(path, ".m3u8") && w.Code == http.StatusOK && strings.Contains(w.Body.String(), "playlist.m3u8") &&
					!strings.Contains(w.Body.String(), "caps=avc,hvc,aac,eac3") {
					t.Errorf("%s ?%s: the playlist's URIs lost the rest of the query: %q", rt, query, w.Body)
				}
			}
			if holds(katalog.all(), p) {
				t.Errorf("?%s, %s: katalog-api was sent the pass:\n%s", query, user, katalog.all())
			}
		}
	}
	for _, name := range heldOK {
		if !ok[name] {
			t.Errorf("%s answered no 200 with a pass in the header", name)
		}
	}
	// The same playlists with the pass in ?stream= carry it on, as before.
	p := pass(t, "user-1")
	for _, path := range []string{"master.m3u8", "v0/playlist.m3u8", "s0/playlist.m3u8", "extras/" + heldExtra + "/master.m3u8"} {
		w := ask(h, http.MethodGet, "/api/play/"+heldItem+"/"+path, "caps=avc,hvc,aac,eac3&q=medium", p, carriers[0].with)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "stream="+p) {
			t.Errorf("%s ?stream=: %d %q", path, w.Code, w.Body)
		}
	}
}

// The playlist cache keeps no body that holds one session's pass for
// another's request: a playlist warmed by a request with its pass in
// ?stream= is served to a request with its pass in the header without that
// pass, and one warmed by the header is served to ?stream= with the query's
// own pass, whichever comes first, a marked pass's and an unmarked one's
// alike. (#8)
func TestAHeaderPassAndAQueryPassShareNoPlaylist(t *testing.T) {
	const query = "caps=avc,hvc,aac,eac3&q=medium"
	for _, first := range []int{0, 1} {
		h, _ := heldRouter(t)
		inQuery, inHeader := pass(t, "user-1"), pass(t, castUser(heldItem))
		for _, path := range []string{"master.m3u8", "v0/playlist.m3u8", "a0/playlist.m3u8", "s0/playlist.m3u8", "v0/iframes.m3u8",
			"extras/" + heldExtra + "/master.m3u8", "extras/" + heldExtra + "/v0/playlist.m3u8"} {
			target := "/api/play/" + heldItem + "/" + path
			var q, hd *httptest.ResponseRecorder
			for i := 0; i < 2; i++ {
				if i == first {
					q = ask(h, http.MethodGet, target, query, inQuery, carriers[0].with)
				} else {
					hd = ask(h, http.MethodGet, target, query, inHeader, carriers[1].with)
				}
			}
			if q.Code != http.StatusOK || !strings.Contains(q.Body.String(), "stream="+inQuery) || holds(q.Body.String(), inHeader) {
				t.Errorf("%s, the query's request (first %d): %d %q", path, first, q.Code, q.Body)
			}
			if hd.Code != http.StatusOK || holds(hd.Body.String(), inQuery) || holds(hd.Body.String(), inHeader) || strings.Contains(hd.Body.String(), "stream=") {
				t.Errorf("%s, the header's request (first %d): %d %q", path, first, hd.Code, hd.Body)
			}
			// Again, both warm.
			if w := ask(h, http.MethodGet, target, query, inHeader, carriers[1].with); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "stream=") {
				t.Errorf("%s, the header's request again: %d %q", path, w.Code, w.Body)
			}
		}
	}
}

// A pass in "Authorization: Stream <pass>" plays as one in ?stream= does,
// the scheme in any case; a forged, an expired or an empty one is a 401, as
// is a valid ?stream= beside a header pass that does not verify (the header
// is the request's credential); a header pass that verifies is taken over a
// forged ?stream=. The bearer schemes are as before. (#8)
func TestAPassInTheHeaderPlays(t *testing.T) {
	h, _ := heldRouter(t)
	good, expired := pass(t, "user-1"), userToken(t, "user-1", time.Now().Add(-time.Minute))
	target := "/api/play/" + heldItem + "/master.m3u8"
	for _, c := range []struct {
		name, header, query string
		want                int
	}{
		{"the header", "Stream " + good, "", http.StatusOK},
		{"the scheme in lower case", "stream " + good, "", http.StatusOK},
		{"the scheme in upper case", "STREAM " + good, "", http.StatusOK},
		{"a forged pass", "Stream " + forged(good), "", http.StatusUnauthorized},
		{"an expired pass", "Stream " + expired, "", http.StatusUnauthorized},
		{"an empty pass", "Stream ", "", http.StatusUnauthorized},
		{"a forged pass, a valid ?stream=", "Stream " + forged(good), "stream=" + good, http.StatusUnauthorized},
		{"a valid pass, a forged ?stream=", "Stream " + good, "stream=" + forged(good), http.StatusOK},
		{"the pass as a bearer", "Bearer " + good, "", http.StatusUnauthorized},
		{"no scheme", good, "", http.StatusUnauthorized},
		{"?stream= alone", "", "stream=" + good, http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.URL.RawQuery = c.query
		if c.header != "" {
			req.Header.Set("Authorization", c.header)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != c.want || (c.want == http.StatusOK) != strings.Contains(w.Body.String(), "#EXTM3U") {
			t.Errorf("%s: %d %q, want %d", c.name, w.Code, w.Body, c.want)
		}
	}
}

// A route the table does not name refuses a marked pass, also one under
// {itemId} and for its own title, until it is classified; an unmarked pass
// it answers as ever. (#8)
func TestAnUnclassifiedRouteRefusesAMarkedPass(t *testing.T) {
	v, err := auth.New(context.Background(), oidcIssuer(t), "chino-web", true)
	if err != nil {
		t.Fatal(err)
	}
	s, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	v = v.WithStreamSigner(s)
	r := chi.NewRouter()
	r.Group(func(g chi.Router) {
		g.Use(v.Middleware)
		g.Use(heldToItsTitle(r))
		g.Get("/api/play/{itemId}/a-route-added-later", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
		g.Get("/api/play/something-added-later", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	})
	for _, path := range []string{"/api/play/" + heldItem + "/a-route-added-later", "/api/play/something-added-later"} {
		for _, c := range carriers {
			if w := ask(r, http.MethodGet, path, "", pass(t, castUser(heldItem)), c.with); w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != noTitle {
				t.Errorf("%s, %s, a marked pass: %d %q", path, c.name, w.Code, w.Body)
			}
			if w := ask(r, http.MethodGet, path, "", pass(t, "user-1"), c.with); w.Code != http.StatusOK {
				t.Errorf("%s, %s, an unmarked pass: %d %q", path, c.name, w.Code, w.Body)
			}
		}
	}
}

// The gate holds both ids of a title route to the pass's title: the route
// parameter the handlers serve and the id of the route it classified. A
// request whose route context names another title than its path is
// refused, whichever of the two is the other. (#8)
func TestTheGateHoldsBothIdsOfTheTitle(t *testing.T) {
	v, err := auth.New(context.Background(), oidcIssuer(t), "chino-web", true)
	if err != nil {
		t.Fatal(err)
	}
	s, err := auth.NewSigner(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	v = v.WithStreamSigner(s)
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	root := chi.NewRouter()
	root.Get("/api/play/{itemId}/master.m3u8", ok)
	gate := v.Middleware(heldToItsTitle(root)(ok))
	p := pass(t, castUser(heldItem))
	for _, c := range []struct {
		path, routed string
		want         int
	}{
		{heldItem, heldItem, http.StatusOK},
		{heldItem, otherItem, http.StatusForbidden},
		{otherItem, heldItem, http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/play/"+c.path+"/master.m3u8", nil)
		req.Header.Set("Authorization", "Stream "+p)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("itemId", c.routed)
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		w := httptest.NewRecorder()
		gate.ServeHTTP(w, req)
		if w.Code != c.want {
			t.Errorf("the path's id %s, the routed one %s: %d %q, want %d", c.path, c.routed, w.Code, w.Body, c.want)
		}
	}
}

// GET /api/play/{itemId}, the progressive play, is not a route: the router
// lists it nowhere, the table classes no such route, and a request for a
// title's bare path is 404, the title packaged and the pass valid. (#10)
func TestTheBarePlayPathIsNotARoute(t *testing.T) {
	h, _ := heldRouter(t)
	for _, rt := range routesOf(t, h) {
		if rt.pattern == "/api/play/{itemId}" || rt.pattern == "/api/play/{itemId}/" {
			t.Errorf("the router has %s", rt)
		}
	}
	for name := range routeClasses {
		if strings.HasSuffix(name, " /api/play/{itemId}") {
			t.Errorf("routeClasses names %s", name)
		}
	}
	for _, c := range carriers {
		for _, path := range []string{"/api/play/" + heldItem, "/api/play/" + heldItem + "/"} {
			if w := ask(h, http.MethodGet, path, "caps=avc,aac", pass(t, "user-1"), c.with); w.Code != http.StatusNotFound {
				t.Errorf("%s, %s: %d %q, want 404", path, c.name, w.Code, w.Body)
			}
		}
	}
}
