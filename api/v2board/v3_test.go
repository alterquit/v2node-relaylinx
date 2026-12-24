package panel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/wyx2685/v2node/common/spool"
	"github.com/wyx2685/v2node/conf"
)

var batchIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{15,63}$`)

// spoolFiles counts the batch files waiting and set aside in c's spool.
func spoolFiles(t *testing.T, c *Client) (pending, dead []string) {
	t.Helper()
	list := func(dir string) []string {
		entries, err := os.ReadDir(filepath.Join(c.traffic.dir, dir))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		return names
	}
	return list("pending"), list("dead-letter")
}

func TestV3HeadersAndNoTokenInURL(t *testing.T) {
	fp := newFakePanel(t)
	c := newV3TestClient(t, fp.URL, conf.APIVersionV3)
	ctx := context.Background()

	node, err := c.GetNodeInfo(ctx)
	if err != nil || node == nil || node.Type != "vless" {
		t.Fatalf("GetNodeInfo: %v %+v", err, node)
	}
	users, err := c.GetUserList(ctx)
	if err != nil || len(users) != 2 || users[1].SpeedLimit != 5 {
		t.Fatalf("GetUserList: %v %+v", err, users)
	}
	alive, err := c.GetUserAlive(ctx)
	if err != nil || alive[1] != 2 {
		t.Fatalf("GetUserAlive: %v %v", err, alive)
	}
	if err := c.ReportNodeOnlineUsers(ctx, &map[int][]string{2: {"198.51.100.20"}, 1: {"203.0.113.5", "203.0.113.6"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.ReportUserTraffic(ctx, []UserTraffic{{UID: 1, Upload: 10, Download: 20}, {UID: 2, Upload: 30, Download: 40}}); err != nil {
		t.Fatal(err)
	}

	reqs, batches, _ := fp.snapshot()
	if len(reqs) != 5 {
		t.Fatalf("want 5 requests (forced v3 reads no meta), got %+v", reqs)
	}
	for _, r := range reqs {
		if strings.Contains(r.RawQuery, testToken) || strings.Contains(r.RawQuery, "token") {
			t.Errorf("%s %s: token in the URL: %q", r.Method, r.Path, r.RawQuery)
		}
		if !strings.HasPrefix(r.Path, "/api/v3/node/") {
			t.Errorf("%s %s: not a v3 route", r.Method, r.Path)
		}
		if r.Auth != "Bearer "+testToken || r.NodeID != "7" || r.NodeType != "v2node" {
			t.Errorf("%s %s: headers %+v", r.Method, r.Path, r)
		}
		if r.Status != http.StatusOK {
			t.Errorf("%s %s: fake panel answered %d", r.Method, r.Path, r.Status)
		}
	}
	fp.mu.Lock()
	online := strings.TrimSpace(string(fp.online[0]))
	fp.mu.Unlock()
	if want := `{"online":[{"user_id":1,"ips":["203.0.113.5","203.0.113.6"]},{"user_id":2,"ips":["198.51.100.20"]}]}`; online != want {
		t.Fatalf("alive body\n got %s\nwant %s", online, want)
	}
	if len(batches) != 1 {
		t.Fatalf("want one traffic batch, got %d", len(batches))
	}
	b := batches[0]
	if !batchIDPattern.MatchString(b.BatchID) || b.GeneratedAt <= 0 || len(b.Traffic) != 2 ||
		b.Traffic[0].UserID != 1 || b.Traffic[0].U != 10 || b.Traffic[1].D != 40 {
		t.Fatalf("traffic body %+v", b)
	}
	if pending, dead := spoolFiles(t, c); len(pending) != 0 || len(dead) != 0 {
		t.Fatalf("accepted batch must leave the spool: %v %v", pending, dead)
	}
}

func TestV3ConditionalReads(t *testing.T) {
	fp := newFakePanel(t)
	c := newV3TestClient(t, fp.URL, conf.APIVersionV3)
	ctx := context.Background()
	if n, err := c.GetNodeInfo(ctx); err != nil || n == nil {
		t.Fatalf("first config: %v", err)
	}
	if n, err := c.GetNodeInfo(ctx); err != nil || n != nil {
		t.Fatalf("v3 answers 304 for an unchanged config: %v %v", n, err)
	}
	if users, err := c.GetUserList(ctx); err != nil || len(users) != 2 {
		t.Fatalf("msgpack users: %v %v", users, err)
	}
	if users, err := c.GetUserList(ctx); err != nil || users != nil {
		t.Fatalf("unchanged users must be nil, nil: %v %v", users, err)
	}
	reqs, _, _ := fp.snapshot()
	if reqs[1].IfMatch != `"cfg1"` || reqs[1].Status != 304 || reqs[3].IfMatch != `"u1"` || reqs[3].Status != 304 {
		t.Fatalf("ETags not sent back: %+v", reqs)
	}
}

func TestV3ErrorsDoNotLeakToken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	c := newV3TestClient(t, "http://"+addr, conf.APIVersionV3)
	_, err = c.GetNodeInfo(context.Background())
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Fatalf("want an error without the token, got %v", err)
	}
	if got := c.redactString("echo " + testToken); strings.Contains(got, testToken) {
		t.Fatal("redactString")
	}
	// Inside a URL a token looks different.
	const odd = "a+b/c=d&e"
	msg := `Get "http://panel/x?node_id=1&token=` + url.QueryEscape(odd) + `": dial tcp: refused`
	if got := withoutToken(msg, odd); strings.Contains(got, url.QueryEscape(odd)) || !strings.Contains(got, "token=***") {
		t.Fatalf("escaped token left in %q", got)
	}
}

func TestClassifyTraffic(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	hdr := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return h
	}
	cases := []struct {
		status     int
		body       string
		header     http.Header
		want       outcome
		code       string
		retryAfter time.Duration
	}{
		{200, `{"data":{"batch_id":"b1","status":"accepted","users":2}}`, nil, outcomeDone, "accepted", 0},
		{200, `{"data":{"batch_id":"b1","status":"duplicate","first_seen_at":1}}`, nil, outcomeDone, "duplicate", 0},
		// Only the panel's own confirmation of this very batch lets it go.
		{200, `{"data":{"batch_id":"b2","status":"accepted"}}`, nil, outcomeRetry, "accepted", 0},
		{200, `{"data":{"status":"accepted","users":2}}`, nil, outcomeRetry, "accepted", 0},
		{200, `{"data":{"batch_id":"b1","status":"queued"}}`, nil, outcomeRetry, "queued", 0},
		{200, `{"data":{"batch_id":"b1","sta`, nil, outcomeRetry, "", 0},
		{200, `<html>sign in</html>`, nil, outcomeRetry, "", 0},
		{204, ``, nil, outcomeRetry, "", 0},
		{409, `<html>conflict</html>`, nil, outcomeSetup, "", 0},
		{422, `{"message":"The given data was invalid."}`, nil, outcomeSetup, "", 0},
		{409, `{"error":{"code":"batch_conflict","message":"m"}}`, nil, outcomeReject, "batch_conflict", 0},
		{422, `{"error":{"code":"invalid_payload","message":"m"}}`, nil, outcomeReject, "invalid_payload", 0},
		{413, `{"error":{"code":"batch_too_large","message":"m"}}`, nil, outcomeSplit, "batch_too_large", 0},
		{413, `<html>nginx: request entity too large</html>`, nil, outcomeSplit, "", 0},
		{400, `{"error":{"code":"token_in_query"}}`, nil, outcomeSetup, "token_in_query", 0},
		{401, `{"error":{"code":"invalid_token"}}`, nil, outcomeSetup, "invalid_token", 0},
		{404, `{"error":{"code":"node_not_found"}}`, nil, outcomeSetup, "node_not_found", 0},
		{404, `{"message":"Not Found"}`, nil, outcomeGone, "", 0},
		{403, `<html>WAF</html>`, nil, outcomeSetup, "", 0},
		{405, ``, nil, outcomeSetup, "", 0},
		{408, ``, nil, outcomeRetry, "", 0},
		{429, ``, hdr("Retry-After", "7"), outcomeRetry, "", 7 * time.Second},
		{500, `{"message":"Server Error"}`, nil, outcomeRetry, "", 0},
		{502, `<html>bad gateway</html>`, nil, outcomeRetry, "", 0},
		{503, `{"error":{"code":"unavailable"}}`, hdr("Retry-After", "30"), outcomeRetry, "unavailable", 30 * time.Second},
		{503, ``, hdr("Retry-After", now.Add(90*time.Second).Format(http.TimeFormat)), outcomeRetry, "", 90 * time.Second},
		{503, ``, hdr("Retry-After", "999999999999"), outcomeRetry, "", maxRetryAfter},
		{504, ``, hdr("Retry-After", "soon"), outcomeRetry, "", 0},
	}
	for _, tc := range cases {
		h := tc.header
		if h == nil {
			h = http.Header{}
		}
		got := classifyTraffic("b1", tc.status, h, []byte(tc.body), now)
		if got.outcome != tc.want || got.code != tc.code || got.retryAfter != tc.retryAfter {
			t.Errorf("%d %s: got outcome %d code %q retryAfter %v; want %d %q %v",
				tc.status, tc.body, got.outcome, got.code, got.retryAfter, tc.want, tc.code, tc.retryAfter)
		}
	}
}

// Each panel answer to a traffic batch, end to end through the spool.
func TestV3TrafficAnswers(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		retryAfter string
		pending    int           // batches left waiting
		dead       int           // batches set aside
		wait       time.Duration // until the next attempt (0: none scheduled)
	}{
		{"accepted", 200, "", 0, 0, 0},
		{"somebody else's 200", 298, "", 1, 0, backoffBase},
		{"another batch's 200", 297, "", 1, 0, backoffBase},
		{"answer cut off", 296, "", 1, 0, backoffBase},
		{"somebody else's 409", 410, "", 1, 0, setupRetry},
		{"duplicate", 299, "", 0, 0, 0},
		{"conflict", 409, "", 0, 1, 0},
		{"invalid", 422, "", 0, 1, 0},
		{"bad headers", 400, "", 1, 0, setupRetry},
		{"bad token", 401, "", 1, 0, setupRetry},
		{"node not found", 404, "", 1, 0, setupRetry},
		{"unavailable", 503, "120", 1, 0, 120 * time.Second},
		{"server error", 500, "", 1, 0, backoffBase},
		{"bad gateway", 502, "", 1, 0, backoffBase},
		{"request timeout", 408, "", 1, 0, backoffBase},
		{"too many requests", 429, "", 1, 0, backoffBase},
		{"answer lost", 0, "", 1, 0, backoffBase},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fp := newFakePanel(t)
			fp.set(func(fp *fakePanel) { fp.statuses = []int{tc.status}; fp.retryAfter = tc.retryAfter })
			c := newV3TestClient(t, fp.URL, conf.APIVersionV3)
			traffic := []UserTraffic{{UID: 1, Upload: 100, Download: 200}}
			if err := c.ReportUserTraffic(context.Background(), traffic); err != nil {
				t.Fatalf("a spooled batch must not be an error: %v", err)
			}
			pending, dead := spoolFiles(t, c)
			if len(pending) != tc.pending || len(dead) != tc.dead {
				t.Fatalf("pending %v dead %v", pending, dead)
			}
			if tc.dead > 0 {
				if _, err := os.Stat(filepath.Join(c.traffic.dir, "dead-letter", dead[0]+".reason")); err != nil {
					t.Fatalf("dead letter without a reason file: %v", err)
				}
			}
			next := c.retryAt()
			if tc.wait == 0 && !next.IsZero() || tc.wait != 0 && next.Sub(c.now()) != tc.wait {
				t.Fatalf("next attempt in %v, want %v", next.Sub(c.now()), tc.wait)
			}
			if tc.pending == 0 {
				return
			}
			// Before the wait is over nothing is sent; after it the same
			// batch goes out again, with the same id.
			c.RetryPendingTraffic(context.Background())
			if n := fp.count(pathV3Traffic); n != 1 {
				t.Fatalf("resent during the backoff: %d posts", n)
			}
			advance(c, tc.wait+time.Second)
			c.RetryPendingTraffic(context.Background())
			_, batches, _ := fp.snapshot()
			if len(batches) != 2 || batches[1].BatchID != batches[0].BatchID {
				t.Fatalf("want the same batch resent, got %+v", batches)
			}
			if batches[1].Traffic[0] != batches[0].Traffic[0] || batches[1].GeneratedAt != batches[0].GeneratedAt {
				t.Fatal("a resent batch must be identical")
			}
			if pending, _ := spoolFiles(t, c); len(pending) != 0 {
				t.Fatalf("accepted resend must leave the spool: %v", pending)
			}
			if !c.retryAt().IsZero() {
				t.Fatal("success must reset the backoff")
			}
		})
	}
}

func TestV3BackoffGrowsAndCaps(t *testing.T) {
	c := newV3TestClient(t, "http://127.0.0.1:1", conf.APIVersionV3)
	var got []time.Duration
	for i := 0; i < 10; i++ {
		got = append(got, c.retryLater(0))
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second,
		64 * time.Second, 128 * time.Second, 256 * time.Second, backoffMax, backoffMax}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("backoff %v, want %v", got, want)
		}
	}
	for i := 0; i < 100; i++ {
		if d := defaultJitter(time.Minute); d < 45*time.Second || d >= 75*time.Second {
			t.Fatalf("jitter out of range: %v", d)
		}
	}
}

// 413: split into halves with new ids until the panel takes them.
func TestV3SplitOn413(t *testing.T) {
	fp := newFakePanel(t)
	fp.set(func(fp *fakePanel) { fp.maxEntries = 2 })
	c := newV3TestClient(t, fp.URL, conf.APIVersionV3)
	var traffic []UserTraffic
	for i := 1; i <= 5; i++ {
		traffic = append(traffic, UserTraffic{UID: i, Upload: int64(i), Download: int64(10 * i)})
	}
	if err := c.ReportUserTraffic(context.Background(), traffic); err != nil {
		t.Fatal(err)
	}
	reqs, batches, _ := fp.snapshot()
	original := batches[0].BatchID
	seen := map[string]bool{}
	var up, down int64
	users := map[int]bool{}
	for i, b := range batches {
		if reqs[i].Status == http.StatusRequestEntityTooLarge {
			continue
		}
		if b.BatchID == original || !strings.HasPrefix(b.BatchID, original+"-") || seen[b.BatchID] {
			t.Fatalf("part id %q (original %q)", b.BatchID, original)
		}
		seen[b.BatchID] = true
		for _, e := range b.Traffic {
			up += e.U
			down += e.D
			users[e.UserID] = true
		}
	}
	if up != 15 || down != 150 || len(users) != 5 {
		t.Fatalf("accepted parts carry up=%d down=%d users=%d, want 15/150/5", up, down, len(users))
	}
	if pending, dead := spoolFiles(t, c); len(pending) != 0 || len(dead) != 0 {
		t.Fatalf("after splitting: pending %v dead %v", pending, dead)
	}
}

func TestV3ExpiredBatchIsDeadLettered(t *testing.T) {
	fp := newFakePanel(t)
	fp.set(func(fp *fakePanel) { fp.statuses = []int{500} })
	c := newV3TestClient(t, fp.URL, conf.APIVersionV3)
	if err := c.ReportUserTraffic(context.Background(), []UserTraffic{{UID: 1, Upload: 1, Download: 2}}); err != nil {
		t.Fatal(err)
	}
	advance(c, 7*24*time.Hour+time.Hour)
	c.RetryPendingTraffic(context.Background())
	pending, dead := spoolFiles(t, c)
	if len(pending) != 0 || len(dead) != 1 {
		t.Fatalf("pending %v dead %v", pending, dead)
	}
	if n := fp.count(pathV3Traffic); n != 1 {
		t.Fatalf("a batch past 7 days must not be resent, got %d posts", n)
	}
	reason, err := os.ReadFile(filepath.Join(c.traffic.dir, "dead-letter", dead[0]+".reason"))
	if err != nil || !strings.Contains(string(reason), "7 days") {
		t.Fatalf("reason %q %v", reason, err)
	}
}

func TestV3SizeCapDeadLettersOldest(t *testing.T) {
	fp := newFakePanel(t)
	fp.set(func(fp *fakePanel) { fp.statuses = []int{500} })
	c := newV3TestClient(t, fp.URL, conf.APIVersionV3)
	for i := 1; i <= 3; i++ {
		if err := c.ReportUserTraffic(context.Background(), []UserTraffic{{UID: i, Upload: 1, Download: 2}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond) // distinct creation times
	}
	pending, _ := spoolFiles(t, c)
	if len(pending) != 3 {
		t.Fatalf("want 3 waiting (backoff after the first failure), got %v", pending)
	}
	var newest int64
	for _, name := range pending[1:] {
		info, err := os.Stat(filepath.Join(c.traffic.dir, "pending", name))
		if err != nil {
			t.Fatal(err)
		}
		newest += info.Size()
	}
	c.traffic.maxBytes = newest
	c.RetryPendingTraffic(context.Background())
	after, dead := spoolFiles(t, c)
	if len(dead) != 1 || dead[0] != pending[0] || len(after) != 2 {
		t.Fatalf("the oldest batch must be set aside first: pending %v dead %v", after, dead)
	}
}

// The disk does not take batches: they are sent from memory, with their ids.
func TestV3DiskFailureSendsFromMemory(t *testing.T) {
	fp := newFakePanel(t)
	retry := 0
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(&conf.NodeConfig{APIHost: fp.URL, NodeID: 7, Key: testToken, RetryCount: &retry,
		APIVersion: conf.APIVersionV3, SpoolDir: filepath.Join(blocker, "spool")})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now()
	c.now = func() time.Time { return base }
	// The panel records the first batch, but its answer is lost.
	fp.set(func(fp *fakePanel) { fp.statuses = []int{0} })
	if err := c.ReportUserTraffic(context.Background(), []UserTraffic{{UID: 1, Upload: 1, Download: 2}}); err != nil {
		t.Fatalf("a batch in memory is not an error: %v", err)
	}
	advance(c, time.Minute)
	if err := c.ReportUserTraffic(context.Background(), []UserTraffic{{UID: 2, Upload: 3, Download: 4}}); err != nil {
		t.Fatal(err)
	}
	_, batches, _ := fp.snapshot()
	if len(batches) != 3 || batches[0].BatchID != batches[1].BatchID || batches[2].Traffic[0].UserID != 2 {
		t.Fatalf("a batch in memory must be resent with its id, then the next one: %+v", batches)
	}
	sp, _ := c.openSpool(false)
	if items, _ := sp.List(); len(items) != 0 {
		t.Fatalf("confirmed batches still waiting: %+v", items)
	}
}

// A node that was off for longer than a week still sends what it has: the
// panel knows whether it recorded the batch. It is set aside only when an hour
// of trying did not work.
func TestV3OldBatchIsTriedBeforeItExpires(t *testing.T) {
	for _, panelWorks := range []bool{true, false} {
		fp := newFakePanel(t)
		c := newV3TestClient(t, fp.URL, conf.APIVersionV3)
		sp, err := c.openSpool(true)
		if err != nil {
			t.Fatal(err)
		}
		it, err := sp.Add(spool.Batch{ID: "old-batch-0123456789", Traffic: []spool.Entry{{UserID: 1, U: 1, D: 1}}})
		if err != nil {
			t.Fatal(err)
		}
		pending := filepath.Join(c.traffic.dir, "pending")
		old := strings.Replace(it.Name, it.Name[:20], fmt.Sprintf("%020d", c.now().Add(-10*24*time.Hour).UnixNano()), 1)
		if err := os.Rename(filepath.Join(pending, it.Name), filepath.Join(pending, old)); err != nil {
			t.Fatal(err)
		}
		if !panelWorks {
			fp.set(func(fp *fakePanel) { fp.statuses = []int{503, 503, 503} })
		}
		c.RetryPendingTraffic(context.Background())
		if n := fp.count(pathV3Traffic); n != 1 {
			t.Fatalf("the old batch must be tried, got %d posts", n)
		}
		left, dead := spoolFiles(t, c)
		if panelWorks {
			if len(left) != 0 || len(dead) != 0 {
				t.Fatalf("pending %v dead %v", left, dead)
			}
			continue
		}
		if len(left) != 1 || len(dead) != 0 {
			t.Fatalf("one failure must not set it aside: pending %v dead %v", left, dead)
		}
		advance(c, expireAfter+time.Minute)
		c.RetryPendingTraffic(context.Background())
		if left, dead := spoolFiles(t, c); len(left) != 0 || len(dead) != 1 {
			t.Fatalf("after an hour it is set aside: pending %v dead %v", left, dead)
		}
	}
}

// NTP moving the system clock by weeks does not age a batch this process cut:
// its age comes from Go's monotonic clock.
func TestV3ClockStepDoesNotExpireBatches(t *testing.T) {
	c := newV3TestClient(t, "http://127.0.0.1:1", conf.APIVersionV3)
	advance(c, 2*time.Hour)
	wrong := c.now().Add(-60 * 24 * time.Hour) // the file name says two months ago
	c.traffic.waiting = map[string]*batchNote{
		"cut-here-0123456789": {cut: c.now().Add(-time.Minute), seen: c.now().Add(-2 * time.Hour), tried: true},
		"from-an-earlier-run": {seen: c.now().Add(-2 * time.Hour), tried: true},
	}
	if age := c.batchAge(spool.Item{ID: "cut-here-0123456789", Created: wrong}); age != time.Minute {
		t.Fatalf("age %v, want a minute", age)
	}
	if age := c.batchAge(spool.Item{ID: "from-an-earlier-run", Created: wrong}); age != 60*24*time.Hour {
		t.Fatalf("age %v, want what the file says", age)
	}
}

// A batch that was set aside for its age and moved back by hand is sent again,
// also by a process that has run for long: the panel still knows its id.
func TestV3BatchMovedBackIsTried(t *testing.T) {
	fp := newFakePanel(t)
	fp.set(func(fp *fakePanel) { fp.statuses = []int{503} })
	c := newV3TestClient(t, fp.URL, conf.APIVersionV3)
	ctx := context.Background()
	if err := c.ReportUserTraffic(ctx, []UserTraffic{{UID: 1, Upload: 1, Download: 1}}); err != nil {
		t.Fatal(err)
	}
	advance(c, 8*24*time.Hour)
	c.RetryPendingTraffic(ctx)
	_, dead := spoolFiles(t, c)
	if len(dead) != 1 {
		t.Fatalf("want it set aside after a week, got %v", dead)
	}
	moveBack := func() {
		t.Helper()
		if err := os.Rename(filepath.Join(c.traffic.dir, "dead-letter", dead[0]), filepath.Join(c.traffic.dir, "pending", dead[0])); err != nil {
			t.Fatal(err)
		}
	}
	// Moved back while the panel still refuses: tried, and kept for an hour.
	advance(c, 10*24*time.Hour)
	fp.set(func(fp *fakePanel) { fp.statuses = []int{503} })
	moveBack()
	posts := fp.count(pathV3Traffic)
	c.RetryPendingTraffic(ctx)
	if left, _ := spoolFiles(t, c); len(left) != 1 || fp.count(pathV3Traffic) != posts+1 {
		t.Fatalf("not tried, or not kept: %v", left)
	}
	fp.set(func(fp *fakePanel) { fp.statuses = []int{503} })
	advance(c, expireAfter+time.Minute)
	c.RetryPendingTraffic(ctx)
	if _, dead := spoolFiles(t, c); len(dead) != 1 || fp.count(pathV3Traffic) != posts+1 {
		t.Fatalf("want it set aside again: %v", dead)
	}
	// And again once the panel works.
	fp.set(func(fp *fakePanel) { fp.statuses = nil })
	moveBack()
	c.RetryPendingTraffic(ctx)
	left, dead := spoolFiles(t, c)
	_, batches, _ := fp.snapshot()
	if len(left) != 0 || len(dead) != 0 || batches[len(batches)-1].BatchID != batches[0].BatchID {
		t.Fatalf("not accepted: pending %v dead %v", left, dead)
	}
}

func TestUndelivered(t *testing.T) {
	traffic := []UserTraffic{{UID: 1, Upload: 1, Download: 2}}
	if got := Undelivered(&StatusError{Code: 500, Own: true}, traffic); len(got) != 1 {
		t.Fatal("v1: the panel's own error means not delivered")
	}
	if got := Undelivered(&StatusError{Code: 502}, traffic); got != nil {
		t.Fatal("v1: a proxy's error says nothing about the panel")
	}
	if got := Undelivered(context.DeadlineExceeded, traffic); got != nil {
		t.Fatal("v1: an ambiguous failure must not be resent")
	}
	part := traffic[:0]
	if got := Undelivered(&SpoolError{Err: errors.New("disk full"), Unsaved: part}, traffic); len(got) != 0 {
		t.Fatal("v3: only the unsaved part comes back")
	}
}

// Several batches go out oldest first; a batch that is not confirmed ends the
// round, and the newer ones wait behind it.
func TestV3OldestFirstAndStopOnFailure(t *testing.T) {
	fp := newFakePanel(t)
	fp.set(func(fp *fakePanel) { fp.statuses = []int{500} })
	c := newV3TestClient(t, fp.URL, conf.APIVersionV3)
	for i := 1; i <= 3; i++ {
		if err := c.ReportUserTraffic(context.Background(), []UserTraffic{{UID: i, Upload: 1, Download: 1}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if n := fp.count(pathV3Traffic); n != 1 {
		t.Fatalf("during the backoff nothing more is sent, got %d posts", n)
	}
	fp.set(func(fp *fakePanel) { fp.statuses = []int{502} })
	advance(c, time.Minute)
	c.RetryPendingTraffic(context.Background())
	if n := fp.count(pathV3Traffic); n != 2 {
		t.Fatalf("a failed batch must end the round, got %d posts", n)
	}
	advance(c, time.Minute)
	c.RetryPendingTraffic(context.Background())
	_, batches, _ := fp.snapshot()
	if len(batches) != 5 {
		t.Fatalf("want 5 posts, got %d", len(batches))
	}
	first := batches[0].BatchID
	if batches[1].BatchID != first || batches[2].BatchID != first || batches[3].Traffic[0].UserID != 2 || batches[4].Traffic[0].UserID != 3 {
		t.Fatalf("not oldest first: %+v", batches)
	}
	if pending, _ := spoolFiles(t, c); len(pending) != 0 {
		t.Fatalf("left waiting: %v", pending)
	}
}

// Even with RetryCount set, v3 POSTs are not repeated inside one report: the
// spool resends on a later cycle, which keeps a hanging panel from doubling
// the report task's time.
func TestV3PostsNotRetriedAutomatically(t *testing.T) {
	fp := newFakePanel(t)
	fp.set(func(fp *fakePanel) { fp.statuses = []int{502, 502, 502, 502} })
	retry := 3
	c, err := New(&conf.NodeConfig{APIHost: fp.URL, NodeID: 7, Key: testToken, Timeout: 2, RetryCount: &retry,
		APIVersion: conf.APIVersionV3, SpoolDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ReportUserTraffic(context.Background(), []UserTraffic{{UID: 1, Upload: 1, Download: 1}}); err != nil {
		t.Fatal(err)
	}
	if n := fp.count(pathV3Traffic); n != 1 {
		t.Fatalf("want 1 traffic POST, got %d", n)
	}
}
