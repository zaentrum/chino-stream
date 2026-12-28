package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zaentrum/chino-stream/internal/names"
)

// The client asks for names on every request. An answer whose header says it
// gives them has each made a path by the client's table; an answer without the
// header is used as it is, whatever it holds.
func TestAnAnswersHeaderSaysWhetherItGivesNames(t *testing.T) {
	answers := map[string]string{
		"/api/v1/items/i/asset":     `{"path":"media:/a.mkv"}`,
		"/api/v1/subtitles/s/asset": `{"path":"fast:/a.vtt","styledPath":"/srv/a.ass"}`,
		"/api/v1/fonts/f/asset":     `{"path":"archive:/a.ttf"}`,
		"/api/v1/items/i/playback":  `{"package":{"dir":"media:/p"},"previous":[{"dir":"fast:/q"},{"dir":"movies/r"}],"original":{"path":"media:/o.mkv"}}`,
		"/api/v1/extras/x/playback": `{"dir":"fast:/x"}`,
	}
	header := ""
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Zaentrum-File-Names") == "1" {
			asked++
		}
		if header != "" {
			w.Header().Set("Zaentrum-File-Names", header)
		}
		_, _ = w.Write([]byte(answers[r.URL.Path]))
	}))
	defer srv.Close()
	table, err := names.NewTable(map[string]string{"media": "/srv/a", "fast": "/srv/b"})
	if err != nil {
		t.Fatal(err)
	}
	c := New(srv.URL)
	c.SetVolumes(table)
	ctx := context.Background()

	all := func() []string {
		t.Helper()
		asset, err1 := c.PrimaryAsset(ctx, "i", "")
		sub, err2 := c.SubtitleAssetByID(ctx, "s", "")
		font, err3 := c.FontAssetByID(ctx, "f", "")
		pb, err4 := c.Playback(ctx, "i")
		x, err5 := c.ExtraPlayback(ctx, "x")
		for _, err := range []error{err1, err2, err3, err4, err5} {
			if err != nil {
				t.Fatal(err)
			}
		}
		out := []string{}
		for _, f := range []struct {
			path string
			file File
		}{
			{asset.Path, asset.File}, {sub.Path, sub.File}, {sub.StyledPath, sub.StyledFile}, {font.Path, font.File},
			{pb.Package.Dir, pb.Package.File}, {pb.Previous[0].Dir, pb.Previous[0].File},
			{pb.Previous[1].Dir, pb.Previous[1].File}, {pb.Original.Path, pb.Original.File}, {x.Dir, x.File},
		} {
			said := f.path
			if f.file.Named() {
				said += " from " + f.file.Name
			}
			if f.file.Fault != nil {
				said += " (" + f.file.Fault.Error() + ")"
			}
			out = append(out, said)
		}
		return out
	}

	want := []string{"media:/a.mkv", "fast:/a.vtt", "/srv/a.ass", "archive:/a.ttf", "media:/p", "fast:/q", "movies/r", "media:/o.mkv", "fast:/x"}
	if got := all(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("without the header:\n%s", strings.Join(got, "\n"))
	}
	header = "1"
	want = []string{
		"/srv/a/a.mkv from media:/a.mkv", "/srv/b/a.vtt from fast:/a.vtt", "/srv/a.ass",
		"archive:/a.ttf from archive:/a.ttf (not-mounted: archive)", "/srv/a/p from media:/p",
		"/srv/b/q from fast:/q", "movies/r from movies/r (malformed)", "/srv/a/o.mkv from media:/o.mkv",
		"/srv/b/x from fast:/x",
	}
	if got := all(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("with the header:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if asked != 10 {
		t.Errorf("%d of 10 requests asked for names", asked)
	}
}

// An error is answered on to players: that of an answer that has to do with
// names says the status alone.
func TestAnErrorAboutNamesHoldsNoBody(t *testing.T) {
	body, header := "", ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if header != "" {
			w.Header().Set("Zaentrum-File-Names", header)
		}
		http.Error(w, body, http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := New(srv.URL)
	for _, tc := range []struct {
		body, header string
		relayed      bool
	}{
		{body: "boom", relayed: true},
		{body: `{"error":"NO_VOLUME","at":"x"}`},
		{body: "about a file", header: "1"},
	} {
		body, header = tc.body, tc.header
		_, asset := c.PrimaryAsset(context.Background(), "i", "")
		_, sub := c.SubtitleAssetByID(context.Background(), "s", "")
		for _, err := range []error{asset, sub} {
			if err == nil || strings.Contains(err.Error(), tc.body) != tc.relayed || !strings.Contains(err.Error(), ": 500") {
				t.Errorf("%q with header %q: %v", tc.body, tc.header, err)
			}
		}
	}
}
