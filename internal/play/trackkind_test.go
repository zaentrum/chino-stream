package play

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zaentrum/chino-stream/internal/catalog"
)

// kinds says of each audio track of /play/info what it is, and fails on a
// track that does not say both.
func kinds(t *testing.T, tracks []map[string]any) []string {
	t.Helper()
	var out []string
	for _, tr := range tracks {
		commentary, ok := tr["commentary"].(bool)
		described, ok2 := tr["described"].(bool)
		if !ok || !ok2 {
			t.Errorf("track %v: commentary %v, described %v", tr["name"], tr["commentary"], tr["described"])
		}
		kind := "plain"
		switch {
		case commentary && described:
			kind = "both"
		case commentary:
			kind = "commentary"
		case described:
			kind = "described"
		}
		out = append(out, kind)
	}
	return out
}

// Change 11.C56: every audio track of /play/info says whether it is a
// commentary and whether it is described, by the file's flags, as the file or
// its package keeps them, else by its title - played from its file or from
// either kind of package, packaged or on the fly. A subtitle track says
// neither.
func Test11_C56PlayInfoSaysWhichAudioTracksAreCommentariesOrDescribed(t *testing.T) {
	const item = "11c56c56-0000-4000-8000-000000000001"
	tracks := []struct{ title, flag, want string }{
		{"", "", "plain"},
		{"", "comment", "commentary"},
		{"Director's Commentary", "", "commentary"},
		{"", "visual_impaired", "described"},
		{"", "descriptions", "described"},
		{"Audio Description", "", "described"},
		{"No commentary", "", "plain"},
		{"Commentary with audio description", "", "both"},
	}
	var want []string
	for _, a := range tracks {
		want = append(want, a.want)
	}
	check := func(t *testing.T, h *Handler, caps string) {
		t.Helper()
		audio, _ := infoAudio(t, h, item, caps)
		if got := kinds(t, audio); !reflect.DeepEqual(got, want) {
			t.Errorf("tracks are %v, want %v", got, want)
		}
	}
	t.Run("file", func(t *testing.T) {
		var streams []string
		for i, a := range tracks {
			disposition := map[string]int{}
			if a.flag != "" {
				disposition[a.flag] = 1
			}
			b, _ := json.Marshal(map[string]any{"index": i + 1, "codec_type": "audio", "codec_name": "aac", "channels": 2,
				"tags": map[string]string{"language": "eng", "title": a.title}, "disposition": disposition})
			streams = append(streams, string(b))
		}
		root, src := mediaFile(t, "film.mkv")
		ffprobe := probeFFprobe(t, `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1280,"height":720},`+
			strings.Join(streams, ",")+`,{"index":20,"codec_type":"subtitle","codec_name":"subrip","tags":{"language":"eng"}}],
			"format":{"format_name":"matroska,webm","duration":"9.0"}}`)
		f := newFakeLibrary(t)
		f.setItem(catalog.Playback{ItemID: item})
		h := ownPlay(t, &Handler{Catalog: fakeKatalog(t, src), Packages: f.resolver(), MediaRoot: root, FFprobeBin: ffprobe})
		check(t, h, "avc,hvc,aac")
		_, _, subtitles := infoBody(t, h, item)
		for _, s := range subtitles {
			if _, ok := s["commentary"]; ok {
				t.Errorf("a subtitle track says commentary: %v", s)
			}
			if _, ok := s["described"]; ok {
				t.Errorf("a subtitle track says described: %v", s)
			}
		}
	})
	purpose := map[string]string{"comment": "commentary", "visual_impaired": "description", "descriptions": "description"}
	mark := map[string]string{"comment": "commentary", "visual_impaired": "visualImpaired", "descriptions": "visualImpaired"}
	for _, record := range []bool{false, true} {
		for _, caps := range []string{"avc,hvc,aac", "avc,aac"} {
			t.Run(fmt.Sprintf("record=%v/%s", record, caps), func(t *testing.T) {
				var stereo []unionTrack
				for i, a := range tracks {
					u := unionTrack{id: fmt.Sprintf("a%d", i), lang: "eng", hlsLang: "en", name: "Track", title: a.title,
						codec: "mp4a.40.2", channels: 2, src: i, def: i == 0}
					if a.flag != "" && record {
						u.keeps = map[string]any{"purpose": purpose[a.flag], "purposeFrom": "disposition"}
					} else if a.flag != "" {
						u.keeps = map[string]any{mark[a.flag]: true}
					}
					stereo = append(stereo, u)
				}
				_, ph, dir := unionPackage(t, record, stereo, nil)
				ref := &catalog.PackageRef{Dir: dir, Record: "manifest.json"}
				if record {
					ref = &catalog.PackageRef{VersionID: filepath.Base(dir), Dir: dir, Record: "package.json"}
				}
				f := newFakeLibrary(t)
				f.setItem(catalog.Playback{ItemID: item, Package: ref})
				ph.Packages = f.resolver()
				check(t, ph, caps)
			})
		}
	}
}

// Change 11.C56: a client served a package's 5.1 companions, in the union of
// its audio groups or as a second group, is told each track's kind too.
func Test11_C56PlayInfoSaysTheKindOfTracksBesideTheirCompanions(t *testing.T) {
	stereo := []unionTrack{
		{id: "a0", lang: "eng", hlsLang: "en", name: "English · Commentary", codec: "mp4a.40.2", channels: 2, src: 0},
		{id: "a1", lang: "eng", hlsLang: "en", name: "English", codec: "mp4a.40.2", channels: 2, src: 1, def: true},
	}
	surround := []unionTrack{{id: "a2", lang: "eng", hlsLang: "en", name: "English 5.1", codec: "ec-3", channels: 6, src: 1, def: true}}
	for caps, want := range map[string][]string{
		"avc,hvc,aac,eac3":        {"commentary", "plain", "plain"}, // packaged, the union
		"avc,aac,eac3":            {"commentary", "plain", "plain"}, // on the fly, the union
		"avc,hvc,aac,eac3,native": {"commentary", "plain"},          // packaged, two groups
		"avc,aac,eac3,native":     {"commentary", "plain"},          // on the fly, two groups
	} {
		_, ph, dir := unionPackage(t, true, stereo, surround)
		f := newFakeLibrary(t)
		f.setItem(catalog.Playback{ItemID: unionItem,
			Package: &catalog.PackageRef{VersionID: filepath.Base(dir), Dir: dir, Record: "package.json"}})
		ph.Packages = f.resolver()
		audio, _ := infoAudio(t, ph, unionItem, caps)
		// The companion comes before its stereo twin, after the commentary.
		if got := kinds(t, audio); !reflect.DeepEqual(got, want) {
			t.Errorf("caps %s: tracks are %v, want %v", caps, got, want)
		}
	}
}
