package limiter

import (
	"fmt"
	"sync"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/format"
)

func TestDeviceLimit(t *testing.T) {
	Init()
	tag := "t"
	l := AddLimiter("vless", tag, []panel.UserInfo{{Id: 1, Uuid: "a", DeviceLimit: 1}}, map[int]int{1: 1})
	l.freshUntil = 0 // long after the start
	key := format.UserTag(tag, "a")
	// Panel already sees one device online for uid 1, so a new IP is rejected.
	if _, reject := l.CheckLimit(key, "1.1.1.1", true); !reject {
		t.Fatal("expected device-limit rejection")
	}
	l.SetAliveList(map[int]int{1: 0})
	if _, reject := l.CheckLimit(key, "1.1.1.1", true); reject {
		t.Fatal("first device must be accepted")
	}
	// Same IP again: fast path, accepted.
	if _, reject := l.CheckLimit(key, "::ffff:1.1.1.1", true); reject {
		t.Fatal("same device must be accepted")
	}
	// Unknown user is rejected.
	if _, reject := l.CheckLimit(format.UserTag(tag, "zzz"), "1.1.1.1", true); !reject {
		t.Fatal("unknown user must be rejected")
	}
}

func TestExpiredDynamicLimitKeepsUser(t *testing.T) {
	Init()
	l := AddLimiter("vless", "t", []panel.UserInfo{{Id: 1, Uuid: "a"}}, nil)
	if err := l.UpdateDynamicSpeedLimit("t", "a", 10, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	key := format.UserTag("t", "a")
	for i := 0; i < 2; i++ {
		if _, reject := l.CheckLimit(key, "1.1.1.1", true); reject {
			t.Fatalf("user rejected after dynamic limit expired (call %d)", i)
		}
	}
}

func TestSpeedLimitBucket(t *testing.T) {
	Init()
	l := AddLimiter("vless", "t", []panel.UserInfo{{Id: 1, Uuid: "a", SpeedLimit: 8}}, nil)
	b, reject := l.CheckLimit(format.UserTag("t", "a"), "1.1.1.1", true)
	if reject || b == nil {
		t.Fatal("expected a bucket")
	}
	if got := b.Get().Capacity(); got != 8*1000000/8 {
		t.Fatalf("bucket capacity %d", got)
	}
	l.UpdateUser("t", nil, nil, []panel.UserInfo{{Id: 1, Uuid: "a", SpeedLimit: 0}})
	if got := b.Get().Capacity(); got < 1<<30 {
		t.Fatalf("a connection that is open stays at %d bytes/s after the limit is gone", got)
	}
	if b, _ := l.CheckLimit(format.UserTag("t", "a"), "1.1.1.1", true); b != nil {
		t.Fatal("removing the limit must drop the bucket")
	}
}

// Run with -race: connection checks race with panel syncs and reports.
func TestConcurrentSyncAndCheck(t *testing.T) {
	Init()
	tag := "t"
	var users []panel.UserInfo
	for i := 1; i <= 50; i++ {
		users = append(users, panel.UserInfo{Id: i, Uuid: fmt.Sprint("u", i), DeviceLimit: 3, SpeedLimit: i % 3})
	}
	l := AddLimiter("vless", tag, users, map[int]int{})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				u := users[(i+w)%len(users)]
				l.CheckLimit(format.UserTag(tag, u.Uuid), fmt.Sprintf("10.0.%d.%d", w, i%7), true)
			}
		}(w)
	}
	for i := 0; i < 300; i++ {
		alive := map[int]int{}
		for j := 1; j <= 50; j++ {
			alive[j] = (i + j) % 4
		}
		l.SetAliveList(alive)
		u := users[i%len(users)]
		l.UpdateUser(tag, []panel.UserInfo{u}, []panel.UserInfo{u}, []panel.UserInfo{{Id: u.Id, Uuid: u.Uuid, SpeedLimit: i % 5, DeviceLimit: 2}})
		if _, err := l.GetOnlineDevice(); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
}

// The panel's online count is minutes old and holds this node's own reports,
// so a customer at the limit must not lose a device they already use.
func TestDeviceLimitKnowsItsOwnDevices(t *testing.T) {
	const tag = "t"
	users := []panel.UserInfo{{Id: 1, Uuid: "a", DeviceLimit: 2}, {Id: 2, Uuid: "b", DeviceLimit: 1}}
	var clock time.Time
	setup := func() *Limiter {
		Init()
		clock = time.Now()
		l := AddLimiter("vless", tag, users, nil)
		l.freshUntil = 0
		l.now = func() time.Time { return clock }
		return l
	}
	check := func(t *testing.T, l *Limiter, uuid, ip string, want bool) {
		t.Helper()
		if _, reject := l.CheckLimit(format.UserTag(tag, uuid), ip, true); reject == want {
			t.Errorf("%s from %s: accepted %v, want %v", uuid, ip, !reject, want)
		}
	}
	window := func(l *Limiter) { // one push interval
		clock = clock.Add(time.Minute)
		if _, err := l.GetOnlineDevice(); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("quiet for a minute", func(t *testing.T) {
		l := setup()
		check(t, l, "a", "1.1.1.1", true)
		check(t, l, "a", "2.2.2.2", true)
		window(l)
		l.SetAliveList(map[int]int{1: 2})
		check(t, l, "a", "2.2.2.2", true)
		window(l)
		clock = clock.Add(30 * time.Second)
		check(t, l, "a", "1.1.1.1", true)
		check(t, l, "a", "3.3.3.3", false) // a third device is still refused
	})
	t.Run("a third device does not come back for ever", func(t *testing.T) {
		l := setup()
		check(t, l, "a", "1.1.1.1", true)
		window(l)
		window(l)
		l.SetAliveList(map[int]int{1: 3}) // three without it
		check(t, l, "a", "1.1.1.1", false)
		l.SetAliveList(map[int]int{1: 2})
		clock = clock.Add(panelMemory)
		check(t, l, "a", "1.1.1.1", false)
	})
	t.Run("two customers behind one address", func(t *testing.T) {
		l := setup()
		check(t, l, "a", "1.1.1.1", true)
		check(t, l, "b", "1.1.1.1", true)
		window(l)
		l.SetAliveList(map[int]int{1: 2, 2: 1})
		check(t, l, "a", "1.1.1.1", true)
		check(t, l, "b", "1.1.1.1", true)
	})
	t.Run("another customer's address is not a pass", func(t *testing.T) {
		l := setup()
		check(t, l, "a", "1.1.1.1", true)
		window(l)
		l.SetAliveList(map[int]int{2: 1})
		check(t, l, "b", "1.1.1.1", false)
	})
	t.Run("reload", func(t *testing.T) {
		l := setup()
		check(t, l, "a", "1.1.1.1", true)
		window(l)
		check(t, l, "a", "2.2.2.2", true)
		DeleteLimiter(tag)
		l = AddLimiter("vless", tag, users, map[int]int{1: 2})
		l.now = func() time.Time { return clock }
		check(t, l, "a", "1.1.1.1", true)
		check(t, l, "a", "2.2.2.2", true)
		check(t, l, "a", "3.3.3.3", false)
	})
	t.Run("restart of the process", func(t *testing.T) {
		Init()
		clock = time.Now()
		l := AddLimiter("vless", tag, users, map[int]int{1: 2})
		l.now = func() time.Time { return clock }
		check(t, l, "a", "1.1.1.1", true) // the panel counts it since before the restart
		clock = clock.Add(panelMemory + time.Minute)
		check(t, l, "a", "3.3.3.3", false)
	})
	t.Run("nothing is kept for ever", func(t *testing.T) {
		l := setup()
		for i := 0; i < 100; i++ {
			check(t, l, "a", fmt.Sprintf("10.0.0.%d", i), true)
		}
		for i := 0; i < 5; i++ {
			window(l)
		}
		l.seen.Range(func(key, _ any) bool {
			t.Errorf("still holds %v", key)
			return false
		})
	})
}
