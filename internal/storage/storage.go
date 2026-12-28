// Package storage reads the media roots with a limit. A root can be a volume
// of its own, on a server of its own: while that server is away a call on it
// waits, for as long as it is away, and gives no error. Such a call is given
// up after the limit (ErrAway) and left to come back by itself, and of each
// root no more than MostHeld calls run at once, so that one root keeps
// nothing from the others.
//
// The limit is one call's: a file is read in calls of at most chunk bytes, so
// a read that is slow but goes on is never given up.
package storage

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrAway is a root that did not answer within the limit, or has MostHeld
// calls that did not. Its text is the reason a request is refused with.
var ErrAway = errors.New("storage-away")

// MostHeld bounds the calls of one root that run at once, and so those that
// do not come back.
const MostHeld = 16

// limit is how long a call may take.
var limit = func() *atomic.Int64 {
	v := new(atomic.Int64)
	v.Store(int64(10 * time.Second))
	return v
}()

// Limit is how long a call may take.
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

// root is what is known of one root's calls.
type root struct {
	path  string
	slots chan struct{} // one for every call that runs

	mu       sync.Mutex
	late     int            // calls that are over the limit and not back
	lateAt   map[string]int // and how many of them each file has
	returned time.Time      // when a call last came back
	shares   map[string]chan struct{}
}

func newRoot(path string) *root {
	return &root{path: path, slots: make(chan struct{}, MostHeld), lateAt: map[string]int{}, shares: map[string]chan struct{}{}}
}

// registry is the roots as SetRoots named them.
var registry = struct {
	sync.RWMutex
	roots   []*root
	aliases map[string]*root // a root's folder with its links followed
	several bool             // more than one media root
	rest    *root            // every path under none of them
}{rest: newRoot("")}

// SetRoots names the folders calls are counted for: the media roots, and
// other folders read besides them. It forgets what was known of each.
func SetRoots(media []string, other ...string) {
	registry.Lock()
	defer registry.Unlock()
	registry.roots, registry.aliases = nil, map[string]*root{}
	registry.rest, registry.several = newRoot(""), len(media) > 1
	for _, path := range append(append([]string{}, media...), other...) {
		registry.roots = append(registry.roots, newRoot(filepath.Clean(path)))
	}
}

// direct reports whether a call on path is the plain one: with one media root
// there is no other to keep free, and nothing here stands between the server
// and its files.
func direct(path string) bool {
	if _, several := Root(path); several {
		return false
	}
	if hook := before.Load(); hook != nil {
		(*hook)(path)
	}
	return true
}

// Alias notes that the root at path is the folder real once its links are
// followed: a file named by that folder is the root's.
func Alias(real, path string) {
	registry.Lock()
	defer registry.Unlock()
	clean := filepath.Clean(path)
	for _, r := range registry.roots {
		if r.path == clean && real != clean {
			if registry.aliases == nil {
				registry.aliases = map[string]*root{}
			}
			registry.aliases[real] = r
		}
	}
}

// rootOf is the root path lies under, by its name alone: the innermost.
func rootOf(path string) *root {
	clean := filepath.Clean(path)
	under := func(folder string) bool {
		return clean == folder || strings.HasPrefix(clean, strings.TrimSuffix(folder, "/")+"/")
	}
	registry.RLock()
	defer registry.RUnlock()
	found, length := registry.rest, -1
	for _, r := range registry.roots {
		if len(r.path) > length && under(r.path) {
			found, length = r, len(r.path)
		}
	}
	for folder, r := range registry.aliases {
		if len(folder) > length && under(folder) {
			found, length = r, len(folder)
		}
	}
	return found
}

// Root is the root path lies under, "" for none, and whether there are
// several media roots.
func Root(path string) (string, bool) {
	r := rootOf(path)
	registry.RLock()
	defer registry.RUnlock()
	return r.path, registry.several
}

// Stalled reports whether a call on the root of path is over the limit and not
// back: work nobody waits for leaves that root alone meanwhile.
func Stalled(path string) bool {
	if _, several := Root(path); !several {
		return false
	}
	r := rootOf(path)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.late > 0
}

// Share takes a place for the root of path in the pool name of size places:
// with several media roots one root takes all of them but one, so that a root
// that hangs never fills the pool. With one root, or a pool of one, it takes
// nothing.
func Share(ctx context.Context, name string, size int, path string) (release func(), err error) {
	if _, several := Root(path); !several || size < 2 {
		return func() {}, nil
	}
	r := rootOf(path)
	r.mu.Lock()
	places := r.shares[name]
	if places == nil {
		places = make(chan struct{}, size-1)
		r.shares[name] = places
	}
	r.mu.Unlock()
	select {
	case places <- struct{}{}:
		return func() { <-places }, nil
	case <-ctx.Done():
		return func() {}, ctx.Err()
	}
}

// running is one call of a root.
type running struct {
	path       string
	late, back bool
}

// take waits for one of the root's places. The wait is given up (ErrAway) when
// the file has a call over the limit, when every place has, and when no call
// of the root came back for as long as the limit.
func (r *root) take(ctx context.Context, path string, limit time.Duration) error {
	r.mu.Lock()
	away := r.lateAt[path] > 0 || r.late >= MostHeld
	r.mu.Unlock()
	if away {
		return ErrAway
	}
	select {
	case r.slots <- struct{}{}:
		return nil
	default:
	}
	since := time.Now()
	t := time.NewTimer(limit)
	defer t.Stop()
	for {
		select {
		case r.slots <- struct{}{}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			r.mu.Lock()
			last := r.returned
			r.mu.Unlock()
			if last.Before(since) {
				last = since
			}
			if d := time.Until(last.Add(limit)); d > 0 {
				t.Reset(d) // the root answers: the calls before are slow
				continue
			}
			return ErrAway
		}
	}
}

// overdue counts c, which is over the limit.
func (r *root) overdue(c *running) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.back {
		return
	}
	c.late = true
	if r.late == 0 {
		log.Printf("storage: no answer within %v for %s", Limit(), c.path)
	}
	r.late++
	r.lateAt[c.path]++
}

// done gives c's place back.
func (r *root) done(c *running) {
	r.mu.Lock()
	c.back, r.returned = true, time.Now()
	if c.late {
		if r.lateAt[c.path]--; r.lateAt[c.path] == 0 {
			delete(r.lateAt, c.path)
		}
		if r.late--; r.late == 0 {
			log.Printf("storage: every call that was given up has come back (%s)", c.path)
		}
	}
	r.mu.Unlock()
	<-r.slots
}

// Do is call's answer, or ErrAway when the root of path does not give one
// within the limit. The call then goes on and keeps its place until it comes
// back; what it opened is closed. ctx ending gives the call up the same way
// and says nothing of the storage.
//
// call must not write anywhere but into what it returns: it may still run
// when Do has returned.
func Do[T any](ctx context.Context, path string, call func() (T, error)) (T, error) {
	var zero T
	refuse := func(err error) (T, error) {
		if errors.Is(err, ErrAway) {
			err = &os.PathError{Op: "read", Path: path, Err: ErrAway}
		}
		return zero, err
	}
	r, wait := rootOf(path), Limit()
	if err := r.take(ctx, path, wait); err != nil {
		return refuse(err)
	}
	type answer struct {
		v   T
		err error
	}
	c := &running{path: path}
	over := make(chan struct{})
	timer := time.AfterFunc(wait, func() {
		r.overdue(c)
		close(over)
	})
	var mu sync.Mutex
	var left bool // the caller has gone
	back := make(chan answer, 1)
	go func() {
		if hook := before.Load(); hook != nil {
			(*hook)(path)
		}
		v, err := call()
		timer.Stop()
		r.done(c)
		mu.Lock()
		defer mu.Unlock()
		if left {
			if closer, ok := any(v).(io.Closer); ok {
				_ = closer.Close()
			}
			return
		}
		back <- answer{v, err}
	}()
	var err error
	select {
	case a := <-back:
		return a.v, a.err
	case <-over:
		err = ErrAway
	case <-ctx.Done():
		err = ctx.Err()
	}
	mu.Lock()
	defer mu.Unlock()
	select {
	case a := <-back: // it came back meanwhile
		return a.v, a.err
	default:
		left = true
		return refuse(err)
	}
}
