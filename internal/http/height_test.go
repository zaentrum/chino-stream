package http

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// passOf mints a pass for the user part user, as chino-api signs one.
func passOf(t *testing.T, user string) string {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString([]byte(user + "|" + strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// A pass with a height mark, used at this service directly: nothing in the
// address says the limit, and it holds all the same. Passes share the cache
// of a playlist, so the unlimited master, cached first, is not what a limited
// pass gets, nor the other way round. (highest quality)
func TestAMarkedPassIsHeldAtThisServiceItself(t *testing.T) {
	const item = "5ab5ab00-0000-4000-8000-000000000006"
	root := t.TempDir()
	dir := filepath.Join(root, "movies", item[:2], item)
	for name, body := range map[string]string{
		".complete": "done\n",
		"manifest.json": `{"version":2,"itemId":"` + item + `","renditions":{"video":[` +
			`{"id":"v0","dir":"hls/v0","codec":"avc1.640028","width":1920,"height":1080},` +
			`{"id":"v1","dir":"hls/v1","codec":"avc1.64001f","width":1280,"height":720}],"audio":[]}}`,
		"hls/master.m3u8": "#EXTM3U\n" +
			`#EXT-X-STREAM-INF:BANDWIDTH=7000000,CODECS="avc1.640028",RESOLUTION=1920x1080` + "\nv0/playlist.m3u8\n" +
			`#EXT-X-STREAM-INF:BANDWIDTH=1500000,CODECS="avc1.64001f",RESOLUTION=1280x720` + "\nv1/playlist.m3u8\n",
		"hls/v0/playlist.m3u8": "#EXTM3U\n#EXT-X-ENDLIST\n",
		"hls/v1/playlist.m3u8": "#EXTM3U\n#EXT-X-ENDLIST\n",
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	h, err := NewRouter(Deps{
		Catalog:    katalogAPI(t, item, dir),
		OIDCIssuer: oidcIssuer(t), OIDCAudience: "chino-web", AuthEnabled: true,
		StreamSigningKey: signingKey, FFmpegBin: "ffmpeg", FFprobeBin: "ffprobe", HLSCacheDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(path, query, authorization string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/play/"+item+path+query, nil)
		if authorization != "" {
			r.Header.Set("Authorization", authorization)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	plain, marked := passOf(t, "user-1"), passOf(t, "user-1;max_height=720")
	for _, order := range [][]string{{plain, marked, plain}, {marked, plain, marked}} {
		for _, pass := range order {
			for how, w := range map[string]*httptest.ResponseRecorder{
				"?stream=": ask("/master.m3u8", "?caps=avc&stream="+pass, ""),
				"header":   ask("/master.m3u8", "?caps=avc", "Stream "+pass),
			} {
				taller := strings.Contains(w.Body.String(), "v0/playlist.m3u8")
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "v1/playlist.m3u8") || taller != (pass == plain) {
					t.Errorf("%s, marked %v: %d, the 1080p rung listed %v\n%s", how, pass == marked, w.Code, taller, w.Body)
				}
			}
			want := http.StatusOK
			if pass == marked {
				want = http.StatusForbidden
			}
			for how, code := range map[string]int{
				"?stream=": ask("/v0/playlist.m3u8", "?stream="+pass, "").Code,
				"header":   ask("/v0/playlist.m3u8", "", "Stream "+pass).Code,
			} {
				if code != want {
					t.Errorf("the 1080p rung by its address, %s, marked %v: %d", how, pass == marked, code)
				}
			}
		}
	}
}
