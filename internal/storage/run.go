package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// A tool that reads a file of a root that hangs waits with it, and only a kill
// ends it. How long a tool runs says nothing of the storage, so while one runs
// the server opens its input again and again, and ends it only when the root
// is away: awayLooks looks in a row without an answer.

// Run is cmd.Run for a tool that reads the file at path, started told of its
// process (nil: nobody is). With several media roots a run whose root is away
// is ended, and is ErrAway. path "" is a tool that reads no file of a root.
func Run(ctx context.Context, cmd *exec.Cmd, path string, started func(*os.Process)) error {
	watched := path != "" && Further() > 0
	said := &gate{}
	if watched {
		cmd.Stdout, cmd.Stderr = said.of(cmd.Stdout), said.of(cmd.Stderr)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if started != nil {
		started(cmd.Process)
	}
	if !watched {
		return cmd.Wait()
	}
	return waitWatched(ctx, cmd, path, said)
}

// waitWatched is cmd.Wait with the root of path watched. A kill does not end a
// process whose read the kernel does not give up: after one it is waited for
// as long as the limit, and then left to end by itself, what it says after
// that heard by nobody.
func waitWatched(ctx context.Context, cmd *exec.Cmd, path string, said *gate) error {
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	over := make(chan struct{})
	verdict := make(chan error, 1)
	go func() { verdict <- watch(path, over) }()

	killed := func() error {
		t := time.NewTimer(Limit())
		defer t.Stop()
		select {
		case err := <-ended:
			return err
		case <-t.C:
			said.shut()
			return fmt.Errorf("%s was killed and has not ended", cmd.Path)
		}
	}
	var err, away error
	select {
	case err = <-ended:
	case away = <-verdict:
		if cmd.Cancel != nil {
			_ = cmd.Cancel()
		} else {
			_ = cmd.Process.Kill()
		}
		err = killed()
	case <-ctx.Done(): // which kills it
		err = killed()
	}
	close(over)
	if away == nil && err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// Its time was over: the look under way tells whether for its root.
		away = <-verdict
	}
	if away != nil && err != nil {
		return away
	}
	return err
}

// watch looks again and again whether the root of path answers, until over is
// closed: the last look's answer then, and before that ErrAway once the root
// is away.
func watch(path string, over <-chan struct{}) error {
	t := time.NewTimer(Limit() / 10) // most tools have ended by then
	defer t.Stop()
	for unanswered := 0; ; {
		select {
		case <-over:
			return nil
		case <-t.C:
		}
		if answers(path) {
			unanswered = 0
			t.Reset(Limit() / 2)
			continue
		}
		unanswered++
		away := &os.PathError{Op: "read", Path: path, Err: ErrAway}
		select {
		case <-over:
			return away
		default:
		}
		if unanswered == awayLooks {
			return away
		}
		t.Reset(0)
	}
}

// gate passes on what a tool writes until it is shut.
type gate struct {
	mu     sync.Mutex
	closed bool
}

// of is w behind the gate; nothing, or a file the tool writes itself, is as it
// was.
func (g *gate) of(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	if f, ok := w.(*os.File); ok {
		return f
	}
	return gated{g, w}
}

func (g *gate) shut() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
}

type gated struct {
	gate *gate
	w    io.Writer
}

func (g gated) Write(p []byte) (int, error) {
	g.gate.mu.Lock()
	defer g.gate.mu.Unlock()
	if g.gate.closed {
		return 0, os.ErrClosed
	}
	return g.w.Write(p)
}
