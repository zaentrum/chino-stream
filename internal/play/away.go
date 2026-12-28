package play

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/zaentrum/chino-stream/internal/storage"
)

// A further media root is a volume on a server of its own, and while that
// server is away a read of it waits, for as long as it is. Every read of a file
// under the media roots therefore goes through internal/storage, which refuses
// it after its limit and holds no more than a few of one root's
// (storage.ErrAway); with one media root it is the plain read. A request that
// needs such a file is answered 503 storage-away: the title cannot be played
// now, and nothing is said about the file. The cache folder is the pod's own
// disk and is read without a limit.

// NameRoots tells internal/storage the folders reads are counted for: the
// media roots value names (MEDIA_ROOT), and the package store of the packages
// from before the library, which is the first one's. Called once, before
// anything is served.
func NameRoots(value string) { storage.SetRoots(mediaRoots(value), legacyPackageStore) }

// storageAway answers a request whose file's root does not answer.
func storageAway(w http.ResponseWriter) {
	w.Header().Del("ETag")
	w.Header().Del("Last-Modified")
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, storage.ErrAway.Error(), http.StatusServiceUnavailable)
}

// answeredAway answers err as storageAway does when it is a root that did not
// answer, and says whether it did.
func answeredAway(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, storage.ErrAway) {
		return false
	}
	storageAway(w)
	return true
}

// unheard is err when it says nothing of the file: its root did not answer, or
// the client left before it did. No other way to play is chosen for it: it
// goes up to the answer.
func unheard(err error) error {
	if errors.Is(err, storage.ErrAway) || errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// mediaError answers a request whose file under the media roots gave err: 404
// missing only for one that is not there, 503 for one whose root does not
// answer, 500 for any other, such as one that was there and could not be read
// (readError) or that the server may not read. What the caller set of the file
// does not describe the answer. err names the file by its whole path, so it
// goes to the log only.
func mediaError(w http.ResponseWriter, err error, missing string) {
	if errors.Is(err, context.Canceled) {
		return // nobody hears it
	}
	for _, name := range []string{"Cache-Control", "ETag", "Last-Modified"} {
		w.Header().Del(name)
	}
	var unread readError
	if !errors.As(err, &unread) && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)) {
		http.Error(w, missing, http.StatusNotFound)
		return
	}
	log.Printf("media file: %v", err)
	if !answeredAway(w, err) {
		http.Error(w, "read failed", http.StatusInternalServerError)
	}
}

// found runs try on the file at path, and once more on the one retry (nil:
// none) finds in its place when that failed: a version removed since it was
// resolved. A root that does not answer says nothing of the file: it is not
// looked for elsewhere. It returns the path tried last.
func found(path string, retry func() (string, error), try func(path string) error) (string, error) {
	err := try(path)
	var read readError
	if err == nil || retry == nil || unheard(err) != nil || errors.As(err, &read) {
		return path, err
	}
	again, away := retry()
	if away != nil {
		return path, away
	}
	if again == "" {
		return path, err
	}
	return again, try(again)
}

// readError is a file that was there and could not be read.
type readError struct{ error }

func (e readError) Unwrap() error { return e.error }

// serveMediaFile is http.ServeFile of a regular file under the media roots, st
// its Stat. With several roots the file is read whole before the answer is
// begun, through packagedCache: a root that stops answering is a 503, not a 200
// that breaks off.
func serveMediaFile(w http.ResponseWriter, r *http.Request, path string, st os.FileInfo) {
	if storage.Further() == 0 {
		http.ServeFile(w, r, path)
		return
	}
	e, _, err := loadPackaged(r.Context(), path, st.ModTime())
	if err != nil {
		mediaError(w, err, "file missing")
		return
	}
	if w.Header().Get("ETag") != "" {
		w.Header().Set("ETag", fileTag(int64(len(e.bytes)), e.mtime))
	}
	http.ServeContent(w, r, filepath.Base(path), e.mtime, bytes.NewReader(e.bytes))
}

// fileTag is the ETag of a file served as it is.
func fileTag(size int64, mtime time.Time) string {
	return fmt.Sprintf(`"%x-%x"`, size, mtime.UnixNano())
}

// ahead makes the calls that a request makes one after the other at the same
// time, once the first of them is slow: on a storage that takes longer than
// the limit for each, a player that tries again then waits for two of them,
// not for all. A request on a storage that answers makes its own calls only,
// as one with one media root does. stop ends the wait for the first.
func ahead(calls ...func()) (stop func()) {
	if storage.Further() == 0 {
		return func() {}
	}
	t := time.AfterFunc(storage.Limit()/10, func() {
		for _, call := range calls {
			go call()
		}
	})
	return func() { t.Stop() }
}

// aheadPackaged is what ahead calls for the package file at path.
func aheadPackaged(path string) []func() {
	return []func(){
		func() { _, _ = statMedia(path) },
		func() {
			if _, held := packagedCache.Load(path); !held {
				_, _, _ = loadPackaged(context.Background(), path, time.Time{})
			}
		},
	}
}

// aheadRecord is what ahead calls for the record of the package p and for its
// master, which are read one after the other.
func aheadRecord(p *pkgDir) []func() {
	record := p.path(p.record)
	return append(aheadPackaged(p.path("hls", "master.m3u8")),
		func() { _, _ = statMedia(record) },
		func() {
			if _, held := manifestCache.Load(record); !held {
				_, _ = readMedia(record)
			}
		})
}

// statMedia, readMedia and openMedia are os.Stat, os.ReadFile and os.Open of a
// file under the media roots, with the limit.
func statMedia(path string) (os.FileInfo, error) {
	return storage.Stat(context.Background(), path)
}

func readMedia(path string) ([]byte, error) {
	return storage.ReadFile(context.Background(), path)
}

func openMedia(path string) (storage.File, error) { return storage.Open(path) }

// gaveUp is storage.ErrAway once a read of f was given up, else nil. A tool f is
// fed to takes such a read for the file's end: what it made then says nothing
// about the file.
func gaveUp(f any) error {
	if g, ok := f.(interface{ Err() error }); ok {
		return g.Err()
	}
	return nil
}
