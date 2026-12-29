package core

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/format"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/limiter"
	"github.com/xtls/xray-core/core"
	coreConf "github.com/xtls/xray-core/infra/conf"
)

const visionUser = "b831381d-6324-4d53-ad4f-8cda48b30811"

// visionDownload starts a node with a VLESS Vision inbound and a real client,
// and one endless download of a TLS 1.3 site through both. Once the site's own
// TLS is under way the node hands such a download to the kernel (splice).
func visionDownload(t *testing.T) (vc *V2Core, tag string, info *panel.NodeInfo, received *atomic.Int64, ended chan struct{}) {
	t.Helper()
	cf, kf := writeTestCert(t)
	cert, err := tls.LoadX509KeyPair(cf, kf)
	if err != nil {
		t.Fatal(err)
	}
	site, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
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
				if _, err := c.Read(make([]byte, 100)); err != nil {
					return
				}
				for b := make([]byte, 16<<10); err == nil; time.Sleep(time.Millisecond) {
					_, err = c.Write(b)
				}
			}()
		}
	}()

	port := freePort(t, "tcp")
	tag = "test-vision"
	allow := `{"tag":"direct","protocol":"freedom","settings":{"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}`
	info = &panel.NodeInfo{Type: "vless", Security: panel.Tls, Tag: tag, Common: &panel.CommonNode{
		Protocol: "vless", ListenIP: "127.0.0.1", ServerPort: port, Network: "tcp", NetworkSettings: json.RawMessage(`{}`), Flow: "xtls-rprx-vision",
		CertInfo: &panel.CertInfo{CertMode: "file", CertFile: cf, KeyFile: kf, CertDomain: "node.test"},
		Routes:   []panel.Route{{Action: "default_out", ActionValue: &allow}},
	}}
	limiter.Init()
	vc = New(&conf.Conf{LogConfig: conf.LogConfig{Level: "error", Access: "none"}})
	if err := vc.Start([]*panel.NodeInfo{info}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vc.Close() })
	if err := vc.AddNode(tag, info); err != nil {
		t.Fatal(err)
	}
	users := []panel.UserInfo{{Id: 7, Uuid: visionUser}}
	limiter.AddLimiter(info.Type, tag, users, nil)
	if _, err := vc.AddUsers(&AddUsersParams{Tag: tag, Users: users, NodeInfo: info}); err != nil {
		t.Fatal(err)
	}

	door := startClient(t, site.Addr().(*net.TCPAddr).Port, fmt.Sprintf(`{"protocol":"vless",
  "settings":{"vnext":[{"address":"127.0.0.1","port":%d,"users":[{"id":%q,"encryption":"none","flow":"xtls-rprx-vision"}]}]},
  "streamSettings":{"network":"tcp","security":"tls","tlsSettings":%s}}`, port, visionUser, clientTLS(cf, "")))
	c, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", door), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if _, err := io.WriteString(c, "GET\n"); err != nil {
		t.Fatal(err)
	}
	received, ended = new(atomic.Int64), make(chan struct{})
	go func() {
		defer close(ended)
		b := make([]byte, 32<<10)
		for {
			n, err := c.Read(b)
			received.Add(int64(n))
			if err != nil {
				return
			}
		}
	}()
	return
}

// clientTLS is what a client needs to trust the certificate in the file.
func clientTLS(certFile, alpn string) string {
	pemCert, _ := os.ReadFile(certFile)
	block, _ := pem.Decode(pemCert)
	pin := sha256.Sum256(block.Bytes)
	if alpn != "" {
		alpn = `,"alpn":["` + alpn + `"]`
	}
	return fmt.Sprintf(`{"serverName":"node.test","pinnedPeerCertSha256":%q%s}`, hex.EncodeToString(pin[:]), alpn)
}

// startClient runs a customer's app: what connects to the port it returns goes
// through outbound to the given port of 127.0.0.1, as the node sees it.
func startClient(t *testing.T, to int, outbound string) (door int) {
	t.Helper()
	door = freePort(t, "tcp")
	cc := &coreConf.Config{}
	if err := json.Unmarshal(fmt.Appendf(nil, `{"log":{"loglevel":"none","access":"none"},
 "inbounds":[{"listen":"127.0.0.1","port":%d,"protocol":"dokodemo-door","settings":{"address":"127.0.0.1","port":%d,"network":"tcp"}}],
 "outbounds":[%s]}`, door, to, outbound), cc); err != nil {
		t.Fatal(err)
	}
	built, err := cc.Build()
	if err != nil {
		t.Fatal(err)
	}
	client, err := core.New(built)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return door
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; !ok(); i++ {
		if i == 1000 {
			t.Fatal("timed out: ", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A long download has to be in the traffic reports while it runs: a quota that
// is only charged at its end is no quota, and a restart would lose it.
func TestSplicedDownloadIsCountedWhileItRuns(t *testing.T) {
	vc, tag, _, received, _ := visionDownload(t)
	storage := vc.dispatcher.TrafficCounter(tag).GetCounter(format.UserTag(tag, visionUser))
	waitFor(t, "the download", func() bool { return received.Load() > 20<<20 })
	counted, got := storage.DownCounter.Load(), received.Load()
	t.Logf("received %d, counted %d", got, counted)
	if counted < got-4<<20 {
		t.Fatalf("the customer has %d bytes and only %d are counted", got, counted)
	}
}

func TestSplicedDownloadEndsWithItsUser(t *testing.T) {
	vc, tag, info, received, ended := visionDownload(t)
	waitFor(t, "the download", func() bool { return received.Load() > 5<<20 })
	if err := vc.DelUsers([]panel.UserInfo{{Id: 7, Uuid: visionUser}}, tag, info); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the removed user's download goes on")
	}
	var reported int64
	for i := 0; i < 5; i++ { // the last bytes are counted a moment after the end
		list, _ := vc.GetUserTrafficSlice(tag, 1000) // the threshold is for users that stay
		_, down := sum(list)
		reported += down
		time.Sleep(50 * time.Millisecond)
	}
	if got := received.Load(); reported < got {
		t.Fatalf("the customer has %d bytes and %d were reported", got, reported)
	}
	if n := vc.dispatcher.TrafficCounter(tag).Len() + len(vc.users.uidMap) + len(vc.users.removed); n != 0 {
		t.Fatalf("%d leftovers of the removed user", n)
	}
}
