package play

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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
// the root does not answer. The first bytes of the body are read before the
// answer is begun, so that a root that stops answering there is a 503, not a
// 200 that breaks off; later, a body that stops short of its length is an
// error to the client.
//
// With one media root it is http.ServeFile.
func serveMediaFile(w http.ResponseWriter, r *http.Request, path string, st os.FileInfo) {
	if _, several := storage.Root(path); !several {
		http.ServeFile(w, r, path)
		return
	}
	f, err := storage.Open(r.Context(), path)
	if answeredAway(w, err) {
		return
	}
	if err != nil {
		http.Error(w, "file missing", http.StatusNotFound)
		return
	}
	defer f.Close()
	body := &mediaBody{f: f, size: st.Size(), at: firstByte(r.Header.Get("Range"), st.Size())}
	if r.Method != http.MethodHead && errors.Is(body.readAhead(), storage.ErrAway) {
		// What the caller set of the file does not describe the refusal.
		w.Header().Del("ETag")
		w.Header().Del("Last-Modified")
		storageAway(w)
		return
	}
	http.ServeContent(w, r, filepath.Base(path), st.ModTime(), body)
}

// aheadBytes is what is read of a body before its answer is begun: as much as
// one read of its copy.
const aheadBytes = 32 << 10

// mediaBody is the file f of size bytes as http.ServeContent reads it, the
// bytes at at already in hand. The size is the caller's: seeking asks the
// storage nothing.
type mediaBody struct {
	f         storage.File
	size, off int64
	at        int64
	ahead     []byte
}

// readAhead reads the bytes at at; an error other than the storage's being
// away is left for the read that meets it again.
func (b *mediaBody) readAhead() error {
	n := min(aheadBytes, b.size-b.at)
	if n <= 0 {
		return nil
	}
	p := make([]byte, n)
	got, err := b.f.ReadAt(p, b.at)
	b.ahead = p[:got]
	return err
}

func (b *mediaBody) Read(p []byte) (int, error) {
	if i := b.off - b.at; i >= 0 && i < int64(len(b.ahead)) {
		n := copy(p, b.ahead[i:])
		b.off += int64(n)
		return n, nil
	}
	if b.off >= b.size {
		return 0, io.EOF
	}
	n, err := b.f.ReadAt(p[:min(int64(len(p)), b.size-b.off)], b.off)
	b.off += int64(n)
	if n > 0 && errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

func (b *mediaBody) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += b.off
	case io.SeekEnd:
		offset += b.size
	}
	if offset < 0 {
		return 0, errors.New("seek before the start of the file")
	}
	b.off = offset
	return offset, nil
}

// firstByte is where the body of a file of size bytes begins for a request
// with the Range header rng: its first range's start, else 0.
func firstByte(rng string, size int64) int64 {
	spec, ok := strings.CutPrefix(rng, "bytes=")
	if !ok {
		return 0
	}
	spec, _, _ = strings.Cut(spec, ",")
	from, to, _ := strings.Cut(strings.TrimSpace(spec), "-")
	if from == "" { // the last bytes
		if n, err := strconv.ParseInt(to, 10, 64); err == nil && n > 0 {
			return max(0, size-n)
		}
		return 0
	}
	if n, err := strconv.ParseInt(from, 10, 64); err == nil && n > 0 {
		return n
	}
	return 0
}

// statMedia, readMedia and openMedia are os.Stat, os.ReadFile and os.Open of a
// file under the media roots, with the limit.
func statMedia(path string) (os.FileInfo, error) {
	return storage.Stat(context.Background(), path)
}

func readMedia(path string) ([]byte, error) {
	return storage.ReadFile(context.Background(), path)
}

func openMedia(path string) (storage.File, error) {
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
