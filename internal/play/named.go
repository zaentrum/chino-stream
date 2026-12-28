package play

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/client"

	"github.com/zaentrum/chino-stream/internal/catalog"
	rule "github.com/zaentrum/chino-stream/internal/names"
	"github.com/zaentrum/chino-stream/internal/storage"
)

// Files the catalog names by their names (catalog.File) are paths of this
// container by the mount table (MEDIA_VOLUMES): the catalog client made them
// so, and everything here reads, keeps and compares them by that path, which
// says the volume with the file, as the places of a table lie apart. What is
// different of a named file:
//
//   - It is held to MEDIA_ROOT where that is set, and to the volumes' places
//     where it is not.
//   - Once for each file, it is looked at as the rule for names asks
//     (names.Table.Check): its volume's folder, its links, the roots. A link
//     that leads out of them is refused, also with one storage.
//   - A volume that is not mounted here, or whose storage is not there, is
//     storage-away, and the log names the volume.
//
// A full path is used as it always was.

// byName is the mount table and MEDIA_ROOT as it was set, for named files.
var byName = struct {
	table rule.Table
	set   []string // the roots MEDIA_ROOT names; none when it is not set
}{table: rule.DefaultTable()}

// NameVolumes sets the mount table named files are read by and MEDIA_ROOT as
// it was set ("" when not), and tells internal/storage the storages among the
// table's places: mediaRoot is the root in effect. Called once, after
// NameRoots, before anything is served. restore undoes it (tests).
func NameVolumes(table rule.Table, set, mediaRoot string) (restore func()) {
	was := byName
	restore = func() { byName = was; forgetLooked() }
	if len(table.Places()) == 0 {
		table = rule.DefaultTable()
	}
	byName.table, byName.set = table, mediaRoots(set)
	forgetLooked()
	// MEDIA_ROOT, set, says what the storages are. Without it the media
	// volume is the first one's and every further volume a storage of its own.
	media := mediaRoots(mediaRoot)
	if set != "" || len(media) == 0 {
		return restore
	}
	other := []string{legacyPackageStore}
	places := table.Places()
	for _, volume := range slices.Sorted(maps.Keys(places)) {
		if volume == rule.Media {
			other = append(other, places[volume])
		} else {
			media = append(media, places[volume])
		}
	}
	storage.SetRoots(media, other...)
	return restore
}

// namedRoots are the roots a named original or subtitle is held to.
func namedRoots() []string {
	if len(byName.set) > 0 {
		return byName.set
	}
	return byName.table.Roots()
}

// packageRoots are what a named package folder is held to: the volumes' places
// and the package store, besides MEDIA_ROOT. A package folder is not held to
// MEDIA_ROOT alone, as it is not with a full path.
func packageRoots() []string {
	return slices.Concat(byName.set, byName.table.Roots(), []string{legacyPackageStore})
}

// rootsOf is what the log calls the roots the file f was held to: mediaRoot,
// MEDIA_ROOT in effect, for a full path.
func rootsOf(f catalog.File, mediaRoot string) string {
	if !f.Named() {
		return mediaRoot
	}
	return strings.Join(slices.Sorted(slices.Values(namedRoots())), string(os.PathListSeparator))
}

// volumeAway is a name whose volume is not mounted here, or whose storage is
// not there: storage-away, and the log names the volume.
func volumeAway(fault *rule.Error) error {
	log.Printf("volume %s: %s", fault.Volume, fault.Answer)
	return fmt.Errorf("%w: volume %s: %s", storage.ErrAway, fault.Volume, fault.Answer)
}

// awayOf is err, and the log names the volume of the file called name where err
// says its storage did not answer (internal/storage logs a path, and once).
func awayOf(name string, err error) error {
	if errors.Is(err, storage.ErrAway) {
		volume, _, _ := strings.Cut(name, ":")
		log.Printf("volume %s: %s", volume, rule.StorageAway)
	}
	return err
}

// faulted is what a name with no path here is refused as: storage-away where
// its volume is not mounted, else nil: it is outside every root.
func faulted(f catalog.File) error {
	var fault *rule.Error
	if errors.As(f.Fault, &fault) && fault.Answer == rule.NotMounted {
		return volumeAway(fault)
	}
	return nil
}

// unreadFolder is a named package folder whose look ended in an error of the
// system (a stale handle, a failed read, no right to it): nothing is known of
// the folder, so it is neither served nor called missing. A title with an
// original plays that; one without is answered the error, 500. Its text, for
// the log, names the title and the volume and no path, and it is no error of
// the os package's to whoever asks.
type unreadFolder struct {
	item, volume string
	err          error
}

func (u *unreadFolder) Error() string {
	reason := "it cannot be read"
	var errno syscall.Errno
	if errors.As(u.err, &errno) {
		reason = errno.Error()
	}
	return fmt.Sprintf("item %s: volume %s: the package folder: %s", u.item, u.volume, reason)
}

// unread says whether err is an unreadFolder.
func unread(err error) bool {
	var u *unreadFolder
	return errors.As(err, &u)
}

// unreadOf is err, its title being item where it is an unreadFolder.
func unreadOf(item string, err error) error {
	var u *unreadFolder
	if errors.As(err, &u) {
		u.item = item
	}
	return err
}

// notServed is what Resolver.ready answers of the named folder called name
// whose look ended in err: what was not heard, an unreadFolder for an error of
// the system, and nil for a folder that is not there or leads out of the roots.
func notServed(name string, err error) error {
	switch {
	case unheard(err) != nil:
		return err
	case notThere(err), errors.Is(err, errOutsideRoots):
		return nil
	}
	volume, _, _ := strings.Cut(name, ":")
	return &unreadFolder{volume: volume, err: err}
}

// ensureRoot tells internal/storage of the volume of the file called name,
// where the default table mounts it and no start could know of it.
func ensureRoot(name string) {
	volume, _, _ := strings.Cut(name, ":")
	if len(byName.set) > 0 || volume == rule.Media {
		return
	}
	if place, ok := byName.table.Place(volume); ok {
		storage.Add(place)
	}
}

// ruleCheck is the rule's check of a name; a test sees which roots it is asked
// of.
var ruleCheck = rule.Table.Check

// lookAt is the rule's check of the file called name, whose path here is path,
// held to roots: its volume's folder, the links, the roots, the file. It is one
// call of the file's storage, within its limit. nil: the file is in order.
// fs.ErrNotExist: it is not there. errOutsideRoots: it leads out of the roots.
// storage.ErrAway: nothing is known of it.
func lookAt(ctx context.Context, name, path string, roots []string) error {
	check := func(roots []string) error {
		return storage.Look(ctx, strings.Join(roots, string(os.PathListSeparator)), path, func() error {
			_, err := ruleCheck(byName.table, name, roots, nil) // no mark: internal/storage reads them
			return err
		})
	}
	// The roots the path lies in first, so that a root that does not answer
	// holds up nothing on another; the others for a link that leads into one.
	lying := []string{} // never nil: nil is every place of the table
	for _, root := range roots {
		if path == filepath.Clean(root) || underRoot(path, root) {
			lying = append(lying, root)
		}
	}
	err := check(lying)
	var fault *rule.Error
	if errors.As(err, &fault) && fault.Answer == rule.Outside && len(lying) < len(roots) {
		err = check(roots)
	}
	switch {
	case !errors.As(err, &fault):
		return awayOf(name, err) // nil, the storage's, or the system's own
	case fault.Answer == rule.NotMounted || fault.Answer == rule.StorageAway:
		return volumeAway(fault)
	case fault.Answer == rule.NotThere:
		return &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
	}
	return fmt.Errorf("%q: %w", name, errOutsideRoots)
}

// looked are the named files found in order, each with what its stat said.
var looked sync.Map // kind and path → os.FileInfo

func forgetLooked() { looked.Clear() }

// notThere says whether err says a file is not there.
func notThere(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// lookedStat is stat of the named file at path, and the rule's look at it
// (lookAt), once for each file: again only when another file is there. A file
// that is missing is looked at too, as a volume that is not there says nothing
// of it.
func lookedStat(ctx context.Context, kind, name, path string, roots []string,
	stat func() (os.FileInfo, error)) (os.FileInfo, error) {
	st, err := stat()
	if err != nil {
		if notThere(err) {
			if why := lookAt(ctx, name, path, roots); why != nil && !notThere(why) {
				return nil, why
			}
		}
		return nil, awayOf(name, err)
	}
	key := kind + " " + path
	if was, ok := looked.Load(key); ok {
		old := was.(os.FileInfo)
		if os.SameFile(old, st) && old.Size() == st.Size() && old.ModTime().Equal(st.ModTime()) {
			return st, nil
		}
	}
	if err := lookAt(ctx, name, path, roots); err != nil {
		looked.Delete(key)
		return nil, err
	}
	looked.Store(key, st)
	return st, nil
}

// originalUnder is underMediaRoot of an original the catalog names, f saying
// how it was named.
func originalUnder(mediaRoot, path string, f catalog.File) (file string, ok bool, err error) {
	if !f.Named() {
		return underMediaRoot(mediaRoot, path)
	}
	if f.Fault != nil {
		return path, false, faulted(f)
	}
	ensureRoot(f.Name)
	file, ok, err = heldTo(filepath.Clean(path), namedRoots(), len(byName.set) > 1)
	return file, ok, awayOf(f.Name, err)
}

// statOriginal is statSource of the original originalUnder answered. A named
// one outside the roots is not asked; ok turns false for one whose links lead
// out of them.
func statOriginal(ctx context.Context, file string, f catalog.File, ok *bool) (os.FileInfo, error) {
	if !f.Named() {
		return statSource(file)
	}
	if !*ok {
		return nil, nil
	}
	st, err := lookedStat(ctx, "original", f.Name, file, namedRoots(),
		func() (os.FileInfo, error) { return statSource(file) })
	if errors.Is(err, errOutsideRoots) {
		*ok = false
		return nil, nil
	}
	return st, err
}

// namedFolder is the look at a named package folder whose record is not asked
// for first: once in probeCacheTTL.
func (r *Resolver) namedFolder(ctx context.Context, name, dir string) error {
	if at, ok := r.looked.Load(dir); ok && r.clock().Sub(at.(time.Time)) < probeCacheTTL {
		return nil
	}
	if err := lookAt(ctx, name, dir, packageRoots()); err != nil {
		r.looked.Delete(dir)
		return err
	}
	r.looked.Store(dir, r.clock())
	return nil
}

// The live worker is sent names while its status says it reads them; the
// request is otherwise as it always was.

// namedSource is src with its file by its name, and whether it has one: a file
// on no volume keeps its path.
func namedSource(src api.Source) (api.Source, bool) {
	of := &src.Path
	if src.Path == "" {
		of = &src.Rendition
	}
	name, err := byName.table.Name(*of)
	if err != nil {
		return src, false
	}
	*of = name
	return src, true
}

// sending calls send with the source as the worker reads it: by its name while
// the worker's status says it reads names. A worker that refuses that request
// ("bad-request") may be one from before names - gone back to between two
// requests, or one of two releases behind one address -, so the call is made
// once more with the full path, which every worker reads. Only where that one
// is not refused so as well was it the name: no names are sent then until the
// status is asked again. A request that is bad by either says nothing of the
// worker.
func (lw *LiveWorker) sending(ctx context.Context, src api.Source, send func(api.Source) error) error {
	if lw.readsNames(ctx) {
		if named, ok := namedSource(src); ok {
			if err := send(named); client.ClassOf(err) != api.ClassBad {
				return err
			}
			err := send(src)
			if client.ClassOf(err) != api.ClassBad {
				lw.leaveNames()
			}
			return err
		}
	}
	return send(src)
}
