package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"runtime/debug"
	"syscall"
	"time"
)

// A call that is over the limit is refused to who waits for it and goes on. So
// does a call whose last caller leaves once it has had its slot for a tenth of
// the limit, and it counts as refused: a player gives a request up and asks
// again. Such a call is not wasted: one flight runs per file and kind of call,
// who asks for the same joins it, and one that lands after a refusal is kept
// for whoever was refused to ask again: what it brought, or that the file is
// not there, and no other error. A player that tries again within seconds so
// gets what its first try was too early for.

var (
	// keepLate is how long a flight that landed after a refusal is kept: longer
	// than a player's tries of the few calls one answer needs. (Variables for
	// the tests.)
	keepLate = time.Minute
	// keepBytes bounds what a root's kept flights hold of files.
	keepBytes int64 = 128 << 20
)

// flight is a call under way, or work that makes calls of its own, with
// everybody who waits for it. v and err are what it brought once done is
// closed.
type flight struct {
	done chan struct{}
	v    any
	err  error

	call *call              // nil for work
	ctx  context.Context    // ends when nobody wants it any more
	stop context.CancelFunc // ends it

	// under the root's mu
	waiting int
	refused bool // somebody was refused it, and will ask again
}

// newFlight is a flight of the call c (nil: of work), with ctx's values.
func newFlight(ctx context.Context, c *call) *flight {
	f := &flight{done: make(chan struct{}), call: c}
	f.ctx, f.stop = context.WithCancel(context.WithoutCancel(ctx))
	return f
}

// ask is what do brings back of the file at path: joined to the flight of the
// same op, else on one of its own. look: it only asks whether the root answers,
// so it waits for a slot when all are over the limit, and is not kept.
func ask[T any](ctx context.Context, op, path string, look bool, do func(ctx context.Context, r *root, c *call) (T, error)) (T, error) {
	var none T
	if err := ctx.Err(); err != nil {
		return none, err // who has left has nothing read for it
	}
	r, c := rootOf(path), newCall(path)
	c.look = look
	made := newFlight(ctx, c)
	f := r.join(op+" "+path, made, func() (any, error) {
		if err := r.take(made.ctx, c, Limit(), look); err != nil {
			return nil, err
		}
		defer r.done(c)
		calling(path)
		v, err := do(made.ctx, r, c)
		return v, r.there(c, err)
	})
	if err := r.await(ctx, f, path); err != nil {
		return none, err
	}
	v, _ := f.v.(T)
	if errors.Is(f.err, ErrAway) {
		return none, r.away(path)
	}
	return v, f.err
}

// join is the flight called key: the one under way or kept, else made, which
// run then flies.
func (r *root) join(key string, made *flight, run func() (any, error)) *flight {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f := r.flights[key]; f != nil && key != "" {
		f.waiting++
		return f
	}
	made.waiting = 1
	if key != "" {
		r.flights[key] = made
	}
	go func() {
		defer func() {
			if p := recover(); p != nil {
				log.Printf("storage: %s: panic: %v\n%s", key, p, debug.Stack())
				r.land(key, made, nil, fmt.Errorf("panic: %v", p))
			}
		}()
		v, err := run()
		r.land(key, made, v, err)
	}()
	return made
}

// land ends f with what it brought, and keeps it when somebody was refused it:
// a result, or that the file is not there. Any other error may be over by the
// next ask.
func (r *root) land(key string, f *flight, v any, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f.v, f.err = v, err
	close(f.done)
	got, _ := v.(read)
	size := int64(len(got.bytes))
	forget := func(key string, f *flight) {
		if r.flights[key] == f {
			delete(r.flights, key)
		}
	}
	failed := err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)
	if f.call == nil || f.call.look || !f.refused || failed || r.kept+size > keepBytes {
		forget(key, f)
		return
	}
	// A cache that holds the file now asks for its stat: the read knows it.
	stat := &flight{done: f.done, v: got.st, call: f.call, stop: func() {}}
	statKey := "stat " + f.call.path
	if got.st != nil && r.flights[statKey] == nil {
		r.flights[statKey] = stat
	}
	r.kept += size
	time.AfterFunc(keepLate, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.kept -= size
		forget(key, f)
		forget(statKey, stat)
	})
}

// await waits until f is done: nil, ctx's error, or ErrAway when its call is
// over the limit. A flight that nobody waits for any more, and nobody was
// refused, is ended, unless its call has had its slot for a tenth of the limit:
// then it goes on and counts as refused. Work has no call and is ended.
func (r *root) await(ctx context.Context, f *flight, path string) error {
	err := r.wait(ctx, f.done, f.call, path)
	if err == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f.waiting--
	f.refused = f.refused || errors.Is(err, ErrAway)
	if c := f.call; f.waiting == 0 && c != nil && !c.queued && time.Since(c.began) >= Limit()/10 {
		f.refused = true
	}
	if f.waiting == 0 && !f.refused {
		f.stop()
		for key, x := range r.flights {
			if x == f {
				delete(r.flights, key)
			}
		}
	}
	return err
}

// wait waits until done is closed, for as long as the calls it depends on come
// back within the limit: c, or without one every call on the file at path.
func (r *root) wait(ctx context.Context, done <-chan struct{}, c *call, path string) error {
	joined := time.Now()
	t := time.NewTimer(Limit())
	defer t.Stop()
	for {
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			select {
			case <-done:
				return nil
			default:
			}
			d := r.left(c, path, joined)
			if d <= 0 {
				return r.away(path)
			}
			t.Reset(d)
		}
	}
}

// left is how much longer who waits since joined waits for the call own, or
// without one for the calls on the file at path: the limit from when it began,
// or from when the wait did.
func (r *root) left(own *call, path string, joined time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := Limit()
	for c := range r.out {
		if own != nil && c != own || own == nil && (c.path != path || c.look) {
			continue
		}
		from := later(c.since, joined)
		if c.queued {
			from = later(from, r.returned)
		}
		d = min(d, Limit()-time.Since(from))
	}
	return d
}

// Wait waits until done is closed: work that reads the file at path, which
// goes on without who waits. It gives up with ctx, or (ErrAway) when a call on
// that file is over the limit. With one media root only ctx ends it.
func Wait(ctx context.Context, path string, done <-chan struct{}) error {
	if Further() == 0 {
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return rootOf(path).wait(ctx, done, nil, path)
}

// Once is what work brings back, which reads the file at path: waited for as
// Wait does, one at a time for each key ("": none is joined). Work whose caller
// was refused goes on, and keeps what it makes where who asks next finds it;
// its context ends when its callers have left. With one media root it is work.
func Once[T any](ctx context.Context, path, key string, work func(ctx context.Context) (T, error)) (T, error) {
	if Further() == 0 {
		return work(ctx)
	}
	var none T
	r := rootOf(path)
	if key != "" {
		key = "work " + key
	}
	made := newFlight(ctx, nil)
	f := r.join(key, made, func() (any, error) { return work(made.ctx) })
	if err := r.await(ctx, f, path); err != nil {
		return none, err
	}
	v, _ := f.v.(T)
	return v, f.err
}
