// Package storage reads the media roots. A further root is a volume of its own,
// on a server of its own: while that server is away a call on it waits, for as
// long as it is away, and gives no error. With several roots every call here
// therefore has a limit (ErrAway), and of each root no more than MostHeld run
// at once, so that one root keeps nothing from the others.
//
// A storage that is only slow is not away. A call over the limit goes on: who
// asks for the same meanwhile joins it, and what it brings back late is kept
// for who asks next (flight.go). Work that goes on by itself waits for a call
// awayLooks times as long, and only then is the root away to it (read.go,
// run.go).
//
// With one media root there is no other to keep free: every function is the
// plain call of the os package.
package storage

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrAway is a root that did not answer. Its text is the reason a request is
// refused with.
var ErrAway = errors.New("storage-away")

// MostHeld bounds the calls of one root that run at once, and so those that
// do not come back.
const MostHeld = 16

// awayLooks is how many limits in a row pass without an answer before a root
// is away to the work that reads it: a running ffmpeg, the scan of a file.
const awayLooks = 3

// Mark is the file each media root's own storage has at its top: a further
// root without it is not there, whatever its folder answers.
const Mark = ".storage.json"

// limit is how long a request waits for a call.
var limit = func() *atomic.Int64 {
	v := new(atomic.Int64)
	v.Store(int64(10 * time.Second))
	return v
}()

// Limit is how long a request waits for a call.
func Limit() time.Duration { return time.Duration(limit.Load()) }

// SetLimit changes the limit until restore is called (tests shorten it).
func SetLimit(d time.Duration) (restore func()) {
	was := limit.Swap(int64(d))
	return func() { limit.Store(was) }
}

// before runs before each call, in the call (tests hang it there).
var before atomic.Pointer[func(path string)]

// SetBefore has hook run before every call, as a part of it, until restore is
// called: a test stands in a storage that does not answer.
func SetBefore(hook func(path string)) (restore func()) {
	before.Store(&hook)
	return func() { before.Store(nil) }
}

func calling(path string) {
	if hook := before.Load(); hook != nil {
		(*hook)(path)
	}
}

// root is what is known of one root's calls.
type root struct {
	path    string
	further bool          // not the first media root: it has a mark
	slots   chan struct{} // one for every call that runs

	mu       sync.Mutex
	out      map[*call]struct{} // the calls that run or wait for a slot
	returned time.Time          // when a call last came back
	quiet    bool               // it was said that the root does not answer
	flights  map[string]*flight
	kept     int64 // the bytes of the flights kept
	shares   map[string]chan struct{}
}

func newRoot(path string, further bool) *root {
	return &root{path: path, further: further, slots: make(chan struct{}, MostHeld), out: map[*call]struct{}{},
		flights: map[string]*flight{}, shares: map[string]chan struct{}{}}
}

// folder is a folder whose files are root's.
type folder struct {
	path string
	root *root
}

// registry is the roots as SetRoots named them.
var registry = struct {
	sync.RWMutex
	folders []folder
	rest    *root                    // every path under none of them
	spare   map[string]chan struct{} // of each pool, the places the further roots add
}{rest: newRoot("", false)}

// further is how many media roots there are beside the first.
var further atomic.Int32

// SetRoots names the media roots, and the other folders read besides them,
// which are the first one's. It forgets what was known of each.
func SetRoots(media []string, other ...string) {
	registry.Lock()
	defer registry.Unlock()
	registry.folders, registry.rest, registry.spare = nil, newRoot("", false), map[string]chan struct{}{}
	for i, path := range media {
		path = filepath.Clean(path)
		registry.folders = append(registry.folders, folder{path, newRoot(path, i > 0)})
	}
	for _, path := range other {
		if len(media) > 0 {
			registry.folders = append(registry.folders, folder{filepath.Clean(path), registry.folders[0].root})
		}
	}
	further.Store(int32(max(0, len(media)-1)))
}

// Further is how many media roots there are beside the first; 0 with one.
func Further() int { return int(further.Load()) }

// direct reports whether a call on path is the plain one: with one media root.
func direct(path string) bool {
	if Further() > 0 {
		return false
	}
	calling(path)
	return true
}

// Alias notes that the root at path is the folder real once its links are
// followed: a file named by that folder is the root's.
func Alias(real, path string) {
	registry.Lock()
	defer registry.Unlock()
	clean := filepath.Clean(path)
	var of *root
	for _, f := range registry.folders {
		if f.path == real {
			return
		}
		if f.path == clean {
			of = f.root
		}
	}
	if of != nil {
		registry.folders = append(registry.folders, folder{real, of})
	}
}

// rootOf is the root path lies under, by its name alone: the innermost.
func rootOf(path string) *root {
	clean := filepath.Clean(path)
	registry.RLock()
	defer registry.RUnlock()
	found, length := registry.rest, -1
	for _, f := range registry.folders {
		if len(f.path) > length && (clean == f.path || strings.HasPrefix(clean, strings.TrimSuffix(f.path, "/")+"/")) {
			found, length = f.root, len(f.path)
		}
	}
	return found
}

// Root is the media root path is counted for, "" for none.
func Root(path string) string { return rootOf(path).path }

// Away reports whether the root of path is away to the work that reads it: a
// call on it is not back after awayLooks limits. Work nobody waits for leaves
// that root alone meanwhile.
func Away(path string) bool {
	return Further() > 0 && rootOf(path).late(awayLooks*Limit()) > 0
}

// late is how many calls have run for d or longer.
func (r *root) late(d time.Duration) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lateLocked(d)
}

func (r *root) lateLocked(d time.Duration) int {
	n := 0
	for c := range r.out {
		if !c.queued && time.Since(c.since) >= d {
			n++
		}
	}
	return n
}

// Place takes a place in pool, called name, for work that reads the file at
// path. Every further media root adds a place to it, and one root holds at
// most as many as the pool has: a root that hangs never fills it, and one root
// alone has what it had. While a call of the root is late, its places are
// waited for no longer than the limit (ErrAway).
func Place(ctx context.Context, name string, pool chan struct{}, path string) (release func(), err error) {
	n := Further()
	if n == 0 {
		select {
		case pool <- struct{}{}:
			return func() { <-pool }, nil
		case <-ctx.Done():
			return func() {}, ctx.Err()
		}
	}
	r := rootOf(path)
	own, spare := r.share(name, cap(pool)), spareOf(name, n)
	t := time.NewTicker(Limit())
	defer t.Stop()
	for held := false; !held; {
		select {
		case own <- struct{}{}:
			held = true
		case <-ctx.Done():
			return func() {}, ctx.Err()
		case <-t.C:
			if r.late(Limit()) > 0 {
				return func() {}, r.away(path)
			}
		}
	}
	select {
	case pool <- struct{}{}:
		return func() { <-pool; <-own }, nil
	case spare <- struct{}{}:
		return func() { <-spare; <-own }, nil
	case <-ctx.Done():
		<-own
		return func() {}, ctx.Err()
	}
}

func (r *root) share(name string, size int) chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.shares[name] == nil {
		r.shares[name] = make(chan struct{}, size)
	}
	return r.shares[name]
}

func spareOf(name string, size int) chan struct{} {
	registry.Lock()
	defer registry.Unlock()
	if registry.spare[name] == nil {
		registry.spare[name] = make(chan struct{}, size)
	}
	return registry.spare[name]
}

// call is one call of a root, or several in a row that count as one: a file
// read chunk by chunk.
type call struct {
	path   string
	since  time.Time // when it began what it waits for now
	queued bool      // that is a slot
	look   bool      // it only asks whether the root answers
	began  time.Time // when it got its slot
}

func newCall(path string) *call { return &call{path: path, since: time.Now(), queued: true} }

// take waits for a slot for c. The wait is given up (ErrAway) when no call of
// the root came back for as long as patience, and, unless c is patient, at
// once when every slot has a call that is over the limit.
func (r *root) take(ctx context.Context, c *call, wait time.Duration, patient bool) error {
	r.mu.Lock()
	if !patient && r.lateLocked(Limit()) >= MostHeld {
		r.mu.Unlock()
		return ErrAway
	}
	r.out[c] = struct{}{}
	r.mu.Unlock()
	give := func(err error) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.out, c)
		return err
	}
	began := time.Now()
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return give(err)
		}
		select {
		case r.slots <- struct{}{}:
			r.mu.Lock()
			c.queued, c.since = false, time.Now()
			c.began = c.since
			r.mu.Unlock()
			return nil
		case <-ctx.Done():
		case <-t.C:
			r.mu.Lock()
			last := later(began, r.returned)
			r.mu.Unlock()
			d := wait - time.Since(last)
			if d <= 0 {
				return give(ErrAway)
			}
			t.Reset(d) // the root answers: the calls before are slow
		}
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// next notes that what c waited for came back, and that it calls again.
func (r *root) next(c *call) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.returned = time.Now()
	c.since = r.returned
}

// done gives c's slot back.
func (r *root) done(c *call) {
	r.mu.Lock()
	r.returned = time.Now()
	delete(r.out, c)
	if r.quiet && r.lateLocked(Limit()) == 0 {
		r.quiet = false
		log.Printf("storage: every call that was given up has come back (%s)", c.path)
	}
	r.mu.Unlock()
	<-r.slots
}

// away is the refusal of the file at path. The first one of a root is logged.
func (r *root) away(path string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.quiet {
		r.quiet = true
		log.Printf("storage: no answer within %v for %s", Limit(), path)
	}
	return &os.PathError{Op: "read", Path: path, Err: ErrAway}
}

// there is err, what c's call on its file came back with, unless it is a
// missing file of a further root whose mark is missing too: then the root is
// not there (its volume is not mounted, or empty), and nothing is known of the
// file.
func (r *root) there(c *call, err error) error {
	if !r.further || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	mark := filepath.Join(r.path, Mark)
	r.next(c)
	calling(mark)
	if _, merr := os.Stat(mark); merr != nil {
		return ErrAway
	}
	return err
}
