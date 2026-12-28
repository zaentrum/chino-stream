package storage

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"time"
)

// A tool that reads a file of a root that hangs waits with it, and only a kill
// ends it. How long a tool runs says nothing of the storage, so while one runs
// the server opens its input again and again: only an open that is not
// answered within the limit ends the tool.

// Watch watches the tool p, which reads the file at path: it kills p when the
// root does not answer. stop, to be called once p has ended, ends the watch
// and returns ErrAway when the root did not answer. A tool that ctx's deadline
// ended is judged by the open under way, which stop waits for. No path ("") is
// not watched.
func Watch(ctx context.Context, p *os.Process, path string) (stop func() error) {
	if _, several := Root(path); path == "" || !several {
		return func() error { return nil }
	}
	wait := Limit()
	ended := make(chan struct{})
	away := make(chan error, 1) // closed when the watch is over
	go func() {
		defer close(away)
		t := time.NewTimer(wait / 10) // most tools have ended by then
		defer t.Stop()
		for {
			select {
			case <-ended:
				return
			case <-t.C:
			}
			if err := Reach(context.Background(), path); errors.Is(err, ErrAway) {
				away <- err // before the kill: it ends the caller's wait
				_ = p.Kill()
				return
			}
			t.Reset(wait / 2)
		}
	}()
	return func() error {
		close(ended)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return <-away
		}
		select {
		case err := <-away:
			return err
		default:
			return nil
		}
	}
}

// Run is cmd.Run for a tool that reads the file at path, watched (Watch). A
// run that failed on a root that did not answer returns ErrAway.
func Run(ctx context.Context, cmd *exec.Cmd, path string) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	stop := Watch(ctx, cmd.Process, path)
	err := cmd.Wait()
	if away := stop(); away != nil && err != nil {
		return away
	}
	return err
}
