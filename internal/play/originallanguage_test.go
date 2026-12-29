package play

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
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

// Change 12.C10: every plain audio track in the title's original language is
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
	english := []string{"English"}
	cases := []struct {
		name, original, caps, mode string
		want                       []string
	}{
		{"stereo", "eng", "avc,hvc,aac", "packaged", english},
		{"with the 5.1 companions", "eng", "avc,hvc,aac,eac3", "packaged", []string{"English 5.1", "English"}},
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

// asideTrack is one audio track of a title as its file has it: its title, its
// disposition flag (ffprobe's name of it, "" for none) and whether it is the
// default.
type asideTrack struct {
	lang, title, flag string
	def               bool
}

// Change 12.C10: where the title has a plain track in its original language,
// only plain ones are marked; a commentary or a described track only where
// there is no other. A track is one by the file's flags as the file or its
// package keeps them, else by its title or name - and the answer is the same
// for the title played from its file and from either kind of package.
func Test12_C10PlayInfoMarksACommentaryOrDescribedTrackOnlyWhereThereIsNoOther(t *testing.T) {
	const item = "0c100c10-0000-4000-8000-000000000024"
	dub := asideTrack{lang: "ger", def: true}
	plain := asideTrack{lang: "eng"}
	cases := []struct {
		name   string
		tracks []asideTrack
		want   []int // places of the marked tracks
	}{
		{"commentary by its flag", []asideTrack{dub, {lang: "eng", flag: "comment"}, plain}, []int{2}},
		{"commentary by its title", []asideTrack{dub, {lang: "eng", title: "Director's Commentary"}, plain}, []int{2}},
		{"described, visual_impaired", []asideTrack{dub, {lang: "eng", flag: "visual_impaired"}, plain}, []int{2}},
		{"described, descriptions", []asideTrack{dub, {lang: "eng", flag: "descriptions"}, plain}, []int{2}},
		{"described by its title", []asideTrack{dub, {lang: "eng", title: "Audio Description"}, plain}, []int{2}},
		{"a title that names a format too", []asideTrack{dub, {lang: "eng", title: "Commentary AC3 2.0"}, plain}, []int{2}},
		{"the only one is described", []asideTrack{dub, {lang: "eng", flag: "visual_impaired"}}, []int{1}},
		{"only a commentary and a described one", []asideTrack{dub, {lang: "eng", flag: "comment"}, {lang: "eng", title: "Audio description"}}, []int{1, 2}},
		{"no commentary", []asideTrack{dub, {lang: "eng", title: "No commentary"}, plain}, []int{1, 2}},
	}
	// What a record says a track is for, and what a manifest marks, of a flag.
	purpose := map[string]string{"comment": "commentary", "visual_impaired": "description", "descriptions": "description"}
	mark := map[string]string{"comment": "commentary", "visual_impaired": "visualImpaired", "descriptions": "visualImpaired"}

	marked := func(t *testing.T, h *Handler, caps string, n int) []int {
		t.Helper()
		w := getPlay(h, "/api/play/"+item+"/info?caps="+caps)
		var info struct {
			Audio []map[string]any `json:"audio_tracks"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil || w.Code != http.StatusOK || len(info.Audio) != n {
			t.Fatalf("info: %d %q", w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), `"aside"`) {
			t.Errorf("the answer keeps what it was made with: %s", w.Body)
		}
		var got []int
		for i, tr := range info.Audio {
			if tr["original"] == true {
				got = append(got, i)
			}
		}
		return got
	}
	for _, tc := range cases {
		t.Run(tc.name+"/file", func(t *testing.T) {
			var streams []string
			for i, a := range tc.tracks {
				disposition := map[string]int{}
				if a.def {
					disposition["default"] = 1
				}
				if a.flag != "" {
					disposition[a.flag] = 1
				}
				b, _ := json.Marshal(map[string]any{"index": i + 1, "codec_type": "audio", "codec_name": "aac", "channels": 2,
					"tags": map[string]string{"language": a.lang, "title": a.title}, "disposition": disposition})
				streams = append(streams, string(b))
			}
			root, src := mediaFile(t, "film.mkv")
			ffprobe := probeFFprobe(t, `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1280,"height":720},`+
				strings.Join(streams, ",")+`],"format":{"format_name":"matroska,webm","duration":"9.0"}}`)
			f := newFakeLibrary(t)
			f.setItem(catalog.Playback{ItemID: item, OriginalLanguage: "eng"})
			h := ownPlay(t, &Handler{Catalog: fakeKatalog(t, src), Packages: f.resolver(), MediaRoot: root, FFprobeBin: ffprobe})
			if got := marked(t, h, "avc,hvc,aac", len(tc.tracks)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("marked %v, want %v", got, tc.want)
			}
		})
		for _, record := range []bool{false, true} {
			// The package's stereo tracks as they are listed packaged, and
			// as they are transcoded on the fly from it.
			for _, caps := range []string{"avc,hvc,aac", "avc,aac"} {
				t.Run(fmt.Sprintf("%s/record=%v/%s", tc.name, record, caps), func(t *testing.T) {
					var tracks []unionTrack
					for i, a := range tc.tracks {
						u := unionTrack{id: fmt.Sprintf("a%d", i), lang: a.lang, hlsLang: a.lang, name: "Track", title: a.title,
							codec: "mp4a.40.2", channels: 2, src: i, def: a.def}
						if a.flag != "" && record {
							u.keeps = map[string]any{"purpose": purpose[a.flag], "purposeFrom": "disposition"}
						} else if a.flag != "" {
							u.keeps = map[string]any{mark[a.flag]: true}
						}
						tracks = append(tracks, u)
					}
					_, ph, dir := unionPackage(t, record, tracks, nil)
					f := newFakeLibrary(t)
					ref := &catalog.PackageRef{Dir: dir, Record: "manifest.json"}
					if record {
						ref = &catalog.PackageRef{VersionID: filepath.Base(dir), Dir: dir, Record: "package.json"}
					}
					f.setItem(catalog.Playback{ItemID: item, OriginalLanguage: "eng", Package: ref})
					ph.Packages = f.resolver()
					if got := marked(t, ph, caps, len(tracks)); !reflect.DeepEqual(got, tc.want) {
						t.Errorf("marked %v, want %v", got, tc.want)
					}
				})
			}
		}
	}
}

// Change 12.C10: a client served a package's 5.1 companions, in the union of
// its audio groups or as a second group, is told the same of them: a
// commentary's name alone says what it is, on the fly too.
func Test12_C10PlayInfoLeavesACommentaryUnmarkedBesideItsCompanions(t *testing.T) {
	stereo := []unionTrack{
		{id: "a0", lang: "eng", hlsLang: "en", name: "English · Commentary", codec: "mp4a.40.2", channels: 2, src: 0},
		{id: "a1", lang: "eng", hlsLang: "en", name: "English", codec: "mp4a.40.2", channels: 2, src: 1, def: true},
	}
	surround := []unionTrack{{id: "a2", lang: "eng", hlsLang: "en", name: "English 5.1", codec: "ec-3", channels: 6, src: 1, def: true}}
	for caps, want := range map[string][]string{
		"avc,hvc,aac,eac3": {"English 5.1", "English"}, // packaged, the union
		// On the fly a track is named by its title, which says nothing here:
		// the second "English" is the plain one.
		"avc,aac,eac3":            {"English 5.1", "English (2)"}, // on the fly, the union
		"avc,hvc,aac,eac3,native": {"English"},                    // packaged, two groups
		"avc,aac,eac3,native":     {"English (2)"},                // on the fly, two groups
	} {
		_, ph, dir := unionPackage(t, true, stereo, surround)
		f := newFakeLibrary(t)
		f.setItem(catalog.Playback{ItemID: unionItem, OriginalLanguage: "eng",
			Package: &catalog.PackageRef{VersionID: filepath.Base(dir), Dir: dir, Record: "package.json"}})
		ph.Packages = f.resolver()
		tracks, _ := infoAudio(t, ph, unionItem, caps)
		if got := originals(t, tracks); !reflect.DeepEqual(got, want) {
			t.Errorf("caps %s: marked %v, want %v", caps, got, want)
		}
	}
}
