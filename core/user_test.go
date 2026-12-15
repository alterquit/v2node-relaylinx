package core

import (
	"testing"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/format"
	"github.com/wyx2685/v2node/core/app/dispatcher"
)

func newTestCore() *V2Core {
	return &V2Core{
		users:      &UserMap{uidMap: map[string]int{}},
		dispatcher: &dispatcher.DefaultDispatcher{},
	}
}

func sum(ts []panel.UserTraffic) (up, down int64) {
	for _, t := range ts {
		up += t.Upload
		down += t.Download
	}
	return
}

func TestTrafficSliceThresholdAndRestore(t *testing.T) {
	vc := newTestCore()
	tag := "node"
	a, b := format.UserTag(tag, "a"), format.UserTag(tag, "b")
	vc.users.uidMap[a] = 1
	vc.users.uidMap[b] = 2
	tc := vc.dispatcher.TrafficCounter(tag)
	tc.Tx(a, 4000)
	tc.Rx(a, 1000)
	tc.Tx(b, 10) // below the 1 KB threshold: stays for later

	got, _ := vc.GetUserTrafficSlice(tag, 1)
	if len(got) != 1 || got[0].UID != 1 || got[0].Upload != 4000 || got[0].Download != 1000 {
		t.Fatalf("first slice: %+v", got)
	}
	if tc.GetUpCount(b) != 10 {
		t.Fatal("below-threshold traffic must be kept")
	}
	// Report failed: hand it back, then more traffic arrives.
	vc.RestoreUserTraffic(tag, got)
	tc.Tx(a, 2000)
	got, _ = vc.GetUserTrafficSlice(tag, 1)
	if len(got) != 1 || got[0].Upload != 6000 || got[0].Download != 1000 {
		t.Fatalf("restored traffic not merged: %+v", got)
	}
	if got, _ := vc.GetUserTrafficSlice(tag, 1); got != nil {
		t.Fatalf("traffic reported twice: %+v", got)
	}
	// Final flush (threshold 0) picks up the small counter too.
	got, _ = vc.GetUserTrafficSlice(tag, 0)
	if up, _ := sum(got); up != 10 {
		t.Fatalf("flush: %+v", got)
	}
}

func TestUnknownUserCounterDropped(t *testing.T) {
	vc := newTestCore()
	tc := vc.dispatcher.TrafficCounter("node")
	tc.Tx("node|ghost", 5000)
	if got, _ := vc.GetUserTrafficSlice("node", 1); got != nil {
		t.Fatalf("unknown user reported: %+v", got)
	}
	if tc.Len() != 0 {
		t.Fatal("unknown user's counter should be removed")
	}
}

func TestPendingFromRemovedUser(t *testing.T) {
	vc := newTestCore()
	vc.users.mapLock.Lock()
	vc.users.addPendingLocked("node", panel.UserTraffic{UID: 9, Upload: 1, Download: 2})
	vc.users.addPendingLocked("node", panel.UserTraffic{UID: 9, Upload: 3, Download: 4})
	vc.users.mapLock.Unlock()
	got, _ := vc.GetUserTrafficSlice("node", 1000)
	if len(got) != 1 || got[0].Upload != 4 || got[0].Download != 6 {
		t.Fatalf("pending traffic must be reported regardless of threshold: %+v", got)
	}
}

func TestBuildSSUserRejectsShortKey(t *testing.T) {
	if u := buildSSUser("t", &panel.UserInfo{Uuid: "short"}, "2022-blake3-aes-256-gcm", "server-key"); u != nil {
		t.Fatal("short UUID must not panic and must be rejected")
	}
	if u := buildSSUser("t", &panel.UserInfo{Uuid: "0123456789abcdef0123456789abcdef"}, "2022-blake3-aes-256-gcm", "server-key"); u == nil {
		t.Fatal("valid UUID rejected")
	}
}
