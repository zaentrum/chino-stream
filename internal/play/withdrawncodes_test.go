package play

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zaentrum/chino-stream/internal/catalog"
)

// told lists each track of /play/info as "<language> <name>".
func told(t *testing.T, tracks []map[string]any) []string {
	t.Helper()
	var out []string
	for i, name := range names(t, tracks) {
		out = append(out, tracks[i]["language"].(string)+" "+name)
	}
	return out
}

// toldMedia lists each rendition of a master as "<TYPE> <LANGUAGE> <NAME>
// <URI>".
func toldMedia(body string) []string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			a := hlsAttributes(line)
			uri, _, _ := strings.Cut(a["URI"], "?")
			out = append(out, a["TYPE"]+" "+a["LANGUAGE"]+" "+a["NAME"]+" "+uri)
		}
	}
	return out
}

// Croatian and Serbian by the codes withdrawn from ISO 639-2 (scr, scc) and
// by the ones in use: told as "hr" and "sr", a script kept, and named - in a
// package's /play/info and in its master, whatever the packager wrote of
// them (the code itself, for a language it had no name for; no name). The
// URIs, the ids and the paths stay the package's.
func TestAPackagesCroatianAndSerbianTracksAreToldByTheCodesInUse(t *testing.T) {
	stereo := []unionTrack{
		{id: "a0", lang: "scr", hlsLang: "scr", name: "scr", codec: "mp4a.40.2", channels: 2, src: 0, def: true},
		{id: "a1", lang: "scc", hlsLang: "scc", name: "scc · Commentary", title: "Commentary", codec: "mp4a.40.2", channels: 2, src: 1},
		{id: "a2", lang: "hrv", hlsLang: "hr", name: "hrv", codec: "mp4a.40.2", channels: 2, src: 2},
		{id: "a3", lang: "srp-Latn", hlsLang: "sr-Latn", name: "", codec: "mp4a.40.2", channels: 2, src: 3},
	}
	_, ph, dir := unionPackage(t, false, stereo, nil)
	edit := func(rel string, change func(string) string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(rel))
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(change(string(b))), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	edit("manifest.json", func(body string) string {
		var m map[string]any
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatal(err)
		}
		sub := func(id, language, name string) map[string]any {
			return map[string]any{"id": id, "language": language, "name": name, "path": "subs/" + id + "." + language + ".vtt",
				"format": "webvtt", "hls": "hls/s" + id[3:]}
		}
		m["subtitles"] = []any{sub("sub0", "scr", "scr"), sub("sub1", "scc", ""), sub("sub2", "hr", "Croatian"), sub("sub3", "sr", "sr (forced)")}
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	})
	edit("hls/master.m3u8", func(body string) string {
		for i, s := range []string{`LANGUAGE="scr",NAME="scr"`, `LANGUAGE="scc",NAME="scc"`, `LANGUAGE="hr",NAME="Croatian"`} {
			body += "#EXT-X-MEDIA:TYPE=SUBTITLES,URI=\"s" + itoa(i) + "/playlist.m3u8\",GROUP-ID=\"subs\"," + s + ",DEFAULT=NO,AUTOSELECT=YES\n"
		}
		return body
	})

	_, audio, subs := infoBody(t, ph, unionItem)
	if got, want := told(t, audio), []string{"hr Croatian", "sr Serbian · Commentary", "hr Croatian (2)", "sr-Latn Serbian (Latin)"}; !reflect.DeepEqual(got, want) {
		t.Errorf("audio %q, want %q", got, want)
	}
	if got, want := told(t, subs), []string{"hr Croatian (2)", "sr Serbian", "hr Croatian", "sr Serbian (forced)"}; !reflect.DeepEqual(got, want) {
		t.Errorf("subtitles %q, want %q", got, want)
	}
	if got := subs[0]["path"]; got != "subs/sub0.scr.vtt" {
		t.Errorf("path %v", got)
	}

	h := &HLSHandler{Packages: ph.Packages}
	w := get(h, "/api/play/"+unionItem+"/master.m3u8?caps=avc,hvc,aac")
	want := []string{
		"AUDIO hr Croatian a0/playlist.m3u8", "AUDIO sr Serbian · Commentary a1/playlist.m3u8",
		"AUDIO hr Croatian (2) a2/playlist.m3u8", "AUDIO sr-Latn  a3/playlist.m3u8",
		"SUBTITLES hr Croatian (2) s0/playlist.m3u8", "SUBTITLES sr Serbian s1/playlist.m3u8",
		"SUBTITLES hr Croatian s2/playlist.m3u8",
	}
	if got := toldMedia(w.Body.String()); w.Code != 200 || !reflect.DeepEqual(got, want) {
		t.Errorf("master: %d\n got %q\nwant %q", w.Code, got, want)
	}
}

// An original's tracks, on the fly: /play/info and the master tell them by
// the codes in use, and the title's original language marks them by either.
func TestASourcesCroatianAndSerbianTracksAreToldByTheCodesInUse(t *testing.T) {
	const item = "5c5c5c5c-0000-4000-8000-00000000005c"
	probe := `{"streams":[{"codec_type":"video","codec_name":"mpeg4","width":640,"height":360},` +
		`{"codec_type":"audio","codec_name":"aac","channels":2,"tags":{"language":"scr"}},` +
		`{"codec_type":"audio","codec_name":"aac","channels":2,"tags":{"language":"scc"}},` +
		`{"codec_type":"audio","codec_name":"aac","channels":2,"tags":{"language":"srp-Latn"}},` +
		`{"codec_type":"subtitle","codec_name":"subrip","tags":{"language":"scr"}},` +
		`{"codec_type":"subtitle","codec_name":"subrip","tags":{"language":"scc"}},` +
		`{"codec_type":"subtitle","codec_name":"subrip","tags":{"language":"hrv"}},` +
		`{"codec_type":"subtitle","codec_name":"subrip","tags":{"language":"sr"}}],` +
		`"format":{"format_name":"matroska,webm","duration":"600.0"}}`
	root, src := mediaFile(t, "film.mkv")
	ffprobe := probeFFprobe(t, probe)
	for original, marked := range map[string][]string{
		"hrv": {"Croatian"}, "scr": {"Croatian"}, "srp": {"Serbian", "Serbian (Latin)"}, "scc": {"Serbian", "Serbian (Latin)"},
	} {
		f := newFakeLibrary(t)
		f.setItem(catalog.Playback{ItemID: item, OriginalLanguage: original})
		h := &Handler{Catalog: fakeKatalog(t, src), Packages: f.resolver(), MediaRoot: root, FFprobeBin: ffprobe}
		_, audio, subs := infoBody(t, h, item)
		if got, want := told(t, audio), []string{"hr Croatian", "sr Serbian", "sr-Latn Serbian (Latin)"}; !reflect.DeepEqual(got, want) {
			t.Errorf("audio %q, want %q", got, want)
		}
		if got, want := told(t, subs), []string{"hr Croatian", "sr Serbian", "hr Croatian", "sr Serbian"}; !reflect.DeepEqual(got, want) {
			t.Errorf("subtitles %q, want %q", got, want)
		}
		if got := originals(t, audio); !reflect.DeepEqual(got, marked) {
			t.Errorf("original %q: marked %q, want %q", original, got, marked)
		}
	}

	h := ownHLS(t, &HLSHandler{Catalog: fakeKatalog(t, src), MediaRoot: root, FFprobeBin: ffprobe})
	w := get(h, "/api/play/"+item+"/master.m3u8?caps=avc,aac")
	want := []string{"AUDIO hr Croatian audio/0/index.m3u8", "AUDIO sr Serbian audio/1/index.m3u8",
		"AUDIO sr-Latn Serbian (Latin) audio/2/index.m3u8"}
	if got := toldMedia(w.Body.String()); w.Code != 200 || !reflect.DeepEqual(got, want) {
		t.Errorf("master: %d\n got %q\nwant %q", w.Code, got, want)
	}
}

// The default the service picks by language: a 5.1 rendition tagged scr,
// which nothing else pairs, is the companion of the Croatian stereo one, and
// takes its place for a native player.
func TestACompanionTaggedByAWithdrawnCodeIsPairedByItsLanguage(t *testing.T) {
	master := "#EXTM3U\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,URI=\"a0/playlist.m3u8\",GROUP-ID=\"audio\",LANGUAGE=\"en\",NAME=\"English\",DEFAULT=NO\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,URI=\"a1/playlist.m3u8\",GROUP-ID=\"audio\",LANGUAGE=\"hr\",NAME=\"Croatian\",DEFAULT=YES\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,URI=\"a2/playlist.m3u8\",GROUP-ID=\"audio-surround\",LANGUAGE=\"scr\",NAME=\"scr 5.1\",DEFAULT=NO\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=7000000,CODECS=\"avc1.640028,mp4a.40.2\",RESOLUTION=1920x1080,AUDIO=\"audio\"\nv0/playlist.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=7500000,CODECS=\"avc1.640028,ec-3\",RESOLUTION=1920x1080,AUDIO=\"audio-surround\"\nv0/playlist.m3u8\n"
	got := servedMedia(serveLadder(toldMaster(master), ParseCaps("avc,aac,eac3"), "", nil).body)
	want := []string{"AUDIO audio-surround a0 NO", "AUDIO audio-surround a2 YES", "AUDIO audio-surround a1 NO"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("renditions %v, want %v", got, want)
	}
}

// A title that says the language again, which the packager keeps beside a
// code it has no name for, goes from the name. A name made so that reads as
// another's is numbered, in /play/info as in the master; the track that was
// named by the codes in use keeps its name.
func TestATitleThatRepeatsTheLanguageGoesFromAPackagesNames(t *testing.T) {
	tracks := []struct{ lang, name, told string }{
		{"scr", "scr · Croatian", "Croatian (2)"},
		{"hrv", "Croatian", "Croatian"},
		{"scc", "scc · Serbian - Commentary", "Serbian · Commentary"},
		{"scc", "scc · Српски (forced)", "Serbian (forced)"},
		{"scr", "scr · Hrvatski · SDH", "Croatian · SDH"},
		// The packager writes a layout before the title.
		{"scr", "scr 5.1 · Croatian", "Croatian 5.1"},
		{"scr", "scr 5.1 · Commentary", "Croatian 5.1 · Commentary"},
		{"scc", "scc 7.1 · Serbian", "Serbian 7.1"},
	}
	var stereo []unionTrack
	var subs []any
	for i, tr := range tracks {
		stereo = append(stereo, unionTrack{id: "a" + itoa(i), lang: tr.lang, hlsLang: tr.lang, name: tr.name,
			codec: "mp4a.40.2", channels: 2, src: i, def: i == 0})
		subs = append(subs, map[string]any{"id": "sub" + itoa(i), "language": tr.lang, "name": tr.name,
			"path": "subs/" + itoa(i) + ".vtt", "format": "webvtt", "hls": "hls/s" + itoa(i)})
	}
	_, ph, dir := unionPackage(t, false, stereo, nil)
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m["subtitles"] = subs
	if b, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	master := filepath.Join(dir, "hls", "master.m3u8")
	if b, err = os.ReadFile(master); err != nil {
		t.Fatal(err)
	}
	for i, tr := range tracks {
		b = append(b, ("#EXT-X-MEDIA:TYPE=SUBTITLES,URI=\"s" + itoa(i) + "/playlist.m3u8\",GROUP-ID=\"subs\",LANGUAGE=\"" +
			tr.lang + "\",NAME=\"" + tr.name + "\",DEFAULT=NO,AUTOSELECT=YES\n")...)
	}
	if err := os.WriteFile(master, b, 0o644); err != nil {
		t.Fatal(err)
	}

	var want, wantMaster []string
	for _, tr := range tracks {
		want = append(want, tr.told)
	}
	_, audio, subtitles := infoBody(t, ph, unionItem)
	if got := names(t, audio); !reflect.DeepEqual(got, want) {
		t.Errorf("audio %q, want %q", got, want)
	}
	if got := names(t, subtitles); !reflect.DeepEqual(got, want) {
		t.Errorf("subtitles %q, want %q", got, want)
	}
	for _, typ := range []string{"AUDIO", "SUBTITLES"} {
		for _, name := range want {
			wantMaster = append(wantMaster, typ+" "+name)
		}
	}
	w := get(&HLSHandler{Packages: ph.Packages}, "/api/play/"+unionItem+"/master.m3u8?caps=avc,hvc,aac")
	var got []string
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			a := hlsAttributes(line)
			got = append(got, a["TYPE"]+" "+a["NAME"])
		}
	}
	if !reflect.DeepEqual(got, wantMaster) {
		t.Errorf("master %q, want %q", got, wantMaster)
	}
}

// On the fly, a title that is the language's own name says nothing more, as
// for the other languages.
func TestACroatianOrSerbianTitleInItsOwnNameSaysNothingMore(t *testing.T) {
	for _, tc := range []struct{ language, title, want string }{
		{"scr", "Hrvatski", "Croatian"}, {"hrv", "Hrvatski", "Croatian"},
		{"scc", "Српски", "Serbian"}, {"srp", "Српски - Commentary", "Serbian · Commentary"},
	} {
		if got := trackDisplayName(tc.language, tc.title); got != tc.want {
			t.Errorf("%s %q: %q, want %q", tc.language, tc.title, got, tc.want)
		}
	}
}
