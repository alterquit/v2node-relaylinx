package node

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/format"
	"github.com/wyx2685/v2node/conf"
	vCore "github.com/wyx2685/v2node/core"
)

const (
	syncToken = "s3cr3t-sync-token"
	uuidA     = "00000000-0000-4000-8000-00000000000a"
	uuidB     = "00000000-0000-4000-8000-00000000000b"
)

// syncPanel answers what a running node reads, as v2board does.
type syncPanel struct {
	mu    sync.Mutex
	port  int
	users []panel.UserInfo
	etag  string        // of users; an equal If-None-Match gets a 304
	hold  chan struct{} // when set, paths in slow wait for it
	slow  string
	asked chan string // every path that waits
}

func (p *syncPanel) set(etag string, users ...panel.UserInfo) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.etag, p.users = etag, append([]panel.UserInfo{}, users...)
}

// block makes the panel hang on path until the returned func is called.
func (p *syncPanel) block(path string) (release func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	hold := make(chan struct{})
	p.hold, p.slow = hold, path
	return sync.OnceFunc(func() {
		p.mu.Lock()
		p.hold, p.slow = nil, ""
		p.mu.Unlock()
		close(hold)
	})
}

func (p *syncPanel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	hold, slow := p.hold, p.slow
	port, users, etag := p.port, p.users, p.etag
	p.mu.Unlock()
	if hold != nil && strings.HasSuffix(r.URL.Path, slow) {
		select {
		case p.asked <- r.URL.Path:
		default:
		}
		<-hold
	}
	switch r.URL.Path {
	case "/api/v2/server/config":
		json.NewEncoder(w).Encode(map[string]any{"protocol": "vless", "listen_ip": "127.0.0.1", "server_port": port, "network": "tcp"})
	case "/api/v1/server/UniProxy/user":
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		json.NewEncoder(w).Encode(map[string]any{"users": users})
	case "/api/v1/server/UniProxy/alivelist":
		json.NewEncoder(w).Encode(map[string]any{"alive": map[string]int{}})
	case "/api/v1/server/UniProxy/push", "/api/v1/server/UniProxy/alive":
		json.NewEncoder(w).Encode(map[string]any{"data": true})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func syncSetup(t *testing.T) (*syncPanel, *Controller, *vCore.V2Core) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &syncPanel{port: l.Addr().(*net.TCPAddr).Port, asked: make(chan string, 16)}
	l.Close()
	p.set(`"one"`, panel.UserInfo{Id: 1, Uuid: uuidA})
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	none := 0
	api, err := panel.New(&conf.NodeConfig{APIHost: srv.URL, NodeID: 7, Key: syncToken, Timeout: 1, RetryCount: &none})
	if err != nil {
		t.Fatal(err)
	}
	info, err := api.GetNodeInfo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	core := vCore.New(conf.New())
	if err := core.Start([]*panel.NodeInfo{info}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { core.Close() })
	return p, NewController(api, &conf.NodeConfig{APIHost: srv.URL, NodeID: 7}, info), core
}

// serves reports whether the node knows the user.
func serves(c *Controller, uuid string) bool {
	_, ok := c.limiter.UserLimitInfo.Load(format.UserTag(c.tag, uuid))
	return ok
}

// The panel's 304 stands for a list the node must have taken over.
func TestSlowOnlineListDoesNotLoseUserChanges(t *testing.T) {
	p, c, core := syncSetup(t)
	if err := c.Start(core); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	p.set(`"two"`, panel.UserInfo{Id: 2, Uuid: uuidB}) // B paid, A expired
	release := p.block("/alivelist")
	defer release()
	c.nodeInfoMonitor(context.Background())
	release()
	c.nodeInfoMonitor(context.Background())
	if serves(c, uuidA) || !serves(c, uuidB) {
		t.Fatalf("after two syncs: A %v, B %v; want only B", serves(c, uuidA), serves(c, uuidB))
	}
}

func TestSlowOnlineListDoesNotStopTheStart(t *testing.T) {
	p, c, core := syncSetup(t)
	defer p.block("/alivelist")()
	err := c.Start(core)
	if err != nil {
		if strings.Contains(err.Error(), syncToken) {
			t.Error("the error holds the node token")
		}
		t.Fatalf("the node does not start: %v", strings.ReplaceAll(err.Error(), syncToken, "***"))
	}
	c.Close()
}

// A sync that is waiting for the panel when the node stops must not go on
// with a core that is gone.
func TestCloseWaitsForTheSync(t *testing.T) {
	p, c, core := syncSetup(t)
	if err := c.Start(core); err != nil {
		t.Fatal(err)
	}
	p.set(`"two"`, panel.UserInfo{Id: 2, Uuid: uuidB})
	release := p.block("/user")
	defer release()
	c.nodeInfoMonitorPeriodic.Close()
	c.nodeInfoMonitorPeriodic.Start(true)
	<-p.asked
	go func() {
		time.Sleep(200 * time.Millisecond)
		release()
	}()
	c.Close()
	core.Close()
	time.Sleep(500 * time.Millisecond) // a panic would end the test here
}

// One empty answer can be a panel in the middle of an import.
func TestEmptyUserListNeedsConfirming(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(log.StandardLogger().Out)
	p, c, core := syncSetup(t)
	if err := c.Start(core); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sync := func() { c.nodeInfoMonitor(context.Background()) }
	p.set(`"empty"`)
	sync()
	sync()
	if !serves(c, uuidA) {
		t.Fatal("everybody was disconnected by one or two empty lists")
	}
	p.set(`"one"`, panel.UserInfo{Id: 1, Uuid: uuidA})
	sync()
	p.set(`"empty"`)
	sync()
	sync()
	if !serves(c, uuidA) {
		t.Fatal("the count of empty lists did not start again")
	}
	sync()
	if serves(c, uuidA) {
		t.Fatal("a list that stays empty must remove the users")
	}
}
