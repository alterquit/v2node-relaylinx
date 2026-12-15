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
