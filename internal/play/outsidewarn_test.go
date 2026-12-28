package play

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// freshWarnings forgets what was warned about and sets its clock to *now.
func freshWarnings(t *testing.T, now *time.Time) {
	t.Helper()
	was := outsideWarnings
	outsideWarnings = &titleWarnings{now: func() time.Time { return *now }}
	t.Cleanup(func() { outsideWarnings = was })
}

// A package played because the original is outside the roots says so, with
// the path and the roots: once per title in a while, however many segments
// and whichever route asks.
func TestAnOutsideOriginalIsWarnedAboutOncePerTitle(t *testing.T) {
	roots, _, paths := outsideOriginals(t)
	path := paths["written so"]
	l := stageLibrary(t)
	now := time.Unix(1_000_000, 0)
	freshWarnings(t, &now)
	logged := captureLog(t)
	warned := func() int { return strings.Count(logged.String(), "outside the media roots") }

	for _, route := range []string{"info?caps=avc,aac", "subtitles/0.vtt", "high/0.m4s?caps=avc,aac", "high/1.m4s?caps=avc,aac"} {
		outsidePlay(t, l, fakeKatalog(t, path), roots, route)
	}
	if warned() != 1 || !strings.Contains(logged.String(), strconv.Quote(path)) || !strings.Contains(logged.String(), strconv.Quote(roots)) {
		t.Fatalf("want one warning naming %q and %q:\n%s", path, roots, logged)
	}
	now = now.Add(warnAgain - time.Second)
	outsidePlay(t, l, fakeKatalog(t, path), roots, "info")
	if warned() != 1 {
		t.Errorf("warned again within %s:\n%s", warnAgain, logged)
	}
	now = now.Add(2 * time.Second)
	outsidePlay(t, l, fakeKatalog(t, path), roots, "info")
	if warned() != 2 {
		t.Errorf("not warned again after %s:\n%s", warnAgain, logged)
	}

	// /play/info and a subtitle warn by themselves.
	for _, route := range []string{"info", "subtitles/0.vtt"} {
		freshWarnings(t, &now)
		logged.Reset()
		outsidePlay(t, l, fakeKatalog(t, path), roots, route)
		if warned() != 1 {
			t.Errorf("%s: %d warnings:\n%s", route, warned(), logged)
		}
	}

	// A missing original is no misconfiguration.
	freshWarnings(t, &now)
	logged.Reset()
	outsidePlay(t, l, noAsset(t), roots, "high/0.m4s")
	outsidePlay(t, l, noAsset(t), roots, "info")
	if warned() != 0 {
		t.Errorf("warned about a missing original:\n%s", logged)
	}
}

// The titles remembered are bounded; past the bound a new one is not warned
// about until an old one is due again.
func TestTheWarnedTitlesAreBounded(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	freshWarnings(t, &now)
	logged := captureLog(t)
	for i := range warnTitles + 10 {
		outsideWarnings.outside(strconv.Itoa(i), "/x/film.mkv", "/a")
	}
	if n := len(outsideWarnings.last); n != warnTitles {
		t.Errorf("%d titles remembered, want %d", n, warnTitles)
	}
	if n := strings.Count(logged.String(), "\n"); n != warnTitles {
		t.Errorf("%d warnings, want %d", n, warnTitles)
	}
	now = now.Add(warnAgain)
	logged.Reset()
	outsideWarnings.outside("new", "/x/film.mkv", "/a")
	if len(outsideWarnings.last) != 1 || logged.Len() == 0 {
		t.Errorf("after %s: %d remembered, %q", warnAgain, len(outsideWarnings.last), logged)
	}
}

// With several roots only a file that is not there passes by its path: one
// whose links cannot be followed for any other reason is refused.
func TestAPathWhoseLinksCannotBeFollowedIsRefused(t *testing.T) {
	at, link := volumes(t)
	link("vol/arch/loop", "loop")
	link("vol/arch/gone.mkv", at("vol/arch/nothing.mkv"))
	if err := os.MkdirAll(at("vol/arch/shut"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(at("vol/arch/shut/film.mkv"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	roots := at("katalog") + ":" + at("vol/arch")
	refused := map[string]string{
		"a link to itself":   at("vol/arch/loop"),
		"a file as a folder": at("vol/arch/film.mkv") + "/x.mkv",
	}
	if os.Geteuid() != 0 { // root reads a shut folder
		if err := os.Chmod(at("vol/arch/shut"), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(at("vol/arch/shut"), 0o755) })
		refused["a folder that may not be read"] = at("vol/arch/shut/film.mkv")
	}
	for name, path := range refused {
		if file, ok, _ := underMediaRoot(roots, path); ok {
			t.Errorf("%s: opened %q", name, file)
		}
	}

	// A missing original still falls back to its package, with no warning.
	l := stageLibrary(t)
	now := time.Unix(1_000_000, 0)
	freshWarnings(t, &now)
	logged := captureLog(t)
	for _, path := range []string{at("vol/arch/gone.mkv"), at("vol/arch/other.mkv"), filepath.Join(at("vol/arch"), "no/folder.mkv")} {
		if _, ok, _ := underMediaRoot(roots, path); !ok {
			t.Errorf("%s: refused", path)
		}
		h := &HLSHandler{Catalog: fakeKatalog(t, path), Packages: l.packages, MediaRoot: roots}
		if src, err := h.resolveSource(context.Background(), libItem, "", ""); err != nil || !src.fromPackage() {
			t.Errorf("%s: %+v, %v", path, src, err)
		}
	}
	if strings.Contains(logged.String(), "outside the media roots") {
		t.Errorf("warned about a missing original:\n%s", logged)
	}
}
