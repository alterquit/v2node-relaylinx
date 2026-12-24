package panel

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wyx2685/v2node/conf"
)

func paths(reqs []fakeRequest) []string {
	var out []string
	for _, r := range reqs {
		out = append(out, r.Method+" "+r.Path)
	}
	return out
}

func TestDetectMetaOffersV3(t *testing.T) {
	fp := newFakePanel(t)
	c := newV3TestClient(t, fp.URL, conf.APIVersionAuto)
	ctx := context.Background()
	if _, err := c.GetNodeInfo(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetUserList(ctx); err != nil {
		t.Fatal(err)
	}
	reqs, _, _ := fp.snapshot()
	// The first config request makes sure the panel really serves v3 to this node.
	want := []string{"GET " + pathMeta, "GET " + pathV3Config, "GET " + pathV3Config, "GET " + pathV3Users}
	if strings.Join(paths(reqs), ",") != strings.Join(want, ",") {
		t.Fatalf("requests %v, want %v", paths(reqs), want)
	}
	if reqs[0].Auth != "" {
		t.Fatal("the meta probe must not carry the node token")
	}
	// Checked again only once the hour is up.
	advance(c, 59*time.Minute)
	c.GetUserAlive(ctx)
	if n := fp.count(pathMeta); n != 1 {
		t.Fatalf("meta read %d times within the hour", n)
	}
	advance(c, 2*time.Minute)
	c.GetUserAlive(ctx)
	if n := fp.count(pathMeta); n != 2 {
		t.Fatalf("meta must be read again after an hour, got %d", n)
	}
}

func TestDetectNoV3(t *testing.T) {
	for _, meta := range []string{"404", "none", "html"} {
		t.Run(meta, func(t *testing.T) {
			fp := newFakePanel(t)
			fp.set(func(fp *fakePanel) { fp.meta = meta })
			c := newV3TestClient(t, fp.URL, conf.APIVersionAuto)
			if n, err := c.GetNodeInfo(context.Background()); err != nil || n == nil {
				t.Fatalf("GetNodeInfo on v1/v2: %v", err)
			}
			if err := c.ReportUserTraffic(context.Background(), []UserTraffic{{UID: 1, Upload: 5, Download: 6}}); err != nil {
				t.Fatal(err)
			}
			reqs, batches, pushes := fp.snapshot()
			if reqs[1].Path != "/api/v2/server/config" || !strings.Contains(reqs[1].RawQuery, "token=") {
				t.Fatalf("want the v2 config route with the query token, got %+v", reqs[1])
			}
			if len(batches) != 0 || len(pushes) != 1 || pushes[0]["1"] != [2]int64{5, 6} {
				t.Fatalf("traffic must go through v1: batches %v pushes %v", batches, pushes)
			}
			c.RetryPendingTraffic(context.Background())
			if _, err := os.Stat(filepath.Join(c.traffic.dir, "pending")); !os.IsNotExist(err) {
				t.Fatalf("a v1/v2 node must not create a spool folder: %v", err)
			}
		})
	}
}

// A panel that cannot answer (5xx) leaves the decision open: v1/v2 for now,
// checked again after a minute rather than an hour.
func TestDetectInconclusiveRetriesSoon(t *testing.T) {
	fp := newFakePanel(t)
	fp.set(func(fp *fakePanel) { fp.meta = "500" })
	c := newV3TestClient(t, fp.URL, conf.APIVersionAuto)
	ctx := context.Background()
	if _, err := c.GetNodeInfo(ctx); err != nil {
		t.Fatal(err)
	}
	fp.set(func(fp *fakePanel) { fp.meta = "v3" })
	advance(c, 30*time.Second)
	c.GetUserList(ctx)
	if n := fp.count(pathV3Users); n != 0 {
		t.Fatal("switched before the retry interval")
	}
	advance(c, 31*time.Second)
	c.ForgetNodeInfo()
	if _, err := c.GetNodeInfo(ctx); err != nil {
		t.Fatal(err)
	}
	if n := fp.count(pathV3Config); n != 2 || fp.count(pathMeta) != 2 {
		t.Fatalf("want v3 after the second meta read: %v", paths(func() []fakeRequest { r, _, _ := fp.snapshot(); return r }()))
	}
}

func TestForcedVersionsSkipMeta(t *testing.T) {
	for _, v := range []string{conf.APIVersionV1, conf.APIVersionV3} {
		fp := newFakePanel(t)
		c := newV3TestClient(t, fp.URL, v)
		ctx := context.Background()
		c.GetNodeInfo(ctx)
		c.GetUserList(ctx)
		c.GetUserAlive(ctx)
		c.RetryPendingTraffic(ctx)
		if n := fp.count(pathMeta); n != 0 {
			t.Fatalf("ApiVersion %s read meta %d times", v, n)
		}
		wantV3 := v == conf.APIVersionV3
		if got := fp.count(pathV3Config) == 1; got != wantV3 {
			t.Fatalf("ApiVersion %s used the wrong API: %v", v, paths(func() []fakeRequest { r, _, _ := fp.snapshot(); return r }()))
		}
	}
}

// The panel drops the v3 routes (overlay removed, RELAYLINX_NODE_API=false):
// a 404 without a v3 body makes auto mode read meta again and repeat the
// request on v1/v2.
func TestV3RouteGoneFallsBackToV1(t *testing.T) {
	fp := newFakePanel(t)
	c := newV3TestClient(t, fp.URL, conf.APIVersionAuto)
	ctx := context.Background()
	if _, err := c.GetNodeInfo(ctx); err != nil {
		t.Fatal(err)
	}
	fp.set(func(fp *fakePanel) { fp.v3 = false; fp.meta = "404"; fp.usersETag = `"u2"` })
	advance(c, 2*time.Minute)
	users, err := c.GetUserList(ctx)
	if err != nil || len(users) != 2 {
		t.Fatalf("users after fallback: %v %v", users, err)
	}
	reqs, _, _ := fp.snapshot()
	got := paths(reqs)
	want := []string{"GET " + pathMeta, "GET " + pathV3Config, "GET " + pathV3Config, "GET " + pathV3Users, "GET /api/v1/server/UniProxy/user"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("requests %v, want %v", got, want)
	}
	// The next call reads meta again and stays on v1/v2.
	c.GetUserAlive(ctx)
	if fp.count(pathMeta) != 2 || fp.count(pathV3AliveList) != 0 || c.onV3() {
		t.Fatalf("still on v3: %v", paths(func() []fakeRequest { r, _, _ := fp.snapshot(); return r }()))
	}
}

// Meta lists v3 but the routes behind it do not work for this node (a proxy
// drops the Authorization header, a firewall blocks /api/v3/node): the node
// starts on v1/v2, new traffic is billed there, and v3 is tried again later.
func TestOfferedButBrokenV3StaysOnV1(t *testing.T) {
	for _, status := range []int{403, 502, 200} {
		fp := newFakePanel(t)
		fp.set(func(fp *fakePanel) { fp.broken = status })
		c := newV3TestClient(t, fp.URL, conf.APIVersionAuto)
		ctx := context.Background()
		if n, err := c.GetNodeInfo(ctx); err != nil || n == nil {
			t.Fatalf("%d: the node must start on v1/v2: %v", status, err)
		}
		if users, err := c.GetUserList(ctx); err != nil || len(users) != 2 {
			t.Fatalf("%d: users %v %v", status, users, err)
		}
		if err := c.ReportUserTraffic(ctx, []UserTraffic{{UID: 1, Upload: 5, Download: 6}}); err != nil {
			t.Fatal(err)
		}
		_, batches, pushes := fp.snapshot()
		if len(batches) != 0 || len(pushes) != 1 {
			t.Fatalf("%d: batches %v pushes %v", status, batches, pushes)
		}
		fp.set(func(fp *fakePanel) { fp.broken = 0 })
		advance(c, v3RetryInterval+time.Second)
		if err := c.ReportUserTraffic(ctx, []UserTraffic{{UID: 1, Upload: 7, Download: 8}}); err != nil {
			t.Fatal(err)
		}
		if _, batches, pushes := fp.snapshot(); len(batches) != 1 || len(pushes) != 1 {
			t.Fatalf("%d: once v3 works the node moves over: batches %v pushes %v", status, batches, pushes)
		}
	}
}

// v3 breaks while the node uses it: every read still works through v1/v2, and
// after three in a row the node leaves v3.
func TestV3BreaksWhileInUse(t *testing.T) {
	fp := newFakePanel(t)
	c := newV3TestClient(t, fp.URL, conf.APIVersionAuto)
	ctx := context.Background()
	if _, err := c.GetNodeInfo(ctx); err != nil {
		t.Fatal(err)
	}
	fp.set(func(fp *fakePanel) { fp.broken = 502 })
	for i := 0; i < maxV3Misses; i++ {
		if !c.onV3() {
			t.Fatalf("left v3 after %d misses", i)
		}
		if _, err := c.GetUserList(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if c.onV3() {
		t.Fatal("still on v3")
	}
	// When v1/v2 fails too, it is the panel, not v3.
	fp2 := newFakePanel(t)
	c2 := newV3TestClient(t, fp2.URL, conf.APIVersionAuto)
	if _, err := c2.GetNodeInfo(ctx); err != nil {
		t.Fatal(err)
	}
	fp2.Close()
	for i := 0; i < maxV3Misses+1; i++ {
		if _, err := c2.GetUserList(ctx); err == nil {
			t.Fatal("want an error from a dead panel")
		}
	}
	if !c2.onV3() {
		t.Fatal("a dead panel must not make the node leave v3")
	}
}

// Reads work but the panel refuses v3 traffic: nothing is lost (the batches
// stay on disk), and after a while new traffic goes through v1 while the
// batches keep going to v3 only.
func TestStuckV3TrafficMovesNewTrafficToV1(t *testing.T) {
	fp := newFakePanel(t)
	c := newV3TestClient(t, fp.URL, conf.APIVersionAuto)
	ctx := context.Background()
	fp.set(func(fp *fakePanel) {
		for i := 0; i < 100; i++ {
			fp.statuses = append(fp.statuses, 503)
		}
	})
	if err := c.ReportUserTraffic(ctx, []UserTraffic{{UID: 1, Upload: 1, Download: 1}}); err != nil {
		t.Fatal(err)
	}
	advance(c, trafficStuckAfter-time.Minute)
	c.ReportUserTraffic(ctx, []UserTraffic{{UID: 2, Upload: 1, Download: 1}})
	if _, _, pushes := fp.snapshot(); len(pushes) != 0 {
		t.Fatal("too early for v1")
	}
	advance(c, 2*time.Minute)
	c.ReportUserTraffic(ctx, []UserTraffic{{UID: 3, Upload: 1, Download: 1}})
	advance(c, v3RetryInterval+time.Minute) // meta still offers v3, but the traffic route still refuses
	c.ReportUserTraffic(ctx, []UserTraffic{{UID: 4, Upload: 1, Download: 1}})
	_, _, pushes := fp.snapshot()
	if len(pushes) != 2 || pushes[0]["3"] != [2]int64{1, 1} || pushes[1]["4"] != [2]int64{1, 1} || len(pushes[0])+len(pushes[1]) != 2 {
		t.Fatalf("v1 must carry exactly the new traffic: %v", pushes)
	}
	if pending, _ := spoolFiles(t, c); len(pending) != 2 {
		t.Fatalf("the two v3 batches must wait: %v", pending)
	}
	fp.set(func(fp *fakePanel) { fp.statuses = nil })
	advance(c, time.Hour)
	c.RetryPendingTraffic(ctx)
	advance(c, time.Hour)
	c.ReportUserTraffic(ctx, []UserTraffic{{UID: 5, Upload: 1, Download: 1}})
	_, batches, pushes := fp.snapshot()
	if pending, _ := spoolFiles(t, c); len(pending) != 0 || len(pushes) != 2 || batches[len(batches)-1].Traffic[0].UserID != 5 {
		t.Fatalf("once it works, the batches go out and the node is back on v3: %v %v", pending, pushes)
	}
}

// RELAYLINX_NODE_API=drain: meta no longer lists v3, so new traffic goes to
// v1, while the traffic route still takes the batches on disk. The same with
// ApiVersion forced to v1 after v3 was in use.
func TestLeftoversDrainThroughV3OnTheWayBack(t *testing.T) {
	for _, version := range []string{conf.APIVersionAuto, conf.APIVersionV1} {
		fp := newFakePanel(t)
		fp.set(func(fp *fakePanel) { fp.statuses = []int{503} })
		c := newV3TestClient(t, fp.URL, conf.APIVersionV3)
		ctx := context.Background()
		if err := c.ReportUserTraffic(ctx, []UserTraffic{{UID: 1, Upload: 10, Download: 20}}); err != nil {
			t.Fatal(err)
		}
		_, batches, _ := fp.snapshot()
		c.version = version
		c.detect.v3, c.detect.known = version == conf.APIVersionAuto, true
		fp.set(func(fp *fakePanel) { fp.drain = true; fp.meta = "none" })
		advance(c, 2*time.Hour)
		if err := c.ReportUserTraffic(ctx, []UserTraffic{{UID: 9, Upload: 1, Download: 2}}); err != nil {
			t.Fatal(err)
		}
		_, after, pushes := fp.snapshot()
		if len(after) != 2 || after[1].BatchID != batches[0].BatchID {
			t.Fatalf("%s: the batch must go to the v3 traffic route with its id: %+v", version, after)
		}
		if len(pushes) != 1 || len(pushes[0]) != 1 || pushes[0]["9"] != [2]int64{1, 2} {
			t.Fatalf("%s: v1 must carry only the new traffic: %v", version, pushes)
		}
		if pending, _ := spoolFiles(t, c); len(pending) != 0 {
			t.Fatalf("%s: still waiting: %v", version, pending)
		}
	}
}

// A deleted node (404 node_not_found) is a setup problem, not a missing API.
func TestNodeNotFoundDoesNotFallBack(t *testing.T) {
	fp := newFakePanel(t)
	c := newV3TestClient(t, fp.URL, conf.APIVersionAuto)
	ctx := context.Background()
	c.GetNodeInfo(ctx)
	fp.set(func(fp *fakePanel) { fp.statuses = []int{404} })
	advance(c, 2*time.Minute)
	if err := c.ReportUserTraffic(ctx, []UserTraffic{{UID: 1, Upload: 1, Download: 1}}); err != nil {
		t.Fatal(err)
	}
	if n := fp.count(pathMeta); n != 1 {
		t.Fatalf("node_not_found must not trigger a meta check, got %d reads", n)
	}
	if pending, _ := spoolFiles(t, c); len(pending) != 1 {
		t.Fatal("the batch must stay on disk")
	}
}

// Batches spooled for v3 never go through v1/v2: while the panel lacks v3
// they wait, new traffic goes through v1, and once v3 is back they are sent
// with their own ids.
func TestSpooledBatchesNotSentThroughV1(t *testing.T) {
	fp := newFakePanel(t)
	fp.set(func(fp *fakePanel) { fp.statuses = []int{500} })
	c := newV3TestClient(t, fp.URL, conf.APIVersionAuto)
	ctx := context.Background()
	if err := c.ReportUserTraffic(ctx, []UserTraffic{{UID: 1, Upload: 10, Download: 20}}); err != nil {
		t.Fatal(err)
	}
	_, batches, _ := fp.snapshot()
	spooledID := batches[0].BatchID

	fp.set(func(fp *fakePanel) { fp.v3 = false; fp.meta = "404" })
	advance(c, 2*time.Hour)
	c.RetryPendingTraffic(ctx)
	if err := c.ReportUserTraffic(ctx, []UserTraffic{{UID: 9, Upload: 1, Download: 2}}); err != nil {
		t.Fatal(err)
	}
	_, batches, pushes := fp.snapshot()
	if len(batches) != 1 {
		t.Fatalf("the panel took a batch it has no route for: %d", len(batches))
	}
	if len(pushes) != 1 || len(pushes[0]) != 1 || pushes[0]["9"] != [2]int64{1, 2} {
		t.Fatalf("v1 must carry only the new traffic: %v", pushes)
	}
	if pending, _ := spoolFiles(t, c); len(pending) != 1 {
		t.Fatalf("the v3 batch must stay on disk: %v", pending)
	}

	fp.set(func(fp *fakePanel) { fp.v3 = true; fp.meta = "v3" })
	advance(c, 2*time.Hour)
	c.RetryPendingTraffic(ctx)
	_, batches, _ = fp.snapshot()
	if len(batches) != 2 || batches[1].BatchID != spooledID {
		t.Fatalf("want the spooled batch sent with its id once v3 is back: %+v", batches)
	}
	if pending, _ := spoolFiles(t, c); len(pending) != 0 {
		t.Fatal("accepted batch still waiting")
	}
}
