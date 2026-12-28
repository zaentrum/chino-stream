package play

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// hungRoot makes reading the root hung block until the test ends, as a mount
// that no longer answers does.
func hungRoot(t *testing.T, hung string) {
	t.Helper()
	release, was := make(chan struct{}), followRoot
	followRoot = func(root string) (string, error) {
		if root == hung {
			<-release
		}
		return filepath.EvalSymlinks(root)
	}
	t.Cleanup(func() { followRoot = was; close(release) })
}

// answers runs f, failing the test when it does not return.
func answers(t *testing.T, name string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s waits for a root the path does not lie in", name)
	}
}

// The root a path is written in is read first: a volume listed before it that
// hangs does not hold up what lies on another.
func TestAHungRootDoesNotHoldUpAnotherVolume(t *testing.T) {
	at, link := volumes(t)
	// A root written through a link, and one a path is written in that is
	// itself a link: both are read by the written path first.
	link("linked", at("vol/arch"))
	sub := at("vol/arch/subs")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	font := filepath.Join(sub, "a.ttf")
	if err := os.WriteFile(font, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	hungRoot(t, at("katalog"))
	for _, root := range []string{at("vol/arch"), at("linked")} {
		roots := at("katalog") + ":" + root
		path := filepath.Join(root, "film.mkv")
		answers(t, "an original", func() {
			if file, ok, _ := underMediaRoot(roots, path); !ok || file != at("vol/arch/film.mkv") {
				t.Errorf("original under %s: %q, %v", root, file, ok)
			}
		})
		answers(t, "a subtitle", func() {
			if _, ok, _ := (&Handler{MediaRoot: roots}).servable(path); !ok {
				t.Errorf("subtitle under %s refused", root)
			}
		})
	}
	// A package's file: the folders of the title's package are read, not the
	// hung root.
	l := stageLibrary(t)
	file := filepath.Join(l.version(libNew), "subs", "a.ttf")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	h := &Handler{MediaRoot: at("katalog") + ":" + l.root, Packages: l.packages}
	answers(t, "a package's file", func() {
		if _, err := h.packageFile(context.Background(), libItem, file, "subs"); err != nil {
			t.Errorf("package file: %v", err)
		}
	})
}

// A link that leads into another root than the one it is written in is still
// followed there, and one that leads out of all of them still refused.
func TestTheOtherRootsAreStillTriedForALink(t *testing.T) {
	at, link := volumes(t)
	link("vol/arch/across.mkv", at("katalog/media/film.mkv"))
	link("vol/arch/out.mkv", at("outside/film.mkv"))
	roots := at("katalog") + ":" + at("vol/arch")
	if file, ok, _ := underMediaRoot(roots, at("vol/arch/across.mkv")); !ok || file != at("katalog/media/film.mkv") {
		t.Errorf("across: %q, %v", file, ok)
	}
	if _, ok, _ := underMediaRoot(roots, at("vol/arch/out.mkv")); ok {
		t.Error("a link out of every root is opened")
	}
}
