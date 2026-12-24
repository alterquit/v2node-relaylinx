package node

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/limiter"
)

// formPanel serves node configs the way a panel's form produces them, on the
// v1/v2 API, and records the traffic it is told about.
type formPanel struct {
	*httptest.Server
	mu       sync.Mutex
	config   map[int]string
	down     map[int]bool // this node gets errors
	pushFail bool
	traffic  map[string]int64
}

func newFormPanel(t *testing.T) *formPanel {
	t.Helper()
	fp := &formPanel{config: map[int]string{}, down: map[int]bool{}, traffic: map[string]int64{}}
	fp.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.URL.Query().Get("node_id"))
		body, _ := io.ReadAll(r.Body)
		fp.mu.Lock()
		defer fp.mu.Unlock()
		if fp.down[id] {
			http.Error(w, "server error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/server/config":
			io.WriteString(w, fp.config[id])
		case "/api/v1/server/UniProxy/user":
			fmt.Fprintf(w, `{"users":[{"id":%d01,"uuid":"b831381d-6324-4d53-ad4f-8cda48b3081%d"}]}`, id, id)
		case "/api/v1/server/UniProxy/alivelist":
			io.WriteString(w, `{"alive":{}}`)
		case "/api/v1/server/UniProxy/push":
			if fp.pushFail {
				w.WriteHeader(http.StatusInternalServerError)
				io.WriteString(w, `{"message":"server error"}`)
				return
			}
			var data map[string][2]int64
			json.Unmarshal(body, &data)
			for uid, ud := range data {
				fp.traffic[uid] += ud[0] + ud[1]
			}
			io.WriteString(w, `{"data":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fp.Close)
	return fp
}

func (fp *formPanel) set(f func()) {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	f()
}

func (fp *formPanel) counted(uid string) int64 {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	return fp.traffic[uid]
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func vlessForm(port int, settings string) string {
	return fmt.Sprintf(`{"protocol":"vless","listen_ip":"127.0.0.1","server_port":%d,"network":"ws","network_settings":%s,"base_config":{"push_interval":60,"pull_interval":60}}`, port, settings)
}

func ssForm(port int) string {
	return fmt.Sprintf(`{"protocol":"shadowsocks","listen_ip":"127.0.0.1","server_port":%d,"cipher":"aes-128-gcm","network":"tcp","base_config":{"push_interval":60,"pull_interval":60}}`, port)
}

func testConf(t *testing.T, fp *formPanel, ids ...int) *conf.Conf {
	t.Helper()
	c := conf.New()
	c.LogConfig.Level = "error"
	retry := 0
	dir := t.TempDir()
	for _, id := range ids {
		c.NodeConfigs = append(c.NodeConfigs, conf.NodeConfig{APIHost: fp.URL, NodeID: id, Key: testNodeToken, Timeout: 2,
			RetryCount: &retry, APIVersion: conf.APIVersionV1, SpoolDir: filepath.Join(dir, strconv.Itoa(id))})
	}
	return c
}

func loadNodes(t *testing.T, c *conf.Conf) *Nodes {
	t.Helper()
	limiter.Init()
	n := New()
	if err := n.Load(c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	return n
}

// poll does what the node's monitor task does, and what the server does when
// the monitor asks for it.
func poll(t *testing.T, n *Nodes, i int) (changed bool) {
	t.Helper()
	if err := n.slots[i].ctl.nodeInfoMonitor(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-n.Changed():
	default:
		return false
	}
	changed, err := n.Refresh()
	if err != nil {
		t.Fatal(err)
	}
	return changed
}

func listens(port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// logBuffer collects the log; tasks write to it from their own goroutines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	b := &logBuffer{}
	old := log.StandardLogger().Out
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(old) })
	return b
}

const refusedMsg = "cannot be used"

// One bad value in the panel used to end the process, and every node with it.
func TestBadConfigKeepsEverythingRunning(t *testing.T) {
	fp := newFormPanel(t)
	p1, p2, p3 := freeTCPPort(t), freeTCPPort(t), freeTCPPort(t)
	good := vlessForm(p2, `{"path":"/ws","heartbeatPeriod":30}`)
	fp.config[1], fp.config[2] = ssForm(p1), good
	n := loadNodes(t, testConf(t, fp, 1, 2))
	logged := captureLog(t)
	running, one, two := n.core, n.slots[0].ctl, n.slots[1].ctl
	n.core.RestoreUserTraffic(one.tag, []panel.UserTraffic{{UID: 101, Upload: 1000}})
	n.core.RestoreUserTraffic(two.tag, []panel.UserTraffic{{UID: 201, Upload: 2000}})
	untouched := func(when string) {
		t.Helper()
		if n.core != running || n.slots[0].ctl != one || n.slots[1].ctl != two {
			t.Fatalf("%s: a running node was touched", when)
		}
		if !listens(p1) || !listens(p2) {
			t.Fatalf("%s: a node stopped listening", when)
		}
		if fp.counted("101")+fp.counted("201") != 0 {
			t.Fatalf("%s: counters were flushed", when)
		}
	}

	bad := vlessForm(p2, `{"path":"/ws","heartbeatPeriod":"30"}`)
	fp.set(func() { fp.config[2] = bad })
	for i := range 4 {
		if poll(t, n, 1) {
			t.Fatal("a bad config was taken")
		}
		if changed, err := n.Refresh(); changed || err != nil {
			t.Fatalf("round %d: %v %v", i, changed, err)
		}
	}
	untouched("bad value")
	if !n.Waiting() {
		t.Fatal("the panel's config does not run, so Waiting must say so")
	}
	if got := strings.Count(logged.String(), refusedMsg); got != 1 {
		t.Fatalf("logged %d times:\n%s", got, logged)
	}
	if strings.Contains(logged.String(), testNodeToken) || !strings.Contains(logged.String(), "ws settings") {
		t.Fatalf("log:\n%s", logged)
	}
	// Due again after a while, still bad: tried, not logged.
	n.slots[1].state.hurry()
	if changed, _ := n.Refresh(); changed || strings.Count(logged.String(), refusedMsg) != 1 {
		t.Fatalf("second try: %v\n%s", changed, logged)
	}
	untouched("second try")

	// Put back as it was: nothing to do.
	fp.set(func() { fp.config[2] = good })
	if poll(t, n, 1) || n.Waiting() {
		t.Fatal("the running config came back, nothing should change")
	}
	untouched("put back")

	// A value that cannot even be read, then the good one again.
	fp.set(func() { fp.config[2] = strings.Replace(good, `"server_port":`, `"server_port":"x","x":`, 1) })
	for range 3 {
		if poll(t, n, 1) {
			t.Fatal("an unreadable config was taken")
		}
	}
	untouched("unreadable")
	if got := strings.Count(logged.String(), refusedMsg); got != 2 {
		t.Fatalf("logged %d times:\n%s", got, logged)
	}
	fp.set(func() { fp.config[2] = good })
	if poll(t, n, 1) {
		t.Fatal("nothing should change")
	}
	untouched("readable again")

	// Corrected: taken over, and what was counted before is reported once.
	fp.set(func() { fp.config[2] = vlessForm(p3, `{"path":"/other"}`) })
	if !poll(t, n, 1) {
		t.Fatal("a good config was not taken")
	}
	if n.core == running || !listens(p1) || listens(p2) || !listens(p3) || n.Waiting() {
		t.Fatal("the new config does not run")
	}
	if a, b := fp.counted("101"), fp.counted("201"); a != 1000 || b != 2000 {
		t.Fatalf("counted %d and %d", a, b)
	}
	if poll(t, n, 0) || poll(t, n, 1) {
		t.Fatal("the first poll after a reload must not reload again")
	}
}

// Users go on being synced while a bad config is waiting.
func TestUsersSyncedWhileConfigIsRefused(t *testing.T) {
	fp := newFormPanel(t)
	port := freeTCPPort(t)
	fp.config[1] = ssForm(port)
	n := loadNodes(t, testConf(t, fp, 1))
	ctl := n.slots[0].ctl
	fp.set(func() { fp.config[1] = strings.Replace(ssForm(port), "aes-128-gcm", "aes-128-foo", 1) })
	poll(t, n, 0)
	ctl.listLock.Lock()
	ctl.userList = nil
	ctl.listLock.Unlock()
	poll(t, n, 0)
	if users, _ := ctl.lists(); len(users) != 1 {
		t.Fatalf("users not synced: %v", users)
	}
}

func TestFirstStartWithABadNode(t *testing.T) {
	fp := newFormPanel(t)
	p1, p2 := freeTCPPort(t), freeTCPPort(t)
	fp.config[1], fp.config[2], fp.config[3] = ssForm(p1), vlessForm(p2, `{"heartbeatPeriod":"30"}`), ssForm(0)
	fp.config[4] = ssForm(freeTCPPort(t))
	fp.down[4] = true
	logged := captureLog(t)
	n := loadNodes(t, testConf(t, fp, 1, 2, 3, 4))
	if !listens(p1) || listens(p2) || !n.Waiting() {
		t.Fatal("the good node must run without the bad ones")
	}
	if got := strings.Count(logged.String(), "NOT running"); got != 3 {
		t.Fatalf("want one line per node left out, got %d:\n%s", got, logged)
	}
	running := n.core
	for range 3 {
		if changed, err := n.Refresh(); changed || err != nil {
			t.Fatal(changed, err)
		}
	}
	if n.core != running || strings.Count(logged.String(), "NOT running") != 3 {
		t.Fatalf("the running node was touched, or the reason repeated:\n%s", logged)
	}

	fp.set(func() { fp.config[2] = vlessForm(p2, `{"heartbeatPeriod":30}`); fp.down[4] = false })
	if changed, err := n.Refresh(); !changed || err != nil {
		t.Fatal(changed, err)
	}
	if !listens(p1) || !listens(p2) || n.slots[2].ctl != nil || n.slots[3].ctl == nil {
		t.Fatal("the corrected nodes must run now, the bad one not")
	}
	if strings.Contains(logged.String(), testNodeToken) {
		t.Fatalf("token in the log:\n%s", logged)
	}
}

func TestFirstStartWithNoGoodNode(t *testing.T) {
	fp := newFormPanel(t)
	fp.config[1] = ssForm(0)
	fp.down[2] = true
	limiter.Init()
	n := New()
	err := n.Load(testConf(t, fp, 1, 2))
	if err == nil || n.Running() || strings.Contains(err.Error(), testNodeToken) {
		t.Fatalf("want an error without the token, got %v", err)
	}
}

// A port another program holds is found before anything is stopped, and taken
// once it is free.
func TestPortInUse(t *testing.T) {
	fp := newFormPanel(t)
	p1 := freeTCPPort(t)
	fp.config[1] = ssForm(p1)
	n := loadNodes(t, testConf(t, fp, 1))
	running := n.core
	other, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	p2 := other.Addr().(*net.TCPAddr).Port
	fp.set(func() { fp.config[1] = ssForm(p2) })
	if poll(t, n, 0) || n.core != running || !listens(p1) {
		t.Fatal("the node must stay on its old port")
	}
	other.Close()
	if changed, _ := n.Refresh(); changed {
		t.Fatal("tried again before it is due")
	}
	n.slots[0].state.hurry()
	if changed, err := n.Refresh(); !changed || err != nil || !listens(p2) {
		t.Fatalf("the free port was not taken: %v %v", changed, err)
	}
}

// What the check cannot see (here a UDP port in use, on a port number the
// node already holds for TCP) sends the node back to its last config. The
// counters survive that, also while the panel takes no reports.
func TestFallBackAfterTheCheck(t *testing.T) {
	fp := newFormPanel(t)
	p1, p2 := freeTCPPort(t), freeTCPPort(t)
	udp, err := net.ListenPacket("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p2)))
	if err != nil {
		t.Skip(err)
	}
	defer udp.Close()
	fp.config[1], fp.config[2] = ssForm(p1), vlessForm(p2, `{"path":"/ws"}`)
	n := loadNodes(t, testConf(t, fp, 1, 2))
	logged := captureLog(t)
	n.core.RestoreUserTraffic(n.slots[0].ctl.tag, []panel.UserTraffic{{UID: 101, Upload: 1000}})
	n.core.RestoreUserTraffic(n.slots[1].ctl.tag, []panel.UserTraffic{{UID: 201, Upload: 2000}})
	fp.set(func() { fp.pushFail = true; fp.config[2] = ssForm(p2) })
	poll(t, n, 1)
	if !n.Running() || !listens(p1) || !listens(p2) || n.slots[1].ctl.info.Type != "vless" {
		t.Fatalf("the node must be back on its last config:\n%s", logged)
	}
	if got := strings.Count(logged.String(), refusedMsg); got != 1 {
		t.Fatalf("logged %d times:\n%s", got, logged)
	}
	if poll(t, n, 1) {
		t.Fatal("the config that did not start was tried again at once")
	}
	fp.set(func() { fp.pushFail = false })
	for i, uid := range []string{"101", "201"} {
		if err := n.slots[i].ctl.reportUserTrafficTask(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := fp.counted(uid); got != int64(1000*(i+1)) {
			t.Fatalf("user %s: counted %d", uid, got)
		}
	}
}

// Reading the config file again: a node of it that gets no answer leaves
// everything as it was; a refused form does not hold up the rest.
func TestLoadAgain(t *testing.T) {
	fp := newFormPanel(t)
	p1, p2, p3 := freeTCPPort(t), freeTCPPort(t), freeTCPPort(t)
	fp.config[1], fp.config[2], fp.config[3] = ssForm(p1), ssForm(p2), ssForm(p3)
	n := loadNodes(t, testConf(t, fp, 1, 2))
	running := n.core
	fp.set(func() { fp.down[3] = true })
	if err := n.Load(testConf(t, fp, 1, 3)); err == nil || n.core != running || !listens(p2) {
		t.Fatalf("a wrong config file must change nothing: %v", err)
	}
	fp.set(func() { fp.down[3] = false; fp.config[1] = ssForm(0) })
	if err := n.Load(testConf(t, fp, 1, 3)); err != nil {
		t.Fatal(err)
	}
	if !listens(p1) || listens(p2) || !listens(p3) || len(n.slots) != 2 {
		t.Fatal("want node 1 on its last config, node 2 gone and node 3 running")
	}
}

func TestStateRetryTimes(t *testing.T) {
	now := time.Now()
	s := newState("n")
	s.now = func() time.Time { return now }
	info := &panel.NodeInfo{Hash: "h"}
	if !s.offer(info) {
		t.Fatal("a new config must be tried")
	}
	for _, want := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		s.refuse(refusal{hash: "h", reason: "x"}, true)
		now = now.Add(want*time.Minute - time.Second)
		if s.pending() != nil || s.offer(info) {
			t.Fatalf("tried again before %d minutes", want)
		}
		now = now.Add(time.Second)
		if s.pending() == nil {
			t.Fatalf("not tried again after %d minutes", want)
		}
	}
	if !s.offer(&panel.NodeInfo{Hash: "h2"}) {
		t.Fatal("a changed config must be tried at once")
	}
	// The panel's answer is unreadable for a while, then as before.
	s.refuse(refusal{hash: "h3", reason: "y", unread: true}, true)
	if s.open() {
		t.Fatal("nothing to try while the answer cannot be read")
	}
	s.same()
	if p := s.pending(); p == nil || p.Hash != "h2" {
		t.Fatalf("the config from before must be tried: %v", p)
	}
}
