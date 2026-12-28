package play

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/zaentrum/chino-stream/internal/storage"
)

// A media root can be a volume on a server of its own, and while that server
// is away a read of it waits, for as long as it is. Every read of a file under
// the media roots therefore goes through internal/storage, which gives it up
// after its limit and holds no more than a few of one root's (storage.ErrAway).
// A request that needs such a file is answered 503 storage-away: the title
// cannot be played now, and nothing is said about the file. The cache folder is
// the pod's own disk and is read without a limit.

// NameRoots tells internal/storage the folders reads are counted for: the
// media roots value names (MEDIA_ROOT), and the package store of the packages
// from before the library. Called once, before anything is served.
func NameRoots(value string) { storage.SetRoots(mediaRoots(value), legacyPackageStore) }

// storageAway answers a request whose file's root does not answer.
func storageAway(w http.ResponseWriter) {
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

// serveMediaFile is http.ServeFile of a regular file under the media roots, st
// its Stat: the same answer, its ranges and validators included, and 503 where
// the root stops answering before a byte of the body was sent. The headers
// wait for the first one.
func serveMediaFile(w http.ResponseWriter, r *http.Request, path string, st os.FileInfo) {
	f, err := storage.Open(r.Context(), path)
	if answeredAway(w, err) {
		return
	}
	if err != nil {
		http.Error(w, "file missing", http.StatusNotFound)
		return
	}
	defer f.Close()
	held := &heldResponse{ResponseWriter: w}
	// The size is st's: ServeContent's seeks ask the storage nothing.
	http.ServeContent(held, r, filepath.Base(path), st.ModTime(), io.NewSectionReader(f, 0, st.Size()))
	if held.sent {
		return // a body that stops short of its length is an error to the client
	}
	if f.Err() != nil {
		for _, h := range []string{"Accept-Ranges", "Content-Length", "Content-Range", "ETag", "Last-Modified"} {
			w.Header().Del(h)
		}
		storageAway(w)
		return
	}
	held.send()
}

// heldResponse keeps a status back until the body's first byte.
type heldResponse struct {
	http.ResponseWriter
	status int
	sent   bool
}

func (h *heldResponse) WriteHeader(status int) { h.status = status }

func (h *heldResponse) send() {
	h.sent = true
	if h.status != 0 {
		h.ResponseWriter.WriteHeader(h.status)
	}
}

func (h *heldResponse) Write(p []byte) (int, error) {
	if !h.sent {
		h.send()
	}
	return h.ResponseWriter.Write(p)
}

// statMedia, readMedia and openMedia are os.Stat, os.ReadFile and os.Open of a
// file under the media roots, with the limit.
func statMedia(path string) (os.FileInfo, error) {
	return storage.Stat(context.Background(), path)
}

func readMedia(path string) ([]byte, error) {
	return storage.ReadFile(context.Background(), path)
}

func openMedia(path string) (*storage.File, error) {
	return storage.Open(context.Background(), path)
}

// gaveUp is storage.ErrAway once a read of f was given up, else nil. A decoder
// may word such a read as its own error, or take the file for a shorter one:
// what it made then says nothing about the file.
func gaveUp(f any) error {
	if g, ok := f.(interface{ Err() error }); ok {
		return g.Err()
	}
	return nil
}
