package node

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/conf"
)

const testNodeToken = "node-test-token"

// fakeCounters hands out one traffic slice, then nothing, and records what
// is put back.
type fakeCounters struct {
	mu       sync.Mutex
	next     []panel.UserTraffic
	restored []panel.UserTraffic
}

func (f *fakeCounters) GetUserTrafficSlice(string, int) ([]panel.UserTraffic, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.next
	f.next = nil
	return t, nil
}

func (f *fakeCounters) RestoreUserTraffic(_ string, t []panel.UserTraffic) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restored = append(f.restored, t...)
}

func (f *fakeCounters) restoredCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.restored)
}

// slowPanel records every traffic report. The first one is answered only
// after the node has given up waiting (it arrived, the answer did not); the
// rest are answered at once with pushStatus.
type slowPanel struct {
	*httptest.Server
	delay      time.Duration
	pushStatus int

	mu  sync.Mutex
	ids []string // v3 batch ids, in order received
	v1  int      // v1 pushes received
}

func newSlowPanel(t *testing.T, delay time.Duration, pushStatus int) *slowPanel {
	t.Helper()
	sp := &slowPanel{delay: delay, pushStatus: pushStatus}
	sp.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		answer := `{"data":true}`
		sp.mu.Lock()
		first := len(sp.ids)+sp.v1 == 0
		switch r.URL.Path {
		case "/api/v3/node/traffic":
			var b struct {
				BatchID string `json:"batch_id"`
			}
			_ = json.Unmarshal(body, &b)
			sp.ids = append(sp.ids, b.BatchID)
			answer = `{"data":{"batch_id":"` + b.BatchID + `","status":"accepted"}}`
		case "/api/v1/server/UniProxy/push":
			sp.v1++
		default:
			sp.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		sp.mu.Unlock()
		if sp.pushStatus >= 400 {
			answer = `{"message":"server error"}` // as v2board's abort() answers
		}
		if first && sp.delay > 0 {
			time.Sleep(sp.delay)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(sp.pushStatus)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(sp.Close)
	return sp
}

func (sp *slowPanel) received() (ids []string, v1 int) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return append([]string(nil), sp.ids...), sp.v1
}

func newTrafficController(t *testing.T, url, version, spoolDir string, counters trafficCounters) *Controller {
	t.Helper()
	retry := 0
	cfg := &conf.NodeConfig{APIHost: url, NodeID: 1, Key: testNodeToken, Timeout: 1, RetryCount: &retry,
		APIVersion: version, SpoolDir: spoolDir}
	api, err := panel.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &Controller{apiClient: api, counters: counters, tag: "test-node", conf: cfg}
}

func pendingBatches(t *testing.T, spoolDir string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(spoolDir, "pending"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// v3: the panel got the batch but the node timed out waiting for the answer.
// The batch stays on disk and the next report cycles resend it with the same
// batch id (the panel answers "duplicate" if it had recorded it), so nothing
// is lost and nothing is counted twice.
func TestTimeoutAfterSendIsResentWithSameIDOnV3(t *testing.T) {
	sp := newSlowPanel(t, 1500*time.Millisecond, http.StatusOK)
	counters := &fakeCounters{next: []panel.UserTraffic{{UID: 1, Upload: 100, Download: 200}}}
	spoolDir := t.TempDir()
	c := newTrafficController(t, sp.URL, conf.APIVersionV3, spoolDir, counters)
	ctx := context.Background()

	if _, err := c.pushUserTraffic(ctx, 0); err != nil {
		t.Fatalf("v3: traffic safely on disk is not an error: %v", err)
	}
	if counters.restoredCount() != 0 {
		t.Fatal("v3: spooled traffic must not go back into the counters")
	}
	if n := pendingBatches(t, spoolDir); n != 1 {
		t.Fatalf("the unconfirmed batch must wait on disk, got %d files", n)
	}
	// Report cycles with no new traffic resend it once the short backoff is over.
	deadline := time.Now().Add(15 * time.Second)
	for {
		ids, _ := sp.received()
		if len(ids) >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
		if _, err := c.pushUserTraffic(ctx, 0); err != nil {
			t.Fatal(err)
		}
	}
	ids, v1 := sp.received()
	if len(ids) != 2 || ids[0] == "" || ids[0] != ids[1] {
		t.Fatalf("want the same batch id sent twice, got %v", ids)
	}
	if v1 != 0 {
		t.Fatal("v3 traffic must never go through the v1 push route")
	}
	if n := pendingBatches(t, spoolDir); n != 0 {
		t.Fatalf("the confirmed batch must leave the spool, %d files left", n)
	}
	// Nothing more to send.
	c.pushUserTraffic(ctx, 0)
	if ids, _ := sp.received(); len(ids) != 2 {
		t.Fatalf("resent after it was confirmed: %v", ids)
	}
}

// v1/v2 (unchanged behaviour): after a timeout once the request was sent the
// panel may have counted the push, and v1 has no batch id, so the traffic is
// dropped rather than risk counting it twice.
func TestTimeoutAfterSendIsDroppedOnV1(t *testing.T) {
	sp := newSlowPanel(t, 1500*time.Millisecond, http.StatusOK)
	counters := &fakeCounters{next: []panel.UserTraffic{{UID: 1, Upload: 100, Download: 200}}}
	spoolDir := t.TempDir()
	c := newTrafficController(t, sp.URL, conf.APIVersionV1, spoolDir, counters)
	ctx := context.Background()

	_, err := c.pushUserTraffic(ctx, 0)
	if err == nil {
		t.Fatal("v1: the timeout must be reported")
	}
	if panel.RequestNotDelivered(err) {
		t.Fatalf("a timeout after sending is ambiguous, not undelivered: %v", err)
	}
	if counters.restoredCount() != 0 {
		t.Fatal("v1: an ambiguous failure must not be kept for a resend")
	}
	time.Sleep(sp.delay) // let the slow answer finish
	if _, err := c.pushUserTraffic(ctx, 0); err != nil {
		t.Fatal(err)
	}
	ids, v1 := sp.received()
	if v1 != 1 || len(ids) != 0 {
		t.Fatalf("want exactly one v1 push and no v3 batches, got v1=%d v3=%v", v1, ids)
	}
	if _, err := os.Stat(filepath.Join(spoolDir, "pending")); !os.IsNotExist(err) {
		t.Fatal("v1 must not create a spool")
	}
}

// v1/v2 (unchanged behaviour): an error status means the panel did not apply
// the push, so the traffic goes back into the counters for the next report.
func TestErrorStatusIsKeptOnV1(t *testing.T) {
	sp := newSlowPanel(t, 0, http.StatusInternalServerError)
	counters := &fakeCounters{next: []panel.UserTraffic{{UID: 1, Upload: 100, Download: 200}}}
	c := newTrafficController(t, sp.URL, conf.APIVersionV1, t.TempDir(), counters)
	if _, err := c.pushUserTraffic(context.Background(), 0); err == nil {
		t.Fatal("want the 500 reported")
	}
	if counters.restoredCount() != 1 {
		t.Fatal("v1: traffic the panel refused must be kept for the next report")
	}
}

// A batch left on disk by an earlier run is sent by the next one with its
// original id.
func TestSpooledBatchResentAfterRestart(t *testing.T) {
	sp := newSlowPanel(t, 1500*time.Millisecond, http.StatusOK)
	spoolDir := t.TempDir()
	first := newTrafficController(t, sp.URL, conf.APIVersionV3, spoolDir,
		&fakeCounters{next: []panel.UserTraffic{{UID: 7, Upload: 1, Download: 2}}})
	if _, err := first.pushUserTraffic(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(sp.delay)
	// A new controller and panel client, as after a restart or reload.
	second := newTrafficController(t, sp.URL, conf.APIVersionV3, spoolDir, &fakeCounters{})
	second.apiClient.RetryPendingTraffic(context.Background())
	ids, _ := sp.received()
	if len(ids) != 2 || ids[0] != ids[1] {
		t.Fatalf("want the spooled batch resent with its id, got %v", ids)
	}
	if n := pendingBatches(t, spoolDir); n != 0 {
		t.Fatalf("%d batches still waiting", n)
	}
}
