package task

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
)

func TestTaskKeepsRunningAfterError(t *testing.T) {
	var runs atomic.Int32
	tk := &Task{
		Name:     "t",
		Interval: 20 * time.Millisecond,
		Execute: func(context.Context) error {
			runs.Add(1)
			return errors.New("boom")
		},
	}
	tk.Start(true)
	time.Sleep(150 * time.Millisecond)
	tk.Close()
	if n := runs.Load(); n < 3 {
		t.Fatalf("task stopped after an error: %d runs", n)
	}
}

func TestTimeoutReloadsOnlyAfterRepeats(t *testing.T) {
	reload := make(chan struct{}, 1)
	tk := &Task{
		Name:     "slow",
		Interval: 2 * time.Millisecond, // timeout = 10ms
		ReloadCh: reload,
		Execute: func(ctx context.Context) error {
			<-ctx.Done()
			time.Sleep(5 * time.Millisecond)
			return nil
		},
	}
	for i := 1; i < maxConsecutiveTimeouts; i++ {
		tk.ExecuteWithTimeout()
		select {
		case <-reload:
			t.Fatalf("reload requested after %d timeout(s)", i)
		default:
		}
	}
	tk.ExecuteWithTimeout()
	select {
	case <-reload:
	default:
		t.Fatal("expected reload after repeated timeouts")
	}
}

func TestCloseWaitsForTheRun(t *testing.T) {
	var over atomic.Bool
	started := make(chan struct{})
	tk := &Task{
		Name:     "t",
		Interval: time.Hour,
		Execute: func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			time.Sleep(50 * time.Millisecond)
			over.Store(true)
			return ctx.Err()
		},
	}
	tk.Start(true)
	<-started
	tk.Close()
	if !over.Load() {
		t.Fatal("Close returned while the run was going on")
	}
	if tk.timeouts != 0 {
		t.Fatal("being closed was counted as a timeout")
	}
	tk.Close() // nothing runs: returns at once
}

func TestCloseAfterLetsTheRunFinish(t *testing.T) {
	var cut atomic.Bool
	started := make(chan struct{})
	tk := &Task{
		Name:     "t",
		Interval: time.Hour,
		Execute: func(ctx context.Context) error {
			close(started)
			select {
			case <-ctx.Done():
				cut.Store(true)
			case <-time.After(100 * time.Millisecond):
			}
			return nil
		},
	}
	tk.Start(true)
	<-started
	tk.CloseAfter(5 * time.Second)
	if cut.Load() {
		t.Fatal("the run was cancelled within its grace period")
	}
}

func TestNoRunAfterClose(t *testing.T) {
	var runs atomic.Int32
	tk := &Task{Name: "t", Interval: time.Hour, Execute: func(context.Context) error { runs.Add(1); return nil }}
	tk.Start(false)
	tk.Close()
	tk.ExecuteWithTimeout()
	if runs.Load() != 0 {
		t.Fatal("a run started after Close")
	}
}

func TestTimeoutIsLogged(t *testing.T) {
	var out bytes.Buffer
	old := log.StandardLogger().Out
	log.SetOutput(&out)
	defer log.SetOutput(old)
	tk := &Task{Name: "sync", Interval: time.Minute, Execute: func(context.Context) error {
		return fmt.Errorf("Get: %w", context.DeadlineExceeded) // the panel client's own timeout
	}}
	if err := tk.ExecuteWithTimeout(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "warning") || !strings.Contains(out.String(), "sync") {
		t.Fatalf("a panel that does not answer leaves no trace: %q", out.String())
	}
}
