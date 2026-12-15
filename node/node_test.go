package node

import (
	"errors"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	vCore "github.com/wyx2685/v2node/core"
)

func TestCompareUserList(t *testing.T) {
	old := []panel.UserInfo{{Id: 1, Uuid: "a"}, {Id: 2, Uuid: "b", SpeedLimit: 1}, {Id: 3, Uuid: "c"}}
	nw := []panel.UserInfo{{Id: 2, Uuid: "b", SpeedLimit: 2}, {Id: 3, Uuid: "c"}, {Id: 4, Uuid: "d"}}
	del, add, mod := compareUserList(old, nw)
	if len(del) != 1 || del[0].Uuid != "a" || len(add) != 1 || add[0].Uuid != "d" || len(mod) != 1 || mod[0].Uuid != "b" {
		t.Fatalf("del=%v add=%v mod=%v", del, add, mod)
	}
	del, add, _ = compareUserList(old, []panel.UserInfo{})
	if len(del) != 3 || len(add) != 0 {
		t.Fatal("empty list must delete everyone")
	}
}

func TestWithoutFailed(t *testing.T) {
	users := []panel.UserInfo{{Uuid: "a"}, {Uuid: "b"}}
	err := &vCore.UserErrors{Failed: map[string]error{"b": errors.New("x")}}
	got := withoutFailed(users, err)
	if len(got) != 1 || got[0].Uuid != "a" {
		t.Fatalf("got %v", got)
	}
	if got := withoutFailed(users, errors.New("other")); len(got) != 2 {
		t.Fatal("unrelated errors must not drop users")
	}
}

func TestRenewalDue(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		before, after time.Time
		want          bool
	}{
		{now.AddDate(0, 0, -10), now.AddDate(0, 0, 80), false}, // 90-day cert, 80 days left
		{now.AddDate(0, 0, -61), now.AddDate(0, 0, 29), true},  // 90-day cert, 29 days left
		{now.AddDate(0, 0, -20), now.AddDate(0, 0, 25), false}, // 45-day cert, 25 days left
		{now.AddDate(0, 0, -31), now.AddDate(0, 0, 14), true},  // 45-day cert, 14 days left
		{now.AddDate(0, 0, -100), now.AddDate(0, 0, -10), true},
	}
	for i, c := range cases {
		if got := renewalDue(c.before, c.after, now); got != c.want {
			t.Errorf("case %d: got %v want %v", i, got, c.want)
		}
	}
}
