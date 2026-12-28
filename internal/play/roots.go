package play

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zaentrum/chino-stream/internal/storage"
)

// mediaRoots are the folders MEDIA_ROOT names, separated as the live worker's
// LIVE_WORKER_MEDIA_ROOTS are, by a colon: the library's share, then every
// further volume of the libraries. A value without a colon is one root, as it
// stands; of a list, a blank entry names none.
func mediaRoots(value string) []string {
	if value == "" {
		return nil
	}
	if !strings.ContainsRune(value, os.PathListSeparator) {
		return []string{value}
	}
	var roots []string
	for _, root := range filepath.SplitList(value) {
		if root = strings.TrimSpace(root); root != "" {
			roots = append(roots, root)
		}
	}
	return roots
}

// underMediaRoot is the file to open for path, a path as the catalog names it,
// when it lies under the media root value names, and whether it does. Without
// a media root every path does.
//
// One root is held to the path alone, cleaned: a link inside the library may
// lead out of it. Of several, the links are followed (heldTo).
//
// err is storage.ErrAway where a root that did not answer leaves that open:
// the path is then neither opened nor called outside the roots.
func underMediaRoot(value, path string) (file string, ok bool, err error) {
	clean := filepath.Clean(path)
	if value == "" {
		return clean, true, nil
	}
	roots := mediaRoots(value)
	return heldTo(clean, roots, len(roots) > 1)
}

// heldTo is the file to open for the clean path when it lies in one of the
// folders roots, and whether it does. With links, it has to lie in one of them
// again, the same or another, once every link of it is followed, and the file
// is the one they lead to. A file that is not there is answered by its path:
// to open it says so. One whose links cannot be followed for any other reason
// is refused; one of a root that does not answer is storage.ErrAway.
func heldTo(clean string, roots []string, links bool) (file string, ok bool, err error) {
	if !underAny(clean, roots) {
		return clean, false, nil
	}
	if !links {
		return clean, true, nil
	}
	calls := []func(){func() { _, _ = statMedia(clean) }}
	for _, root := range roots {
		if underRoot(clean, root) {
			calls = append(calls, func() { _, _ = followRoot(root) })
		}
	}
	defer ahead(calls...)()
	real, err := storage.EvalSymlinks(context.Background(), clean)
	if errors.Is(err, fs.ErrNotExist) {
		return clean, true, nil
	}
	if errors.Is(err, storage.ErrAway) {
		return clean, false, err
	}
	if err != nil {
		return clean, false, nil
	}
	ok, err = underAnyResolved(clean, real, roots)
	return real, ok, err
}

// underAny reports whether the clean path is inside one of the folders roots.
func underAny(clean string, roots []string) bool {
	for _, root := range roots {
		if underRoot(clean, root) {
			return true
		}
	}
	return false
}

// underAnyResolved is underAny of a path whose links are followed, each root
// with its own followed too; one that is not there holds nothing. written is
// the clean path as it was named: the roots it lies in as written are read
// first, the others only when none of those holds it, so that a hung mount
// does not hold up what lies on another volume. err is storage.ErrAway when
// none read holds it and one did not answer.
func underAnyResolved(written, real string, roots []string) (bool, error) {
	var others []string
	var away error
	holds := func(root string) bool {
		r, err := followRoot(root)
		if errors.Is(err, storage.ErrAway) {
			away = err
		}
		if err == nil {
			storage.Alias(r, root)
		}
		return err == nil && underRoot(real, r)
	}
	for _, root := range roots {
		if !underRoot(written, root) {
			others = append(others, root)
		} else if holds(root) {
			return true, nil
		}
	}
	if slices.ContainsFunc(others, holds) {
		return true, nil
	}
	return false, away
}

const (
	// warnAgain is how long a title warned about stays unwarned.
	warnAgain = 5 * time.Minute
	// warnTitles bounds the titles remembered as warned about.
	warnTitles = 1024
)

// titleWarnings warns about a title at most once in warnAgain: a session asks
// for its source with every segment.
type titleWarnings struct {
	now func() time.Time // nil: time.Now (tests set it)

	mu   sync.Mutex
	last map[string]time.Time // when each title was warned about
}

// outsideWarnings is every handler's, so a title is warned about once
// whichever route plays it.
var outsideWarnings = &titleWarnings{}

// outside warns that the item itemID plays from its package because its
// original, at path, is outside the media roots. With warnTitles titles warned
// about lately another one is left out.
func (t *titleWarnings) outside(itemID, path, roots string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.now != nil {
		now = t.now()
	}
	if at, ok := t.last[itemID]; ok && now.Sub(at) < warnAgain {
		return
	}
	if len(t.last) >= warnTitles {
		maps.DeleteFunc(t.last, func(_ string, at time.Time) bool { return now.Sub(at) >= warnAgain })
		if len(t.last) >= warnTitles {
			return
		}
	}
	if t.last == nil {
		t.last = map[string]time.Time{}
	}
	t.last[itemID] = now
	log.Printf("warning: item %s plays from its package: its original %q is outside the media roots %q (MEDIA_ROOT)", itemID, path, roots)
}

// followRoot follows a root's links: it reads the root's volume, so one that
// hangs holds it. A variable only so tests can see which roots are read.
var followRoot = func(root string) (string, error) {
	return storage.EvalSymlinks(context.Background(), root)
}
