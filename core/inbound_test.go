package core

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/limiter"
)

func writeTestCert(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "node.test"},
		DNSNames: []string{"node.test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalPKCS8PrivateKey(key)
	cf, kf := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	os.WriteFile(cf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
	os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}), 0o600)
	return cf, kf
}

func freePort(t *testing.T, network string) int {
	t.Helper()
	if network == "udp" {
		c, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		return c.LocalAddr().(*net.UDPAddr).Port
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// Every node type the panel can send must build and start on the bundled
// (stable) Xray-core, with users added and removed at runtime.
func TestAllProtocolsStartOnStableCore(t *testing.T) {
	cf, kf := writeTestCert(t)
	tlsCert := &panel.CertInfo{CertMode: "file", CertFile: cf, KeyFile: kf, CertDomain: "node.test"}
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	cases := []struct {
		name string
		info *panel.NodeInfo
		udp  bool
	}{
		{"vless-tcp", &panel.NodeInfo{Type: "vless", Common: &panel.CommonNode{Network: "tcp", NetworkSettings: raw(`{}`)}}, false},
		{"vless-reality", &panel.NodeInfo{Type: "vless", Security: panel.Reality, Common: &panel.CommonNode{Network: "tcp", NetworkSettings: raw(`{}`), Flow: "xtls-rprx-vision",
			TlsSettings: panel.TlsSettings{ServerName: "www.example.com", ServerPort: "443", PrivateKey: "eCbQ7Ri0DpcB1b0Hj6GxBz3-3fAd6Ss0eAVdTg7bVHM", ShortId: "6ba85179e30d4fc2"}}}, false},
		{"vless-ws-tls", &panel.NodeInfo{Type: "vless", Security: panel.Tls, Common: &panel.CommonNode{Network: "ws", NetworkSettings: raw(`{"path":"/ws"}`), CertInfo: tlsCert}}, false},
		{"vless-xhttp", &panel.NodeInfo{Type: "vless", Common: &panel.CommonNode{Network: "xhttp", NetworkSettings: raw(`{"path":"/x"}`)}}, false},
		{"vmess-grpc", &panel.NodeInfo{Type: "vmess", Common: &panel.CommonNode{Network: "grpc", NetworkSettings: raw(`{"serviceName":"g"}`)}}, false},
		{"trojan-tls", &panel.NodeInfo{Type: "trojan", Security: panel.Tls, Common: &panel.CommonNode{CertInfo: tlsCert}}, false},
		{"shadowsocks-aead", &panel.NodeInfo{Type: "shadowsocks", Common: &panel.CommonNode{Cipher: "aes-128-gcm"}}, false},
		{"shadowsocks-2022", &panel.NodeInfo{Type: "shadowsocks", Common: &panel.CommonNode{Cipher: "2022-blake3-aes-128-gcm", ServerKey: "AAAAAAAAAAAAAAAAAAAAAA=="}}, false},
		{"hysteria2", &panel.NodeInfo{Type: "hysteria2", Security: panel.Tls, Common: &panel.CommonNode{CertInfo: tlsCert, UpMbps: 100, DownMbps: 100,
			Obfs: "salamander", ObfsPassword: `p"a\ss`}}, true},
		{"tuic", &panel.NodeInfo{Type: "tuic", Security: panel.Tls, Common: &panel.CommonNode{CertInfo: tlsCert, CongestionControl: "bbr"}}, true},
		{"anytls", &panel.NodeInfo{Type: "anytls", Security: panel.Tls, Common: &panel.CommonNode{Network: "tcp", CertInfo: tlsCert}}, false},
	}
	limiter.Init()
	vc := New(&conf.Conf{LogConfig: conf.LogConfig{Level: "error", Access: "none"}})
	if err := vc.Start(nil); err != nil {
		t.Fatal(err)
	}
	defer vc.Close()
	users := []panel.UserInfo{{Id: 1, Uuid: "b831381d-6324-4d53-ad4f-8cda48b30811"}, {Id: 2, Uuid: "c1a2b3c4-1111-2222-3333-444455556666"}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			network := "tcp"
			if c.udp {
				network = "udp"
			}
			c.info.Common.Protocol = c.info.Type
			c.info.Common.ListenIP = "127.0.0.1"
			c.info.Common.ServerPort = freePort(t, network)
			tag := "test-" + c.name
			// The check before a reload must never refuse what the core can run.
			c.info.Tag = tag
			if err := vc.Check(c.info, users, true); err != nil {
				t.Fatalf("Check: %v", err)
			}
			if err := vc.AddNode(tag, c.info); err != nil {
				t.Fatalf("AddNode: %v", err)
			}
			limiter.AddLimiter(c.info.Type, tag, users, nil)
			n, err := vc.AddUsers(&AddUsersParams{Tag: tag, Users: users, NodeInfo: c.info})
			if err != nil || n != len(users) {
				t.Fatalf("AddUsers: added %d, err %v", n, err)
			}
			if err := vc.DelUsers(users[:1], tag, c.info); err != nil {
				t.Fatalf("DelUsers: %v", err)
			}
			if err := vc.DelNode(tag); err != nil {
				t.Fatalf("DelNode: %v", err)
			}
		})
	}
}
