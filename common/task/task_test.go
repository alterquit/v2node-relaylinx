package task

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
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
