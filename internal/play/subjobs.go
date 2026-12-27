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
	// subtitlePending bounds the jobs running and waiting for their turn.
	subtitlePending = 64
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
	reading map[string]bool         // the files a job reads now
	running int
	ended   chan struct{} // closed, and made anew, when a running job ends
}

// subtitleJob is one document being made.
type subtitleJob struct {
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
		jobs: map[string]*subtitleJob{}, reading: map[string]bool{}, ended: make(chan struct{})}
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
	if len(s.jobs) >= subtitlePending {
		return nil
	}
	j := &subtitleJob{done: make(chan struct{})}
	s.jobs[w.file] = j
	s.wg.Add(1)
	go s.run(j, w)
	return j
}

// run waits for w's turn, makes its document and ends its job.
func (s *SubtitleJobs) run(j *subtitleJob, w subtitleWork) {
	defer s.wg.Done()
	err := s.turn(w)
	if err == nil {
		t0 := time.Now()
		// The job before this one may have made it.
		if !cachedDocument(w.file) {
			ctx, cancel := context.WithTimeout(s.ctx, w.limit+liveGrace)
			err = w.make(ctx)
			cancel()
		}
		s.mu.Lock()
		delete(s.reading, w.source)
		s.running--
		close(s.ended)
		s.ended = make(chan struct{})
		s.mu.Unlock()
		if d := time.Since(t0); d > s.wait {
			// No request may be left to hear of it.
			log.Printf("subtitle %s: job ended after %s: %v", w.label, d.Round(time.Second), err)
		}
	}
	// A job the shutdown ended did not fail: it is to be asked for again.
	if err != nil && s.ctx.Err() != nil {
		err = errSubtitlePending
	}
	s.mu.Lock()
	delete(s.jobs, w.file)
	s.mu.Unlock()
	j.err = err
	close(j.done)
}

// turn waits until no job reads w's source and fewer than w.atOnce jobs run.
func (s *SubtitleJobs) turn(w subtitleWork) error {
	for {
		s.mu.Lock()
		if err := s.ctx.Err(); err != nil {
			s.mu.Unlock()
			return err
		}
		if !s.reading[w.source] && s.running < max(1, w.atOnce) {
			s.reading[w.source] = true
			s.running++
			s.mu.Unlock()
			return nil
		}
		ended := s.ended
		s.mu.Unlock()
		select {
		case <-ended:
		case <-s.ctx.Done():
		}
	}
}

// subtitleLater answers a request whose document is not there yet.
func subtitleLater(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", strconv.Itoa(int(subtitleRetryAfter/time.Second)))
	http.Error(w, "subtitle extract busy", http.StatusServiceUnavailable)
}
