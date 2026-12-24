package core

import (
	"strconv"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/format"
)

func itoa(n int) string { return strconv.Itoa(n) }

// Connections outlive the core they started on. What they count there after
// the core was replaced, and what could not be reported before, is reported by
// the new core, once.
func TestCarryAcrossCores(t *testing.T) {
	first := newTestCore()
	a := format.UserTag("old", "a")
	first.users.uidMap[a] = 1
	counted := first.dispatcher.TrafficCounter("old")
	counted.Tx(a, 100)
	first.RestoreUserTraffic("old", []panel.UserTraffic{{UID: 2, Upload: 7}}) // a failed report

	second := newTestCore()
	second.Attach("new", first.Detach("old")) // the protocol changed, so did the tag
	b := format.UserTag("new", "a")
	second.users.uidMap[b] = 1
	second.dispatcher.TrafficCounter("new").Rx(b, 1000)
	counted.Rx(a, 50) // an old connection goes on

	got, _ := second.GetUserTrafficSlice("new", 0)
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	for _, u := range got {
		if u.UID == 1 && (u.Upload != 100 || u.Download != 1050) || u.UID == 2 && u.Upload != 7 {
			t.Fatalf("got %+v", got)
		}
	}
	if got, _ := second.GetUserTrafficSlice("new", 0); got != nil {
		t.Fatalf("reported twice: %+v", got)
	}

	// A third core still reads the first. A report of the old controller that
	// fails only now also arrives.
	third := newTestCore()
	third.Attach("new", second.Detach("new"))
	counted.Tx(a, 5)
	first.RestoreUserTraffic("old", []panel.UserTraffic{{UID: 2, Upload: 9}})
	got, _ = third.GetUserTrafficSlice("new", 1000)
	if up, down := sum(got); up != 14 || down != 0 {
		t.Fatalf("third core: %+v", got)
	}
	if got, _ := second.GetUserTrafficSlice("new", 0); got != nil {
		t.Fatalf("the replaced core reports as well: %+v", got)
	}

	// Cores with nothing left to count are let go.
	for _, c := range third.carries["new"] {
		c.lastUsed = time.Now().Add(-carryIdle)
	}
	third.GetUserTrafficSlice("new", 0)
	if len(third.carries) != 0 {
		t.Fatalf("still held: %d", len(third.carries["new"]))
	}
}
