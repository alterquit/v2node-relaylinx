package cmd

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/core"
	"github.com/wyx2685/v2node/limiter"
	"github.com/wyx2685/v2node/node"
)

const (
	uuidA = "00000000-0000-4000-8000-00000000000a"
	uuidB = "00000000-0000-4000-8000-00000000000b"
)

// testPanel answers a running node as v2board does.
type testPanel struct {
	mu       sync.Mutex
	port     int
	route    string // the default outbound
	blocked  string // a domain rule
	users    []panel.UserInfo
	broken   string        // a path that answers with 500
	slowPush time.Duration // before a report is counted
	up, down map[int]int64 // reported, by user
}

func (p *testPanel) change(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

func (p *testPanel) reported(uid int) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.down[uid]
}

func (p *testPanel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.broken != "" && strings.HasSuffix(r.URL.Path, p.broken) {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	switch r.URL.Path {
	case "/api/v2/server/config":
		json.NewEncoder(w).Encode(map[string]any{"protocol": "vless", "listen_ip": "127.0.0.1", "server_port": p.port, "network": "tcp",
			"routes": []any{map[string]any{"id": 2, "action": "block", "match": []string{p.blocked}},
				map[string]any{"id": 1, "action": "default_out", "action_value": p.route}}})
	case "/api/v1/server/UniProxy/user":
		json.NewEncoder(w).Encode(map[string]any{"users": p.users})
	case "/api/v1/server/UniProxy/push":
		var data map[string][2]int64
		json.NewDecoder(r.Body).Decode(&data)
		p.mu.Unlock()
		time.Sleep(p.slowPush)
		p.mu.Lock()
		for id, n := range data {
			uid, _ := strconv.Atoi(id)
			p.up[uid] += n[0]
			p.down[uid] += n[1]
		}
		json.NewEncoder(w).Encode(map[string]any{"data": true})
	case "/api/v1/server/UniProxy/alive", "/api/v1/server/UniProxy/alivelist":
		json.NewEncoder(w).Encode(map[string]any{"alive": map[string]int{}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type testNode struct {
	*testPanel
	config string
	site   int // port of a site that sends without end
	nodes  *node.Node
	core   *core.V2Core
}

func startTestNode(t *testing.T) *testNode {
	t.Helper()
	site, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { site.Close() })
	go func() {
		for {
			c, err := site.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var err error
				for b := make([]byte, 8<<10); err == nil; time.Sleep(time.Millisecond) {
					_, err = c.Write(b)
				}
			}()
		}
	}()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	free.Close()
	n := &testNode{site: site.Addr().(*net.TCPAddr).Port, testPanel: &testPanel{
		port:    free.Addr().(*net.TCPAddr).Port,
		route:   `{"tag":"direct","protocol":"freedom","settings":{"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}`,
		users:   []panel.UserInfo{{Id: 1, Uuid: uuidA}, {Id: 2, Uuid: uuidB}},
		blocked: "domain:blocked.test",
		up:      map[int]int64{}, down: map[int]int64{},
	}}
	srv := httptest.NewServer(n.testPanel)
	t.Cleanup(srv.Close)
	n.config = filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(n.config, fmt.Appendf(nil, `{"Log":{"Level":"error"},"Nodes":[{"ApiHost":%q,"NodeID":1,"ApiKey":"k","Timeout":5,"RetryCount":0}]}`, srv.URL), 0o600)
	c := conf.New()
	if err := c.LoadFromPath(n.config); err != nil {
		t.Fatal(err)
	}
	limiter.Init()
	if n.nodes, err = node.New(c.NodeConfigs); err != nil {
		t.Fatal(err)
	}
	n.core = core.New(c)
	if err := n.core.Start(n.nodes.NodeInfos); err != nil {
		t.Fatal(err)
	}
	if err := n.nodes.Start(c.NodeConfigs, n.core); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.nodes.Close(); n.core.Close() })
	return n
}

// download starts one that does not end by itself. It returns what the
// customer has so far and a channel that is closed when it is cut.
func (n *testNode) download(t *testing.T, uuid string) (*atomic.Int64, chan struct{}) {
	t.Helper()
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", n.port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	id, _ := hex.DecodeString(strings.ReplaceAll(uuid, "-", ""))
	head := append(append([]byte{0}, id...), 0, 1, byte(n.site>>8), byte(n.site), 1, 127, 0, 0, 1)
	c.Write(append(head, 'x'))
	got, ended := new(atomic.Int64), make(chan struct{})
	go func() {
		defer close(ended)
		io.ReadFull(c, make([]byte, 2)) // the VLESS answer
		for b := make([]byte, 32<<10); err == nil; {
			var m int
			m, err = c.Read(b)
			got.Add(int64(m))
		}
	}()
	waitFor(t, "the download", func() bool { return got.Load() > 1<<20 })
	return got, ended
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; !ok(); i++ {
		if i == 500 {
			t.Fatal("timed out: ", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func wasCut(ended chan struct{}) bool {
	select {
	case <-ended:
		return true
	case <-time.After(3 * time.Second):
		return false
	}
}

// Connections that are open live through a reload. They must still be paid
// for, and end when their user is removed.
func TestReloadKeepsHoldOfOpenConnections(t *testing.T) {
	n := startTestNode(t)
	a, aEnded := n.download(t, uuidA)
	b, bEnded := n.download(t, uuidB)
	n.change(func() { n.users = n.users[:1] }) // B is removed just before the reload
	if err := reload(n.config, &n.nodes, &n.core); err != nil {
		t.Fatal(err)
	}
	if !wasCut(bEnded) {
		t.Error("the removed user's download goes on after the reload")
	}
	before := a.Load()
	waitFor(t, "the download after the reload", func() bool { return a.Load() > before+5<<20 })
	if err := reload(n.config, &n.nodes, &n.core); err != nil { // reports what was counted
		t.Fatal(err)
	}
	if got := n.reported(1); got < before+5<<20 {
		t.Errorf("A has more than %d bytes, reported are %d", before+5<<20, got)
	}
	if got := n.reported(2); got < b.Load() {
		t.Errorf("B has %d bytes, reported are %d", b.Load(), got)
	}
	select {
	case <-aEnded:
		t.Error("A was disconnected by a reload")
	default:
	}
}

// One empty list says little (a fault in the panel): the next sync decides.
func TestReloadWithAnEmptyUserList(t *testing.T) {
	n := startTestNode(t)
	_, ended := n.download(t, uuidA)
	n.change(func() { n.users = []panel.UserInfo{} })
	if err := reload(n.config, &n.nodes, &n.core); err != nil {
		t.Fatal(err)
	}
	if wasCut(ended) {
		t.Error("the customer was disconnected")
	}
}

// The panel takes its time with the last report. What the customers use
// meanwhile must not go missing.
func TestStopReportsEverything(t *testing.T) {
	for _, tt := range []struct {
		name string
		stop func(*testNode) error
	}{
		{"stop", func(n *testNode) error { return errors.Join(n.nodes.Close(), n.core.Close()) }},
		{"reload without the node", func(n *testNode) error {
			b, _ := os.ReadFile(n.config)
			os.WriteFile(n.config, bytes.Replace(b, []byte(`"NodeID":1`), []byte(`"NodeID":2`), 1), 0o600)
			return reload(n.config, &n.nodes, &n.core)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := startTestNode(t)
			n.slowPush = 500 * time.Millisecond
			a, ended := n.download(t, uuidA)
			if err := tt.stop(n); err != nil {
				t.Fatal(err)
			}
			if !wasCut(ended) {
				t.Fatal("the download goes on without the node")
			}
			if got := n.reported(1); got < a.Load() {
				t.Errorf("A has %d bytes, reported are %d", a.Load(), got)
			}
		})
	}
}

// What the new core needs has to be there and be right before the running one
// is stopped: otherwise the process ends, and the node is down for as long as
// the panel is.
func TestFailedReloadLeavesTheNodeRunning(t *testing.T) {
	for _, tt := range []struct {
		name  string
		spoil func(*testNode)
	}{
		{"no user list", func(n *testNode) { n.broken = "/user" }},
		{"a rule the core refuses", func(n *testNode) { n.blocked = "geosite:nowhere" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := startTestNode(t)
			_, ended := n.download(t, uuidA)
			n.change(func() { tt.spoil(n) })
			err := reload(n.config, &n.nodes, &n.core)
			var fatal *fatalReloadError
			if err == nil || errors.As(err, &fatal) {
				t.Fatalf("reload = %v, want an error the node survives", err)
			}
			select {
			case <-ended:
				t.Error("the customer was disconnected")
			default:
			}
			n.download(t, uuidB)
		})
	}
}
