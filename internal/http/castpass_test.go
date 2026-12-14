package http

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// recordedCastPass is a cast session's pass as chino-api mints it (MintCast)
// for the session 7 of sender-1, a person of the library films capped at
// 12, held to recordedCastTitle, signed with the tests' key (signingKey,
// the bytes "0123456789abcdef" twice: no key of any installation) and
// running out at 2100-01-01. Its twin is chino-api's recordedCastPass, in
// internal/http/cast_mark_test.go (TestACastSessionsPassIsTheRecordedOne),
// which checks that chino-api still mints these bytes: when either side
// changes the pass, the mark, the scheme or what the pass opens, one of the
// two tests fails. Every id in it is made up for the tests.
const recordedCastPass = "c2VuZGVyLTE7Y2FzdD03O2l0ZW09MGYwMDAwMDAtMDAwMC00MDAwLTgwMDAtMDAwMDAwMDAwMDAxO2xpYnJhcmllcz1maWxtczttYXhfcmF0aW5nPTEyfDQxMDI0NDQ4MDA." +
	"Ez93duixdTaqNvsvFL1ETC3IETgnWo4WCneEi1PARdI"

const (
	// recordedCastTitle is the title recordedCastPass is held to, and
	// recordedOtherTitle another, as chino-api's tests name them (castFilm,
	// castOther).
	recordedCastTitle  = "0f000000-0000-4000-8000-000000000001"
	recordedOtherTitle = "0f000000-0000-4000-8000-000000000002"
	// recordedCastUser is recordedCastPass's user part and expiry.
	recordedCastUser = "sender-1;cast=7;item=" + recordedCastTitle + ";libraries=films;max_rating=12|4102444800"
)

// The recorded cast pass, as chino-api sends it (Authorization: Stream),
// opens its title on this service's real router and nothing else: 200 for a
// rendition of its title, 403 for another title and for its own id
// upper-cased, 403 on the routes of no title. The pass is the test data it
// says it is: the tests' key and the made-up ids. (#8)
func TestTheRecordedCastPassOpensItsTitleAlone(t *testing.T) {
	key, _ := base64.StdEncoding.DecodeString(signingKey)
	payload, err := base64.RawURLEncoding.DecodeString(recordedCastPass[:strings.IndexByte(recordedCastPass, '.')])
	if string(key) != "0123456789abcdef0123456789abcdef" || err != nil || string(payload) != recordedCastUser {
		t.Fatalf("the recorded pass is not the test data it was: key %q, user part %q %v", key, payload, err)
	}

	root := t.TempDir()
	dir := filepath.Join(root, "movies", recordedCastTitle[:2], recordedCastTitle)
	for name, body := range map[string]string{
		".complete":            "done\n",
		"manifest.json":        `{"version":2,"itemId":"` + recordedCastTitle + `","renditions":{"video":[],"audio":[]}}`,
		"hls/v0/playlist.m3u8": "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.000,\nseg-00001.m4s\n#EXT-X-ENDLIST\n",
		"hls/v0/init.mp4":      "init",
		"hls/v0/seg-00001.m4s": "moof",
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
		Catalog:    katalogAPI(t, recordedCastTitle, dir),
		OIDCIssuer: oidcIssuer(t), OIDCAudience: "chino-web", AuthEnabled: true,
		StreamSigningKey: signingKey, FFmpegBin: "ffmpeg", FFprobeBin: "ffprobe", HLSCacheDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	header := carriers[1].with
	for path, want := range map[string]int{
		"/api/play/" + recordedCastTitle + "/v0/playlist.m3u8":                  http.StatusOK,
		"/api/play/" + recordedCastTitle + "/v0/seg-00001.m4s":                  http.StatusOK,
		"/api/play/" + recordedOtherTitle + "/v0/playlist.m3u8":                 http.StatusForbidden,
		"/api/play/" + strings.ToUpper(recordedCastTitle) + "/v0/playlist.m3u8": http.StatusForbidden,
		"/api/play/zap-feed":     http.StatusForbidden,
		"/api/play/packaged-ids": http.StatusForbidden,
	} {
		if w := ask(h, http.MethodGet, path, "caps=avc,aac", recordedCastPass, header); w.Code != want {
			t.Errorf("%s: %d %q, want %d", path, w.Code, w.Body, want)
		}
	}
}
