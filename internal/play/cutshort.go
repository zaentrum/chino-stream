package play

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"

	"github.com/zaentrum/chino-stream/internal/storage"
)

// A tool can end with exit code 0 although the storage failed a read of its
// source: ffmpeg takes the failed read for the end of the file, writes what it
// had and says so only in its messages ("Error during demuxing: Input/output
// error"). Its messages are therefore read after exit code 0 too, and what
// such a run made is not kept. Of a read failing while ffprobe lists frames or
// estimates a duration, it says nothing that tells it from bad data, if it says
// anything: there the server reads the source itself.

// storageWords matches a tool's message of a read the storage failed: the C
// library's words for the errno, as the message's end after its colon or in
// its parentheses, so that a file whose name holds such words is not one. The
// words are glibc's, the image's ("Stale NFS file handle" is ESTALE's
// elsewhere). A source of bad data makes none of them.
var storageWords = regexp.MustCompile(`(?:: |\()(?:Input/output error|Stale (?:NFS )?file handle|` +
	`Transport endpoint is not connected|Connection timed out|Host is down|No route to host|` +
	`Network is down|Network is unreachable|Connection reset by peer|Remote I/O error|` +
	`Software caused connection abort|Link has been severed)\)?$`)

// errRemoteIO is Linux's EREMOTEIO, which package syscall names there only.
const errRemoteIO = syscall.Errno(121)

// storageErrnos are the same failures as a read of the server's own has them.
var storageErrnos = []syscall.Errno{syscall.EIO, syscall.ESTALE, syscall.ENOTCONN, syscall.ETIMEDOUT,
	syscall.EHOSTDOWN, syscall.EHOSTUNREACH, syscall.ENETDOWN, syscall.ENETUNREACH, syscall.ECONNRESET,
	errRemoteIO, syscall.ECONNABORTED, syscall.ENOLINK}

// errStorageRead is a source the storage failed a read of: a passing failure.
var errStorageRead = errors.New("the storage failed a read")

// statSource is os.Stat for an original; a test stands in a storage that fails
// it.
var statSource = statMedia

// errOutsideRoots is an original outside the media roots.
var errOutsideRoots = errors.New("outside the configured media root")

// outsideRootsAnswer is what a request is told of one: no path of either side.
const outsideRootsAnswer = "this file is stored outside the configured media root — check MEDIA_ROOT on chino-stream"

// storageError says whether err is the storage failing: the file may well be
// read at the next try. A file that is not there or may not be read is not.
func storageError(err error) bool {
	if errors.Is(err, errStorageRead) || errors.Is(err, storage.ErrAway) {
		return true
	}
	for _, errno := range storageErrnos {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

// unasked is a source that could not be told because katalog-api could not be
// asked, or its answer not read.
type unasked struct{ error }

func (u unasked) Unwrap() error { return u.error }

// sourceError answers a request whose source could not be resolved: 404, 502
// where katalog-api could not be asked (codeTryAgain) or, as for a failed run,
// where the storage failed a read of it, or 503 where its root did not answer.
// The answer names no file: err, which may, goes to the log.
func sourceError(w http.ResponseWriter, err error) {
	log.Printf("source: %v", err)
	var notAsked unasked
	switch {
	case errors.Is(err, storage.ErrAway):
		storageAway(w)
	case errors.Is(err, errStorageRead):
		http.Error(w, "source read failed", http.StatusBadGateway)
	case unread(err):
		http.Error(w, "read failed", http.StatusInternalServerError)
	case errors.Is(err, errNotPlayable):
		http.Error(w, errNotPlayable.Error(), http.StatusNotFound)
	case errors.Is(err, errExtraNotFound):
		http.Error(w, errExtraNotFound.Error(), http.StatusNotFound)
	case errors.Is(err, errOutsideRoots):
		http.Error(w, outsideRootsAnswer, http.StatusNotFound)
	case errors.As(err, &notAsked):
		http.Error(w, codeTryAgain, http.StatusBadGateway)
	default:
		http.Error(w, "source unavailable", http.StatusNotFound)
	}
}

// maxMessage bounds a message line kept until its end.
const maxMessage = 4096

// toolMessages watches a tool's stderr, as it is written, for a message of a
// read the storage failed. Safe to ask while the tool runs.
type toolMessages struct {
	mu   sync.Mutex
	line []byte // the line not yet ended
	said string // the first such message
}

func (m *toolMessages) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range p {
		if c != '\n' && c != '\r' {
			m.line = append(m.line, c)
			if len(m.line) > 2*maxMessage {
				m.line = append(m.line[:0], m.line[len(m.line)-maxMessage:]...)
			}
			continue
		}
		if m.said == "" {
			m.said = storageMessage(m.line)
		}
		m.line = m.line[:0]
	}
	return len(p), nil
}

// storageMessage is line when it is a message of a failed read, else "".
func storageMessage(line []byte) string {
	if storageWords.Match(line) {
		return string(line)
	}
	return ""
}

// err is errStorageRead with the message, nil while the tool has said nothing
// of the kind.
func (m *toolMessages) err() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	said := m.said
	if said == "" {
		said = storageMessage(m.line)
	}
	if said == "" {
		return nil
	}
	return fmt.Errorf("%w: %s", errStorageRead, said)
}

// sourceFile is a source as the server reads it itself.
type sourceFile interface {
	io.ReadSeekCloser
	io.ReaderAt
	Stat() (os.FileInfo, error)
}

// openSource opens a source for the server's own reads (tests fail them).
var openSource = func(path string) (sourceFile, error) {
	f, err := openMedia(path)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// durationTail is how much of a file's end tailReadable reads: what ffprobe
// reads there first for a duration.
const durationTail = 256 << 10

// durationFromEnd says whether ffprobe takes src's duration from its end (an
// MPEG-TS), rather than from a header, which the other containers have.
func durationFromEnd(src string) bool {
	switch strings.ToLower(filepath.Ext(src)) {
	case ".mkv", ".webm", ".mp4", ".m4v", ".mov", ".avi":
		return false
	}
	return true
}

// endReadable is the server's own look at the end of src, where the duration
// comes from it (durationFromEnd): with a read failing there ffprobe reports a
// shorter one and says nothing of the storage. A header's duration is not
// changed by an end that cannot be read, and such a title plays up to there.
func endReadable(src string) error {
	if !durationFromEnd(src) {
		return nil
	}
	return tailReadable(src)
}

// tailReadable reads the last durationTail bytes of src. Only the storage
// failing is an error.
func tailReadable(src string) error {
	err := func() error {
		f, err := openSource(src)
		if err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, io.NewSectionReader(f, max(0, st.Size()-durationTail), durationTail))
		return err
	}()
	if storageError(err) {
		return fmt.Errorf("%w: %w", errStorageRead, err)
	}
	return nil
}

// lengthTolerance is how much shorter than planned a segment is still whole:
// a video or audio frame more or less at its edge.
const lengthTolerance = 0.2

// segmentSeconds is how long the segment of an fMP4 init is, its longest
// track's samples added up; 0 for one that holds none or cannot be read.
func segmentSeconds(init, segment []byte) float64 {
	tracks, err := segmentTracks(init, segment)
	if err != nil {
		return 0
	}
	longest := 0.0
	for _, t := range tracks {
		longest = max(longest, t.seconds)
	}
	return longest
}
