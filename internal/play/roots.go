package play

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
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
func underMediaRoot(value, path string) (file string, ok bool) {
	clean := filepath.Clean(path)
	if value == "" {
		return clean, true
	}
	roots := mediaRoots(value)
	return heldTo(clean, roots, len(roots) > 1)
}

// heldTo is the file to open for the clean path when it lies in one of the
// folders roots, and whether it does. With links, it has to lie in one of them
// again, the same or another, once every link of it is followed, and the file
// is the one they lead to. A file that is not there is answered by its path:
// to open it says so.
func heldTo(clean string, roots []string, links bool) (file string, ok bool) {
	if !underAny(clean, roots) {
		return clean, false
	}
	if !links {
		return clean, true
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return clean, true
	}
	return real, underAnyResolved(clean, real, roots)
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
// does not hold up what lies on another volume.
func underAnyResolved(written, real string, roots []string) bool {
	var others []string
	holds := func(root string) bool {
		r, err := followRoot(root)
		return err == nil && underRoot(real, r)
	}
	for _, root := range roots {
		if !underRoot(written, root) {
			others = append(others, root)
		} else if holds(root) {
			return true
		}
	}
	return slices.ContainsFunc(others, holds)
}

// followRoot follows a root's links: it reads the root's volume, so one that
// hangs holds it. A variable only so tests can see which roots are read.
var followRoot = filepath.EvalSymlinks
