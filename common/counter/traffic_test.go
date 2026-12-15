package counter

import (
	"sync"
	"testing"
)

// Bytes added while the reporter drains must never be lost.
func TestDrainConcurrent(t *testing.T) {
	c := NewTrafficCounter()
	const writers, perWriter = 8, 20000
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var drainedUp, drainedDown int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				u, d := c.GetCounter("u").Drain()
				drainedUp += u
				drainedDown += d
				return
			default:
				u, d := c.GetCounter("u").Drain()
				drainedUp += u
				drainedDown += d
			}
		}
	}()
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWriter; j++ {
				c.Tx("u", 1)
				c.Rx("u", 2)
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-done
	if drainedUp != writers*perWriter || drainedDown != 2*writers*perWriter {
		t.Fatalf("lost traffic: up=%d down=%d", drainedUp, drainedDown)
	}
}

func TestTakeAndRestore(t *testing.T) {
	c := NewTrafficCounter()
	c.Tx("u", 5)
	c.Rx("u", 7)
	s := c.GetCounter("u")
	u, d := s.Drain()
	s.Restore(u, d)
	if up, down := c.Take("u"); up != 5 || down != 7 {
		t.Fatalf("Take = %d/%d", up, down)
	}
	if c.Len() != 0 {
		t.Fatal("Take must remove the counter")
	}
}
