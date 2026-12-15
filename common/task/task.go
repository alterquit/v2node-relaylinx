package task

import (
	"context"
	"errors"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

// maxConsecutiveTimeouts is how many runs in a row may time out before the
// task asks for a full reload. A single slow panel response no longer restarts
// the whole core (which drops every user's connections).
const maxConsecutiveTimeouts = 3

type Task struct {
	Name     string
	Interval time.Duration
	Execute  func(context.Context) error
	Access   sync.RWMutex
	Running  bool
	ReloadCh chan struct{}
	Stop     chan struct{}

	timeouts int
}

func (t *Task) Start(first bool) error {
	t.Access.Lock()
	if t.Running {
		t.Access.Unlock()
		return nil
	}
	if t.Interval <= 0 {
		t.Interval = time.Minute
	}
	t.Running = true
	t.Stop = make(chan struct{})
	stop := t.Stop
	t.Access.Unlock()
	go func() {
		timer := time.NewTimer(t.Interval)
		defer timer.Stop()
		if first {
			t.run()
		}
		for {
			timer.Reset(t.Interval)
			select {
			case <-timer.C:
			case <-stop:
				return
			}
			select {
			case <-stop:
				return
			default:
			}
			t.run()
		}
	}()
	return nil
}

// run executes the task once. Errors are logged and the schedule continues:
// previously any error ended the loop for good (e.g. certificate renewal or
// user sync silently stopped until the next restart).
func (t *Task) run() {
	if err := t.ExecuteWithTimeout(); err != nil {
		log.Errorf("Task %s execution error: %v", t.Name, err)
	}
}

func (t *Task) ExecuteWithTimeout() error {
	ctx, cancel := context.WithTimeout(context.Background(), min(5*t.Interval, 5*time.Minute))
	defer cancel()
	done := make(chan error, 1)

	go func() {
		done <- t.Execute(ctx)
	}()

	select {
	case <-ctx.Done():
		t.timeouts++
		if t.timeouts < maxConsecutiveTimeouts {
			log.Warnf("Task %s execution timed out (%d/%d)", t.Name, t.timeouts, maxConsecutiveTimeouts)
			return nil
		}
		t.timeouts = 0
		log.Errorf("Task %s timed out %d times in a row, reloading", t.Name, maxConsecutiveTimeouts)
		if t.ReloadCh != nil {
			select {
			case t.ReloadCh <- struct{}{}:
			default:
			}
		}
		return nil
	case err := <-done:
		t.timeouts = 0
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil
		}
		return err
	}
}

func (t *Task) safeStop() {
	t.Access.Lock()
	if t.Running {
		t.Running = false
		close(t.Stop)
	}
	t.Access.Unlock()
}

func (t *Task) Close() {
	t.safeStop()
	log.Debugf("Task %s stopped", t.Name)
}
