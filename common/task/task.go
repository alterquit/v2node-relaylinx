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

// closeWait is how long Close waits for a run it has cancelled to return.
const closeWait = 3 * time.Second

type Task struct {
	Name     string
	Interval time.Duration
	Execute  func(context.Context) error
	Access   sync.RWMutex
	Running  bool
	ReloadCh chan struct{}
	Stop     chan struct{}

	timeouts int
	closed   bool
	cancel   context.CancelFunc // of the latest run
	ended    chan struct{}      // closed when the latest run has returned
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
	t.closed = false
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
	ended := make(chan struct{})
	t.Access.Lock()
	if t.closed {
		t.Access.Unlock()
		return nil
	}
	t.cancel, t.ended = cancel, ended
	t.Access.Unlock()

	go func() {
		defer close(ended)
		done <- t.Execute(ctx)
	}()

	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil // by Close
		}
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
		if errors.Is(err, context.Canceled) {
			return nil
		}
		if errors.Is(err, context.DeadlineExceeded) {
			// Said here: callers pass a timeout on without logging it.
			log.Warnf("Task %s: no answer in time, trying again at the next interval", t.Name)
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
	t.closed = true
	t.Access.Unlock()
}

// Close stops the task and cancels a run in progress. It returns when that
// run is over, so the caller can take away what the run was using.
func (t *Task) Close() { t.CloseAfter(0) }

// CloseAfter is Close for a task that must not be cut off halfway: a run in
// progress gets this long to finish before it is cancelled.
func (t *Task) CloseAfter(grace time.Duration) {
	t.safeStop()
	t.Access.RLock()
	cancel, ended := t.cancel, t.ended
	t.Access.RUnlock()
	if ended != nil {
		if grace > 0 {
			select {
			case <-ended:
			case <-time.After(grace):
			}
		}
		cancel()
		select {
		case <-ended:
		case <-time.After(closeWait):
			log.Warnf("Task %s is still running after it was stopped", t.Name)
		}
	}
	log.Debugf("Task %s stopped", t.Name)
}
