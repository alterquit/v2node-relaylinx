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
	want := []string{"GET " + pathMeta, "GET " + pathV3Config, "GET " + pathV3Users}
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
	if n := fp.count(pathV3Config); n != 1 || fp.count(pathMeta) != 2 {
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
	want := []string{"GET " + pathMeta, "GET " + pathV3Config, "GET " + pathV3Users, "GET " + pathMeta, "GET /api/v1/server/UniProxy/user"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("requests %v, want %v", got, want)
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
		t.Fatalf("no v3 posts expected while the panel lacks v3, got %d", len(batches))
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
