// Package procrun starts and stops the processes an end-to-end run is made of,
// and keeps the tail of what each printed. It holds no policy: what to start,
// with which environment, is the caller's.
package procrun

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Proc is a process that was started.
type Proc struct {
	Name string
	cmd  *exec.Cmd
	done chan struct{}
	err  error // set before done is closed
	tail *tailBuffer
}

// Start runs bin with args and env, in dir, as its own process group. The
// environment is exactly env: nothing is inherited.
func Start(name, bin string, args, env []string, dir string) (*Proc, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Dir = dir
	tail := &tailBuffer{max: 64 << 10}
	cmd.Stdout, cmd.Stderr = tail, tail
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	p := &Proc{Name: name, cmd: cmd, done: make(chan struct{}), tail: tail}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// Exited returns a non-nil error once the process has exited.
func (p *Proc) Exited() error {
	select {
	case <-p.done:
		if p.err == nil {
			return errors.New("exited with status 0")
		}
		return p.err
	default:
		return nil
	}
}

// Stop asks the process group to terminate and kills it after grace. It is safe to
// call on a process that has already exited.
func (p *Proc) Stop(grace time.Duration) {
	select {
	case <-p.done:
		return
	default:
	}
	signalGroup(p.cmd.Process.Pid, false)
	select {
	case <-p.done:
	case <-time.After(grace):
		signalGroup(p.cmd.Process.Pid, true)
		<-p.done
	}
}

// Tail returns the last n lines the process printed, each cut to 400 bytes so
// that one huge line cannot flood a report.
func (p *Proc) Tail(n int) string { return p.tail.lastLines(n) }

// FreePort asks the kernel for an unused loopback port. There is a small window
// before the process binds it; a collision fails the run loudly.
func FreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("find a free port: %w", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// StopWaiting makes WaitFor give up at once, with Err, instead of retrying.
type StopWaiting struct{ Err error }

func (e *StopWaiting) Error() string { return e.Err.Error() }
func (e *StopWaiting) Unwrap() error { return e.Err }

// WaitFor retries fn every 100 ms until it succeeds, returns a *StopWaiting, the
// context ends or the timeout elapses.
func WaitFor(ctx context.Context, timeout time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		last := fn()
		if last == nil {
			return nil
		}
		var stop *StopWaiting
		if errors.As(last, &stop) {
			return stop.Err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s: %w", timeout, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func (t *tailBuffer) lastLines(n int) string {
	lines := strings.Split(strings.TrimRight(t.String(), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i, l := range lines {
		if len(l) > 400 {
			lines[i] = l[:400] + "…"
		}
	}
	return strings.Join(lines, "\n")
}
