package play

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/zaentrum/chino-stream/internal/storage"
)

// Subtitle documents are made apart from the requests that ask for them.
// Reading a text track out of an original that has no usable index takes as
// long as reading the file, minutes for a large one, and a player gives up
// after 30 seconds. So the making of a document is a job of its own: it goes on
// when the request that began it ends, its result is cached, a later request
// for the same document waits for it instead of beginning again, and a request
// that has waited subtitleWait is told to come again (503 with Retry-After).

const (
	// subtitleWait is how long a request waits for its document, short of the
	// 30 seconds a player waits for the answer.
	subtitleWait = 25 * time.Second
	// subtitleRetryAfter is what a request still waiting is told.
	subtitleRetryAfter = 5 * time.Second
	// subtitleFileDeadline is what a job may take from its turn on: the read of
	// a whole large original from slow storage.
	subtitleFileDeadline = 30 * time.Minute
	// subtitleFFmpegJobs is how many ffmpeg subtitle extractions run at once.
	subtitleFFmpegJobs = 2
	// subtitlePending bounds the jobs running and waiting for their turn,
	// subtitlePendingPerSource those of one original: a viewer may ask for any
	// number of positions, and another title's document still gets a job.
	subtitlePending          = 64
	subtitlePendingPerSource = 8
	// subtitleStop is how long Close waits for the jobs to end.
	subtitleStop = 10 * time.Second
)

// errSubtitlePending is a document that is not there yet: still being made,
// waiting for its turn, or not to be made now.
var errSubtitlePending = errors.New("subtitle: not made yet")

// SubtitleJobs are the jobs that make subtitle documents (NewSubtitleJobs).
type SubtitleJobs struct {
	// wait is subtitleWait; a field so tests can shorten it.
	wait time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	jobs    map[string]*subtitleJob // by the document's cache file
	pending map[string]int          // how many of them each original has
	queue   []*subtitleJob          // those waiting for their turn, first come first
	reading map[string]bool         // the originals a job reads now
	running int
	ofRoot  map[string]int // how many of them read each media root
}

// subtitleJob is one document being made.
type subtitleJob struct {
	work subtitleWork
	turn chan struct{} // closed when the job may read
	done chan struct{}
	err  error // read after done
}

// subtitleWork is how one document is made.
type subtitleWork struct {
	file   string // the cache file the job writes
	source string // the file it reads: one job at a time reads it
	label  string // for the log
	// atOnce is how many jobs may be running when this one takes its turn,
	// this one included.
	atOnce int
	limit  time.Duration // from its turn on
	make   func(ctx context.Context) error
}

// NewSubtitleJobs are subtitle jobs that run until Close.
func NewSubtitleJobs() *SubtitleJobs {
	ctx, cancel := context.WithCancel(context.Background())
	return &SubtitleJobs{wait: subtitleWait, ctx: ctx, cancel: cancel,
		jobs: map[string]*subtitleJob{}, pending: map[string]int{}, reading: map[string]bool{}, ofRoot: map[string]int{}}
}

// Close ends every job, waiting a while for them, and starts no more: a request
// waiting for one is told to come again.
func (s *SubtitleJobs) Close() {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(subtitleStop):
		log.Printf("subtitle jobs: still running after %s", subtitleStop)
	}
}

// cachedDocument says whether file holds a document.
func cachedDocument(file string) bool {
	st, err := os.Stat(file)
	return err == nil && st.Size() > 0
}

// do sees to it that w.file holds its document: there already, or made by the
// job for that file, the one under way or a new one. It waits for the job at
// most s.wait (errSubtitlePending) and no longer than ctx; the job goes on
// either way. A job that failed is forgotten: the next request makes another.
func (s *SubtitleJobs) do(ctx context.Context, w subtitleWork) error {
	if cachedDocument(w.file) {
		return nil
	}
	j := s.job(w)
	if j == nil {
		return errSubtitlePending
	}
	t := time.NewTimer(s.wait)
	defer t.Stop()
	select {
	case <-j.done:
		return j.err
	case <-t.C:
		return errSubtitlePending
	case <-ctx.Done():
		return ctx.Err()
	}
}

// job is the job that makes w.file, nil when none can be taken on.
func (s *SubtitleJobs) job(w subtitleWork) *subtitleJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil
	}
	if j := s.jobs[w.file]; j != nil {
		return j
	}
	if len(s.jobs) >= subtitlePending || s.pending[w.source] >= subtitlePendingPerSource {
		return nil
	}
	j := &subtitleJob{work: w, turn: make(chan struct{}), done: make(chan struct{})}
	s.jobs[w.file] = j
	s.pending[w.source]++
	s.queue = append(s.queue, j)
	s.next()
	s.wg.Add(1)
	go s.run(j)
	return j
}

// next gives waiting jobs their turns, in the order they came: one job at a
// time reads an original, and no more jobs run than the one taking its turn
// allows. Every media root beside the first adds a place to those, and the
// jobs of one root hold no more than the job allows, so that a root that hangs
// does not take them all. A job whose original is being read, or whose root
// has its places taken, waits without holding up those behind it; one that has
// to wait for a place does. The caller holds s.mu.
func (s *SubtitleJobs) next() {
	further := storage.Further()
	waiting := s.queue[:0]
	for i, j := range s.queue {
		root, most := storage.Root(j.work.source), max(1, j.work.atOnce)
		if s.reading[j.work.source] || further > 0 && s.ofRoot[root] >= most {
			waiting = append(waiting, j)
			continue
		}
		if s.running >= most+further {
			waiting = append(waiting, s.queue[i:]...)
			break
		}
		s.reading[j.work.source] = true
		s.running++
		s.ofRoot[root]++
		close(j.turn)
	}
	clear(s.queue[len(waiting):])
	s.queue = waiting
}

// run waits for j's turn, makes its document and ends it.
func (s *SubtitleJobs) run(j *subtitleJob) {
	defer s.wg.Done()
	w := j.work
	select {
	case <-j.turn:
	case <-s.ctx.Done():
	}
	err := s.ctx.Err()
	if err == nil {
		t0 := time.Now()
		// The job before this one may have made it.
		if !cachedDocument(w.file) {
			ctx, cancel := context.WithTimeout(s.ctx, w.limit+liveGrace)
			err = w.make(ctx)
			cancel()
		}
		if d := time.Since(t0); d > s.wait {
			// No request may be left to hear of it.
			log.Printf("subtitle %s: job ended after %s: %v", w.label, d.Round(time.Second), err)
		}
	}
	// A job the shutdown ended did not fail: it is to be asked for again.
	// After a shutdown no turn is given, so what it held stays held.
	shut := s.ctx.Err() != nil
	if err != nil && shut {
		err = errSubtitlePending
	}
	s.mu.Lock()
	delete(s.jobs, w.file)
	if s.pending[w.source]--; s.pending[w.source] == 0 {
		delete(s.pending, w.source)
	}
	if !shut {
		delete(s.reading, w.source)
		s.running--
		s.ofRoot[storage.Root(w.source)]--
		s.next()
	}
	s.mu.Unlock()
	j.err = err
	close(j.done)
}

// subtitleLater answers a request whose document is not there yet.
func subtitleLater(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", strconv.Itoa(int(subtitleRetryAfter/time.Second)))
	http.Error(w, "subtitle extract busy", http.StatusServiceUnavailable)
}
