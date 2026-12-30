package play

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/zaentrum/chino-stream/internal/catalog"
)

// sameFolders checks /play/info's answer against the master served for the
// same caps: the audio tracks' "rendition" are want ("" where a track says
// none), and each is a folder the master's first audio group - the one a
// client's list is of - names a URI of, under the track's own name.
func sameFolders(t *testing.T, kind string, master, info *httptest.ResponseRecorder, want ...string) {
	t.Helper()
	t.Logf("answer|%s|%s", kind, strings.TrimSpace(info.Body.String()))
	if master.Code != 200 || info.Code != 200 {
		t.Fatalf("%s: master %d %q, info %d %q", kind, master.Code, master.Body, info.Code, info.Body)
	}
	var answer struct {
		Audio []map[string]any `json:"audio_tracks"`
	}
	if err := json.Unmarshal(info.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	media, variants := copyMaster(master.Body.String())
	listed := map[string]string{} // a folder of the first group → its NAME
	for _, m := range media {
		if len(variants) > 0 && m["TYPE"] == "AUDIO" && m["GROUP-ID"] == variants[0]["AUDIO"] {
			listed[path.Dir(strings.SplitN(m["URI"], "?", 2)[0])] = m["NAME"]
		}
	}
	got := []string{}
	for _, tr := range answer.Audio {
		folder, _ := tr["rendition"].(string)
		got = append(got, folder)
		if name, ok := listed[folder]; folder != "" && (!ok || name != tr["name"]) {
			t.Errorf("%s: %q is %q; the master's first group has %v:\n%s", kind, folder, tr["name"], listed, master.Body)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: rendition %q, want %q\n%s", kind, got, want, master.Body)
	}
}

// Whatever kind of title and client: every folder /play/info says of an audio
// track is one the master for the same caps lists it in.
func TestPlayInfoSaysTheFoldersTheMasterNames(t *testing.T) {
	captureLog(t)
	inPlaceWarms(t)
	// title checks the item of h and ph for caps (and any further query).
	title := func(t *testing.T, h *HLSHandler, ph *Handler, item, kind, query string, want ...string) {
		t.Helper()
		sameFolders(t, kind+" "+query, get(h, "/api/play/"+item+"/master.m3u8?"+query),
			getPlay(ph, "/api/play/"+item+"/info?"+query), want...)
	}

	t.Run("a package with 5.1 companions", func(t *testing.T) {
		for _, record := range []bool{false, true} {
			h, ph, _ := unionPackage(t, record, commentaryFirst.stereo, commentaryFirst.surround)
			kind := "companions record=" + strconv.FormatBool(record)
			check := func(caps string, want ...string) {
				t.Helper()
				title(t, h, ph, unionItem, kind, "caps="+caps, want...)
			}
			// Packaged.
			check("avc,hvc,aac,eac3", "a0", "a2", "a1")
			check("avc,hvc,aac", "a0", "a1")
			check("avc,hvc,aac,eac3,native", "a0", "a1")
			check("avc,hvc,aac,native", "a0", "a1")
			// On the fly, from the package's files.
			check("avc,aac,eac3", "audio/0", "a2", "audio/1")
			check("avc,aac", "audio/0", "audio/1")
			check("avc,aac,eac3,native", "audio/0", "audio/1")
			waitProductions(t, h)
		}
	})

	t.Run("a package with stereo only", func(t *testing.T) {
		for _, record := range []bool{false, true} {
			h, ph, _ := unionPackage(t, record, commentaryFirst.stereo, nil)
			kind := "stereo record=" + strconv.FormatBool(record)
			for _, caps := range []string{"avc,hvc,aac,eac3", "avc,hvc,aac", "avc,hvc,aac,eac3,native"} {
				title(t, h, ph, unionItem, kind, "caps="+caps, "a0", "a1")
			}
			for _, caps := range []string{"avc,aac,eac3", "avc,aac", "avc,aac,eac3,native"} {
				title(t, h, ph, unionItem, kind, "caps="+caps, "audio/0", "audio/1")
			}
			waitProductions(t, h)
		}
	})

	// The package's master is served though its record can't be read, and
	// /play/info then tells the original: no folder of that is said.
	t.Run("a package whose record can't be read", func(t *testing.T) {
		h, ph, dir := unionPackage(t, false, commentaryFirst.stereo, nil)
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{"), 0o644); err != nil {
			t.Fatal(err)
		}
		root, file := mediaFile(t, "film.mkv")
		ph.Catalog, ph.MediaRoot, ph.FFprobeBin = fakeKatalog(t, file), root, fakeBin(t, "ffprobe", "echo '"+audioOnly+"'")
		ph.HLS.FFprobeBin = ph.FFprobeBin
		title(t, h, ph, unionItem, "unreadable record", "caps=avc,hvc,aac", "")
	})

	t.Run("an original", func(t *testing.T) {
		ffmpeg, ffprobe := realFFmpeg(t)
		root, file := copyFilm(t, ffmpeg, 7) // 5.1 E-AC-3 and stereo AAC
		h := copyHandler(t, root, file, windowFFmpeg(t, t.TempDir(), 99, 0, "no ffmpeg here"), ffprobe)
		ph := ownPlay(t, &Handler{Catalog: h.Catalog, MediaRoot: root, FFprobeBin: ffprobe, HLS: h})
		check := func(kind, query string, want ...string) {
			t.Helper()
			title(t, h, ph, "i1", kind, query, want...)
		}
		// Stream copy: both tracks copied; the 5.1 one converted to stereo;
		// converted to 5.1 with a stereo conversion beside it.
		check("copy", "caps=avc,hvc,aac,eac3", "audiocopy0", "audiocopy1")
		check("copy native", "caps=avc,hvc,aac,eac3,native", "audio/0", "audiocopy1")
		check("copy converting", "caps=avc,hvc,aac", "audio/0", "audiocopy1")
		check("copy converting 5.1", "caps=avc,hvc,aac,aacmc", "audio/0", "audiocopy1")
		check("copy converting 5.1 native", "caps=avc,hvc,aac,aacmc,native", "audio/0", "audiocopy1")
		// Transcoded.
		check("transcoded", "caps=avc,hvc,aac,eac3&q=low", "audio/0", "audio/1")
		check("transcoded", "caps=avc,aac", "audio/0", "audio/1")
		waitProductions(t, h)
	})

	// The muxed copy's master names no audio: nor does /play/info.
	t.Run("a muxed copy", func(t *testing.T) {
		ffmpeg, ffprobe := realFFmpeg(t)
		root := t.TempDir()
		file := filepath.Join(root, "film.mp4")
		run(t, ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=3",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=3",
			"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2", "-y", file)
		h := copyHandler(t, root, file, windowFFmpeg(t, t.TempDir(), 99, 0, "no ffmpeg here"), ffprobe)
		ph := ownPlay(t, &Handler{Catalog: h.Catalog, MediaRoot: root, FFprobeBin: ffprobe, HLS: h})
		info := getPlay(ph, "/api/play/i1/info?caps=avc,aac")
		if !strings.Contains(info.Body.String(), `"mode":"passthrough"`) {
			t.Fatalf("not a muxed copy: %s", info.Body)
		}
		title(t, h, ph, "i1", "muxed copy", "caps=avc,aac", "")
	})

	// An extra's answer is as it was: no folder for its stereo tracks.
	t.Run("an extra", func(t *testing.T) {
		usePackages(t, t.TempDir())
		const extra = "7a11e700-0000-4000-8000-00000000009d"
		dir := filepath.Join(t.TempDir(), "movies", unionItem[:2], unionItem, "extras", extra)
		writeUnionPackage(t, dir, true, commentaryFirst.stereo, commentaryFirst.surround)
		f := newFakeLibrary(t)
		f.setExtra(catalog.ExtraPlayback{ExtraID: extra, ItemID: unionItem, Dir: dir, Record: "package.json"})
		h := ownHLS(t, &HLSHandler{Catalog: noAsset(t), Packages: f.resolver(), FFmpegBin: windowFFmpeg(t, t.TempDir(), 0, 4, ""),
			CacheDir: t.TempDir(), TranscodePreset: "veryfast"})
		for _, caps := range []string{"avc,hvc,aac", "avc,aac"} {
			url := extraURL(unionItem, extra, "")
			sameFolders(t, "extra "+caps, get(h, url+"master.m3u8?caps="+caps), get(h, url+"info?caps="+caps), "", "")
		}
		waitProductions(t, h)
	})
}
