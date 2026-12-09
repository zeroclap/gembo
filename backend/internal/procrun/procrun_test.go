//go:build unix

package procrun

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestStartRunsWithOnlyTheGivenEnvironment(t *testing.T) {
	t.Setenv("PROCRUN_SECRET", "must-not-be-seen")
	p, err := Start("env", "/usr/bin/env", nil, []string{"ONLY=this"}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := WaitFor(context.Background(), 5*time.Second, func() error {
		if p.Exited() == nil {
			return errors.New("still running")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	out := p.Tail(10)
	if !strings.Contains(out, "ONLY=this") || strings.Contains(out, "must-not-be-seen") {
		t.Errorf("the process saw %q, want only what was given", out)
	}
}

func TestStopEndsAProcessThatIgnoresNothingAndKillsOneThatDoes(t *testing.T) {
	p, err := Start("sleep", "/bin/sleep", []string{"60"}, nil, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if p.Exited() != nil {
		t.Fatal("exited at once")
	}
	p.Stop(5 * time.Second)
	if p.Exited() == nil {
		t.Error("still running after Stop")
	}
	p.Stop(time.Second) // a second Stop is harmless

	ignore, err := Start("trap", "/bin/sh", []string{"-c", "trap '' TERM; while :; do sleep 1; done"}, nil, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // the trap has to be set before TERM is sent
	started := time.Now()
	ignore.Stop(500 * time.Millisecond)
	if ignore.Exited() == nil {
		t.Error("a process that ignores TERM was not killed")
	}
	if time.Since(started) > 5*time.Second {
		t.Error("Stop did not give up on TERM after the grace")
	}
}

func TestWaitFor(t *testing.T) {
	calls := 0
	if err := WaitFor(context.Background(), 5*time.Second, func() error {
		calls++
		if calls < 3 {
			return errors.New("not yet")
		}
		return nil
	}); err != nil || calls != 3 {
		t.Errorf("got %v after %d calls, want success after 3", err, calls)
	}

	boom := errors.New("boom")
	if err := WaitFor(context.Background(), 5*time.Second, func() error { return &StopWaiting{Err: boom} }); !errors.Is(err, boom) {
		t.Errorf("got %v, want the stop error", err)
	}
	if err := WaitFor(context.Background(), 250*time.Millisecond, func() error { return errors.New("never") }); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("got %v, want a timeout", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WaitFor(ctx, time.Minute, func() error { return errors.New("never") }); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want the context's error", err)
	}
}

func TestTailKeepsTheLastLinesAndCutsALongOne(t *testing.T) {
	b := &tailBuffer{max: 1 << 10}
	for i := 0; i < 100; i++ {
		_, _ = b.Write([]byte("line\n"))
	}
	_, _ = b.Write([]byte(strings.Repeat("x", 1000) + "\n"))
	got := b.lastLines(2)
	lines := strings.Split(got, "\n")
	if len(lines) != 2 || lines[0] != "line" || len([]rune(lines[1])) != 401 {
		t.Errorf("got %q", got)
	}
	if len(b.String()) > 1<<10 {
		t.Errorf("the buffer holds %d bytes, over its bound", len(b.String()))
	}
}

func TestFreePort(t *testing.T) {
	a, err := FreePort()
	if err != nil || a == 0 {
		t.Fatalf("got %d, %v", a, err)
	}
}
