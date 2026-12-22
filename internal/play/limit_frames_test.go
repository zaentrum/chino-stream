package play

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zaentrum/chino-stream/internal/catalog"
)

const framesItem = "7d7d7d7d-0000-4000-8000-00000000007d"

// framesPackage serves, for an item with no original, a package of the video
// renditions v0, v1, …: record[n] is the frame the record gives vN, master[n]
// the one the master does, "1280x720", "" for none; a master[n] of "-" leaves
// vN out of the master. state collects what ffmpeg is run with.
func framesPackage(t *testing.T, record, master []string) (h *HLSHandler, state string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), framesItem)
	files := map[string]string{".complete": "done\n"}
	var renditions []string
	m := "#EXTM3U\n"
	for n, frame := range record {
		id := fmt.Sprintf("v%d", n)
		w, hgt := 0, 0
		if frame != "" {
			w, hgt = parseResolution(frame)
		}
		renditions = append(renditions, fmt.Sprintf(`{"id":%q,"dir":"hls/%s","codec":"avc1.640028","width":%d,"height":%d}`,
			id, id, w, hgt))
		files["hls/"+id+"/playlist.m3u8"] = "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n" +
			"#EXTINF:10.0,\nseg-00001.m4s\n#EXTINF:10.0,\nseg-00002.m4s\n#EXT-X-ENDLIST\n"
		for _, f := range []string{"init.mp4", "seg-00001.m4s", "seg-00002.m4s"} {
			files["hls/"+id+"/"+f] = "x"
		}
		if master[n] == "-" {
			continue
		}
		res := ""
		if master[n] != "" {
			res = ",RESOLUTION=" + master[n]
		}
		m += `#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS="avc1.640028"` + res + "\n" + id + "/playlist.m3u8\n"
	}
	files["manifest.json"] = `{"version":2,"itemId":"` + framesItem + `","durationMs":20000,"renditions":{"video":[` +
		strings.Join(renditions, ",") + `],"audio":[]}}`
	files["hls/master.m3u8"] = m
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	inPlaceWarms(t)
	captureLog(t)
	usePackages(t, t.TempDir())
	f := newFakeLibrary(t)
	f.setItem(catalog.Playback{ItemID: framesItem, Package: &catalog.PackageRef{Dir: dir, Record: "manifest.json"}})
	state = t.TempDir()
	h = &HLSHandler{Catalog: noAsset(t), Packages: f.resolver(), CacheDir: t.TempDir(),
		FFmpegBin: windowFFmpeg(t, state, 0, 10, ""), TranscodePreset: "veryfast"}
	quiesce(t, h)
	return h, state
}

func framesURL(route string) string { return "/api/play/" + framesItem + "/" + route }

// What a limited request's master offers plays, whichever of the package's
// record and its master say the frames: each rendition is decided once, and
// where the master would have none left the title plays on the fly.
// (highest quality)
func TestWhatALimitedMasterOffersPlays(t *testing.T) {
	const fhd, hd = "1920x1080", "1280x720"
	for _, tc := range []struct {
		name           string
		record, master []string
		want           []string // the renditions the master lists
	}{
		{"a master without sizes", []string{fhd, hd}, []string{"", ""}, []string{"v1"}},
		{"a record without sizes", []string{"", ""}, []string{fhd, hd}, []string{"v1"}},
		{"nothing left in the master", []string{fhd, hd}, []string{fhd, "-"}, []string{"high"}},
		{"a record without sizes, all over", []string{""}, []string{fhd}, []string{"high"}},
		{"the two disagree", []string{hd, hd}, []string{fhd, hd}, []string{"v1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := framesPackage(t, tc.record, tc.master)
			w := get(h, framesURL("master.m3u8?max_height=720"))
			var listed []string
			for _, v := range parseMaster(w.Body.String()).variants {
				listed = append(listed, v.rung)
				uri := strings.TrimSpace(parseMaster(w.Body.String()).lines[v.uri])
				if got := get(h, framesURL(uri)); got.Code != 200 {
					t.Errorf("the master offers %s, which answers %d", uri, got.Code)
				}
			}
			if w.Code != 200 || !slices.Equal(listed, tc.want) {
				t.Errorf("master held to 720: %d, lists %v, want %v\n%s", w.Code, listed, tc.want, w.Body)
			}
		})
	}
}

// A package whose record gives no size is encoded on the fly at the size its
// master gives, within the limit. (highest quality)
func TestARecordWithoutSizesEncodesByItsMaster(t *testing.T) {
	h, state := framesPackage(t, []string{""}, []string{"3840x2160"})
	for _, route := range []string{"high/init.mp4", "high/0.m4s"} {
		if code := get(h, framesURL(route+"?caps=hvc&max_height=720")).Code; code != 200 {
			t.Errorf("%s held to 720: %d", route, code)
		}
	}
	waitProductions(t, h)
	args, _ := os.ReadFile(filepath.Join(state, "args"))
	if !strings.Contains(string(args), "scale=1280:720,") {
		t.Errorf("held to 720, encoded without scale=1280:720:\n%s", args)
	}
}

// What was made of such a package for a request with no limit, unscaled, is
// not served to a limited one whose decoder ceiling names the same height.
// (highest quality)
func TestAnUnsizedTranscodeIsNotALimitedRequests(t *testing.T) {
	h, state := framesPackage(t, []string{""}, []string{"3840x2160"})
	args := filepath.Join(state, "args")
	if code := get(h, framesURL("high/0.m4s?caps=hvc:1080")).Code; code != 200 {
		t.Fatalf("no limit: %d", code)
	}
	waitProductions(t, h)
	before, _ := os.ReadFile(args)
	if strings.Contains(string(before), "scale=1920:1080,") {
		t.Fatalf("no limit, scaled by the master's size:\n%s", before)
	}
	if code := get(h, framesURL("high/0.m4s?caps=hvc:1080&max_height=1080")).Code; code != 200 {
		t.Fatalf("held to 1080: %d", code)
	}
	waitProductions(t, h)
	after, _ := os.ReadFile(args)
	if !strings.Contains(string(after), "scale=1920:1080,") {
		t.Errorf("held to 1080, served what was made with no limit:\n%s", after)
	}
}

// With the size in neither, a limited request is offered nothing: its master
// is 403, as every rendition of it would be. Without a limit it is served.
// (highest quality)
func TestAPackageOfNoKnownSizeIsNotOfferedToALimitedRequest(t *testing.T) {
	h, _ := framesPackage(t, []string{""}, []string{""})
	if w := get(h, framesURL("master.m3u8?max_height=2160")); w.Code != 403 {
		t.Errorf("master held to 2160: %d\n%s", w.Code, w.Body)
	}
	if w := get(h, framesURL("master.m3u8")); w.Code != 200 || !strings.Contains(w.Body.String(), "v0/") {
		t.Errorf("master with no limit: %d\n%s", w.Code, w.Body)
	}
}
