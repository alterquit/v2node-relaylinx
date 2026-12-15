package counter

import (
	"sync"
	"sync/atomic"
)

type TrafficCounter struct {
	Counters sync.Map
}

type TrafficStorage struct {
	UpCounter   atomic.Int64
	DownCounter atomic.Int64
}

func NewTrafficCounter() *TrafficCounter {
	return &TrafficCounter{}
}

func (c *TrafficCounter) GetCounter(uuid string) *TrafficStorage {
	if cts, ok := c.Counters.Load(uuid); ok {
		return cts.(*TrafficStorage)
	}
	newStorage := &TrafficStorage{}
	if cts, loaded := c.Counters.LoadOrStore(uuid, newStorage); loaded {
		return cts.(*TrafficStorage)
	}
	return newStorage
}

func (c *TrafficCounter) GetUpCount(uuid string) int64 {
	if cts, ok := c.Counters.Load(uuid); ok {
		return cts.(*TrafficStorage).UpCounter.Load()
	}
	return 0
}

func (c *TrafficCounter) GetDownCount(uuid string) int64 {
	if cts, ok := c.Counters.Load(uuid); ok {
		return cts.(*TrafficStorage).DownCounter.Load()
	}
	return 0
}

func (c *TrafficCounter) Len() int {
	length := 0
	c.Counters.Range(func(_, _ interface{}) bool {
		length++
		return true
	})
	return length
}

func (c *TrafficCounter) Reset(uuid string) {
	if cts, ok := c.Counters.Load(uuid); ok {
		cts.(*TrafficStorage).UpCounter.Store(0)
		cts.(*TrafficStorage).DownCounter.Store(0)
	}
}

func (c *TrafficCounter) Delete(uuid string) {
	c.Counters.Delete(uuid)
}

// Take removes the user's counter and returns whatever it had accumulated.
// Connections that still hold the old *TrafficStorage keep counting into it,
// but nothing reads it any more, so callers should only Take users that have
// already been removed from the inbound.
func (c *TrafficCounter) Take(uuid string) (up, down int64) {
	if cts, ok := c.Counters.LoadAndDelete(uuid); ok {
		ts := cts.(*TrafficStorage)
		return ts.UpCounter.Swap(0), ts.DownCounter.Swap(0)
	}
	return 0, 0
}

func (c *TrafficCounter) Rx(uuid string, n int) {
	cts := c.GetCounter(uuid)
	cts.DownCounter.Add(int64(n))
}

func (c *TrafficCounter) Tx(uuid string, n int) {
	cts := c.GetCounter(uuid)
	cts.UpCounter.Add(int64(n))
}

// Drain atomically moves the accumulated counts out of the storage. Unlike a
// Load followed by Store(0), bytes added concurrently are never lost.
func (s *TrafficStorage) Drain() (up, down int64) {
	return s.UpCounter.Swap(0), s.DownCounter.Swap(0)
}

// Restore adds counts back, used when a report to the panel failed.
func (s *TrafficStorage) Restore(up, down int64) {
	if up != 0 {
		s.UpCounter.Add(up)
	}
	if down != 0 {
		s.DownCounter.Add(down)
	}
}
