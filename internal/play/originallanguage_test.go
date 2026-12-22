package play

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zaentrum/chino-stream/internal/catalog"
)

// originals lists the names of the audio tracks /play/info marks as in the
// title's original language, and fails on a mark that is not true.
func originals(t *testing.T, tracks []map[string]any) []string {
	t.Helper()
	var out []string
	for _, tr := range tracks {
		mark, ok := tr["original"]
		if !ok {
			continue
		}
		if mark != true {
			t.Errorf("track %v: original %v", tr["name"], mark)
		}
		out = append(out, tr["name"].(string))
	}
	return out
}

// Change 12.C10: every audio track in the title's original language is
// marked, however either side spells the language; a title whose original
// language is not known marks none. For a package's stereo tracks, for a
// client served its 5.1 companions, and for a package transcoded on the fly.
func Test12_C10PlayInfoMarksThePackagesTracksInTheOriginalLanguage(t *testing.T) {
	tracks := []unionTrack{
		{id: "a0", lang: "ger", hlsLang: "de", name: "German", codec: "mp4a.40.2", channels: 2, src: 0, def: true},
		{id: "a1", lang: "eng", hlsLang: "en", name: "English", codec: "mp4a.40.2", channels: 2, src: 1},
		{id: "a2", lang: "en", hlsLang: "en", name: "English · Commentary", title: "Commentary", codec: "mp4a.40.2", channels: 2, src: 2},
		{id: "a3", lang: "und", hlsLang: "und", name: "Unknown", codec: "mp4a.40.2", channels: 2, src: 3},
	}
	surround := []unionTrack{{id: "a4", lang: "eng", hlsLang: "en", name: "English 5.1", codec: "ec-3", channels: 6, src: 1}}
	english := []string{"English", "English · Commentary"}
	cases := []struct {
		name, original, caps, mode string
		want                       []string
	}{
		{"stereo", "eng", "avc,hvc,aac", "packaged", english},
		{"with the 5.1 companions", "eng", "avc,hvc,aac,eac3", "packaged", []string{"English 5.1", "English", "English · Commentary"}},
		{"on the fly from the package", "eng", "avc,aac", "transcode", english},
		{"the other code of a language", "deu", "avc,hvc,aac", "packaged", []string{"German"}},
		{"not known", "", "avc,hvc,aac", "packaged", nil},
		{"not known, on the fly", "", "avc,aac", "transcode", nil},
		{"undetermined", "und", "avc,hvc,aac", "packaged", nil},
		{"a language no track is in", "jpn", "avc,hvc,aac,eac3", "packaged", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ph, dir := unionPackage(t, true, tracks, surround)
			f := newFakeLibrary(t)
			f.setItem(catalog.Playback{ItemID: unionItem, OriginalLanguage: tc.original,
				Package: &catalog.PackageRef{VersionID: filepath.Base(dir), Dir: dir, Record: "package.json"}})
			ph.Packages = f.resolver()
			w := getPlay(ph, "/api/play/"+unionItem+"/info?caps="+tc.caps)
			var info struct {
				Mode  string           `json:"mode"`
				Audio []map[string]any `json:"audio_tracks"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil || w.Code != http.StatusOK {
				t.Fatalf("info: %d %q", w.Code, w.Body)
			}
			if info.Mode != tc.mode || len(info.Audio) < len(tracks) {
				t.Fatalf("mode %q, %d tracks: %v", info.Mode, len(info.Audio), info.Audio)
			}
			if got := originals(t, info.Audio); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("marked %v, want %v", got, tc.want)
			}
		})
	}
}

// Change 12.C10: an original played as it is, or transcoded, has its probed
// tracks marked by their language too; its subtitle tracks never.
func Test12_C10PlayInfoMarksAnOriginalsTracksInTheOriginalLanguage(t *testing.T) {
	const item = "0c100c10-0000-4000-8000-000000000010"
	var streams string
	for i, lang := range []string{"eng", "fre", "chi", "cmn", "yue", "nob", "est"} {
		streams += fmt.Sprintf(`{"index":%d,"codec_type":"audio","codec_name":"aac","channels":2,"tags":{"language":"%s"}},`, i+1, lang)
	}
	probe := `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1280,"height":720},` + streams +
		`{"index":8,"codec_type":"subtitle","codec_name":"subrip","tags":{"language":"fre"}}],
		"format":{"format_name":"matroska,webm","duration":"9.0"}}`
	root, src := mediaFile(t, "film.mkv")
	ffprobe := probeFFprobe(t, probe)
	for original, want := range map[string][]float64{
		"fra": {1}, "zho": {2, 3}, "yue": {4}, "nor": {5}, "est": {6}, "zxx": nil, "": nil,
	} {
		f := newFakeLibrary(t)
		f.setItem(catalog.Playback{ItemID: item, OriginalLanguage: original})
		h := &Handler{Catalog: fakeKatalog(t, src), Packages: f.resolver(), MediaRoot: root, FFprobeBin: ffprobe}
		_, audio, subtitles := infoBody(t, h, item)
		var got []float64
		for _, tr := range audio {
			if tr["original"] == true {
				got = append(got, tr["index"].(float64))
			}
		}
		if len(audio) != 7 || !reflect.DeepEqual(got, want) {
			t.Errorf("original %q: streams %v of %d marked, want %v", original, got, len(audio), want)
		}
		if marked := originals(t, subtitles); marked != nil {
			t.Errorf("original %q: subtitles marked: %v", original, marked)
		}
	}
}
