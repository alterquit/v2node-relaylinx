package core

import (
	"encoding/json"
	"net"
	"strings"
	"testing"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/limiter"
)

func startEmptyCore(t *testing.T) *V2Core {
	t.Helper()
	limiter.Init()
	vc := New(&conf.Conf{LogConfig: conf.LogConfig{Level: "error", Access: "none"}})
	if err := vc.Start(nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vc.Close() })
	return vc
}

func strPtr(s string) *string { return &s }

// Values the panel's form lets through and the core does not take.
func TestCheckFindsBadValues(t *testing.T) {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	cf, kf := writeTestCert(t)
	users := []panel.UserInfo{{Id: 1, Uuid: "b831381d-6324-4d53-ad4f-8cda48b30811"}}
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	reality := func(key string) *panel.NodeInfo {
		return &panel.NodeInfo{Type: "vless", Security: panel.Reality, Common: &panel.CommonNode{Network: "tcp", NetworkSettings: raw(`{}`),
			TlsSettings: panel.TlsSettings{ServerName: "www.example.com", ServerPort: "443", PrivateKey: key, ShortId: "6ba85179e30d4fc2"}}}
	}
	ws := func(settings string) *panel.NodeInfo {
		return &panel.NodeInfo{Type: "vless", Common: &panel.CommonNode{Network: "ws", NetworkSettings: raw(settings)}}
	}
	withRoute := func(r panel.Route) *panel.NodeInfo {
		i := ws(`{"path":"/ws"}`)
		i.Common.Routes = []panel.Route{r}
		return i
	}
	cases := []struct {
		name string
		info *panel.NodeInfo
		want string // "" means it can run
	}{
		{"good", ws(`{"path":"/ws","heartbeatPeriod":30}`), ""},
		{"number as text", ws(`{"path":"/ws","heartbeatPeriod":"30"}`), "ws settings"},
		{"settings are a list", ws(`["path"]`), "ws settings"},
		{"unknown network", &panel.NodeInfo{Type: "vless", Common: &panel.CommonNode{Network: "quic", NetworkSettings: raw(`{}`)}}, "network"},
		{"good reality key", reality("eCbQ7Ri0DpcB1b0Hj6GxBz3-3fAd6Ss0eAVdTg7bVHM"), ""},
		{"bad reality key", reality("not-a-key"), "build inbound"},
		{"unknown cipher", &panel.NodeInfo{Type: "shadowsocks", Common: &panel.CommonNode{Cipher: "aes-128-foo"}}, "cipher"},
		{"certificate file missing", &panel.NodeInfo{Type: "trojan", Security: panel.Tls, Common: &panel.CommonNode{
			CertInfo: &panel.CertInfo{CertMode: "file", CertFile: cf + ".gone", KeyFile: kf}}}, "build inbound"},
		{"unknown obfs", &panel.NodeInfo{Type: "hysteria2", Security: panel.Tls, Common: &panel.CommonNode{
			CertInfo: &panel.CertInfo{CertMode: "file", CertFile: cf, KeyFile: kf}, Obfs: "nonsense", ObfsPassword: "x"}}, "build inbound"},
		{"good route", withRoute(panel.Route{Action: "block_ip", Match: []string{"192.0.2.0/24"}}), ""},
		{"bad route", withRoute(panel.Route{Action: "block_ip", Match: []string{"192.0.2.0/240"}}), "routes"},
		{"bad port rule", withRoute(panel.Route{Action: "block_port", Match: []string{"99999999"}}), "routes"},
		// Logged and left out, as before: the node runs without that outbound.
		{"bad outbound", withRoute(panel.Route{Action: "default_out", ActionValue: strPtr(`{"tag":"x","protocol":"nonsense"}`)}), ""},
	}
	vc := startEmptyCore(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			network := "tcp"
			if c.info.Type == "hysteria2" {
				network = "udp"
			}
			c.info.Tag = "test"
			c.info.Common.ListenIP = "127.0.0.1"
			c.info.Common.ServerPort = freePort(t, network)
			err := vc.Check(c.info, users, true)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.want != "" && err == nil:
				t.Fatal("not found")
			case err != nil && !strings.Contains(err.Error(), c.want):
				t.Fatalf("got %q, want something about %q", err, c.want)
			}
			if err != nil {
				t.Log(err)
				return
			}
			// Nothing stays behind: the same node starts for real.
			if err := vc.AddNode("test", c.info); err != nil {
				t.Fatalf("after the check: %v", err)
			}
			if err := vc.DelNode("test"); err != nil {
				t.Fatal(err)
			}
		})
	}

	busy := ws(`{"path":"/ws"}`)
	busy.Tag, busy.Common.ListenIP, busy.Common.ServerPort = "test", "127.0.0.1", taken.Addr().(*net.TCPAddr).Port
	if err := vc.Check(busy, users, true); err == nil || !strings.Contains(err.Error(), "listen") {
		t.Fatalf("a port held by another program: %v", err)
	}
	if err := vc.Check(busy, users, false); err != nil {
		t.Fatalf("without listen: %v", err)
	}
}

// A check next to a running node leaves that node alone.
func TestCheckLeavesTheRunningNodeAlone(t *testing.T) {
	vc := startEmptyCore(t)
	users := []panel.UserInfo{{Id: 1, Uuid: "b831381d-6324-4d53-ad4f-8cda48b30811"}}
	port := freePort(t, "tcp")
	info := &panel.NodeInfo{Type: "shadowsocks", Tag: "n", Common: &panel.CommonNode{Cipher: "aes-128-gcm", ListenIP: "127.0.0.1", ServerPort: port}}
	if err := vc.AddNode("n", info); err != nil {
		t.Fatal(err)
	}
	limiter.AddLimiter("shadowsocks", "n", users, nil)
	if _, err := vc.AddUsers(&AddUsersParams{Tag: "n", Users: users, NodeInfo: info}); err != nil {
		t.Fatal(err)
	}
	handler, _ := vc.ihm.GetHandler(t.Context(), "n")
	for _, cipher := range []string{"aes-256-gcm", "nonsense"} {
		next := *info
		common := *info.Common
		common.Cipher = cipher
		next.Common = &common
		vc.Check(&next, users, false)
	}
	if now, err := vc.ihm.GetHandler(t.Context(), "n"); err != nil || now != handler {
		t.Fatalf("the running inbound changed: %v", err)
	}
	c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(port)))
	if err != nil {
		t.Fatalf("the running node no longer listens: %v", err)
	}
	c.Close()
	if err := vc.DelUsers(users, "n", info); err != nil {
		t.Fatalf("the running node lost its user: %v", err)
	}
}
