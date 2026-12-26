package reality

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	xtls "github.com/xtls/reality"
	xnet "github.com/xtls/xray-core/common/net"
	xreality "github.com/xtls/xray-core/transport/internet/reality"
)

// A REALITY node hands every visitor who does not sign in to its decoy. The
// decoy's host often serves other sites too (a CDN, managed hosting), and then
// the node used to be an open forwarder to all of them. These tests stand such
// a host behind a node: it answers for every name and says which site was asked.

const decoyName = "www.decoy.test"

type sharedHost struct {
	addr  string
	bytes atomic.Int64 // what reached it from the node
	ended atomic.Int64 // connections that are over
}

type countedConn struct {
	*net.TCPConn
	h    *sharedHost
	once sync.Once
}

func (c *countedConn) Read(b []byte) (int, error) {
	n, err := c.TCPConn.Read(b)
	c.h.bytes.Add(int64(n))
	return n, err
}

func (c *countedConn) Close() error {
	c.once.Do(func() { c.h.ended.Add(1) })
	return c.TCPConn.Close()
}

type countedListener struct {
	net.Listener
	h *sharedHost
}

func (l countedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &countedConn{TCPConn: c.(*net.TCPConn), h: l.h}, nil
}

func newSharedHost(t *testing.T) *sharedHost {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "shared host"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{decoyName, "www.other.test"},
	}, &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "shared host"}}, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &sharedHost{addr: l.Addr().String()}
	srv := &http.Server{
		Handler:   http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "site "+r.Host) }),
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}},
		ErrorLog:  log.New(io.Discard, "", 0),
	}
	go srv.ServeTLS(countedListener{l, h}, "", "")
	t.Cleanup(func() { srv.Close() })
	return h
}

type realityNode struct {
	addr   string
	client func(fingerprint string) *xreality.Config
	failed chan error
}

// newRealityNode listens as the core's TCP transport does; whoever signs in gets an echo.
func newRealityNode(t *testing.T, host *sharedHost) *realityNode {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	shortID := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	conf := (&xreality.Config{
		Type: "tcp", Dest: host.addr, ServerNames: []string{decoyName}, PrivateKey: key.Bytes(), ShortIds: [][]byte{shortID},
	}).GetREALITYConfig()
	// At start a node looks at its decoy by itself, with two connections for each of three kinds of client.
	// It does so once per address, and with -count a port can come back.
	_, known := xtls.GlobalPostHandshakeRecordsLens.Load(host.addr + " " + decoyName + " 0")
	xtls.DetectPostHandshakeRecordsLens(conf)
	for i := 0; !known && host.ended.Load() < 6; i++ {
		if i == 500 {
			t.Fatal("the node's own look at its decoy does not end")
		}
		time.Sleep(20 * time.Millisecond)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	n := &realityNode{addr: l.Addr().String(), failed: make(chan error, 64), client: func(fingerprint string) *xreality.Config {
		return &xreality.Config{
			Fingerprint: fingerprint, ServerName: decoyName, PublicKey: key.PublicKey().Bytes(), ShortId: shortID, SpiderX: "/",
		}
	}}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				rc, err := xreality.Server(c, conf)
				if err != nil {
					n.failed <- err
					return
				}
				defer rc.Close()
				io.Copy(rc, rc)
			}()
		}
	}()
	return n
}

func (n *realityNode) dial(t *testing.T) *net.TCPConn {
	t.Helper()
	c, err := net.Dial("tcp", n.addr)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	t.Cleanup(func() { c.Close() })
	return c.(*net.TCPConn)
}

// hello is what a TLS client sends first.
func hello(t *testing.T, name string, max uint16) []byte {
	t.Helper()
	here, there := net.Pipe()
	defer here.Close()
	go func() {
		c := tls.Client(there, &tls.Config{ServerName: name, InsecureSkipVerify: true, MaxVersion: max})
		c.Handshake()
		there.Close()
	}()
	head := make([]byte, 5)
	if _, err := io.ReadFull(here, head); err != nil {
		t.Fatal(err)
	}
	body := make([]byte, int(head[3])<<8|int(head[4]))
	if _, err := io.ReadFull(here, body); err != nil {
		t.Fatal(err)
	}
	return append(head, body...)
}

func TestRealityRefusesOtherSites(t *testing.T) {
	host := newSharedHost(t)
	node := newRealityNode(t, host)
	broken := hello(t, decoyName, tls.VersionTLS13)
	broken[43] = 0xff // a session id longer than the message

	const unknownName, decodeError = 112, 50
	for _, tt := range []struct {
		name   string
		send   []byte
		pieces int
		alert  byte
	}{
		{"another site, TLS 1.3", hello(t, "www.other.test", tls.VersionTLS13), 1, unknownName},
		{"another site, TLS 1.2", hello(t, "www.other.test", tls.VersionTLS12), 1, unknownName},
		{"a name below ours", hello(t, "x."+decoyName, tls.VersionTLS13), 1, unknownName},
		{"no name", hello(t, "", tls.VersionTLS13), 1, unknownName},
		{"another site, in pieces", hello(t, "www.other.test", tls.VersionTLS13), 5, unknownName},
		{"unreadable", broken, 1, decodeError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := host.bytes.Load()
			c := node.dial(t)
			for i := 0; i < tt.pieces; i++ {
				c.Write(tt.send[len(tt.send)*i/tt.pieces : len(tt.send)*(i+1)/tt.pieces])
				if tt.pieces > 1 {
					time.Sleep(20 * time.Millisecond)
				}
			}
			got, err := io.ReadAll(c)
			if want := []byte{21, 3, 3, 0, 2, 2, tt.alert}; err != nil || !bytes.Equal(got, want) {
				t.Errorf("answer = % x, %v; want % x and the end", got, err, want)
			}
			if n := host.bytes.Load() - before; n != 0 {
				t.Errorf("%d bytes reached the decoy's host", n)
			}
			select {
			case <-node.failed:
			case <-time.After(5 * time.Second):
				t.Error("the node still holds the connection")
			}
		})
	}
}

// Whoever looks at the node with the decoy's own name must still see the decoy.
func TestRealityStillShowsTheDecoy(t *testing.T) {
	host := newSharedHost(t)
	node := newRealityNode(t, host)
	for _, tt := range []struct {
		name, sni string
		max       uint16
	}{
		{"TLS 1.3", decoyName, tls.VersionTLS13},
		{"TLS 1.2", decoyName, tls.VersionTLS12},
		{"capital letters", strings.ToUpper(decoyName), tls.VersionTLS13},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := tls.Client(node.dial(t), &tls.Config{ServerName: tt.sni, InsecureSkipVerify: true, MaxVersion: tt.max})
			for i := 0; i < 2; i++ {
				fmt.Fprintf(c, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", decoyName)
			}
			r := bufio.NewReader(c)
			for i := 0; i < 2; i++ {
				resp, err := http.ReadResponse(r, nil)
				if err != nil {
					t.Fatal(err)
				}
				if body, _ := io.ReadAll(resp.Body); string(body) != "site "+decoyName {
					t.Fatalf("body = %q", body)
				}
			}
			if cn := c.ConnectionState().PeerCertificates[0].Subject.CommonName; cn != "shared host" {
				t.Errorf("certificate of %q", cn)
			}
		})
	}
	t.Run("plain HTTP", func(t *testing.T) {
		c := node.dial(t)
		io.WriteString(c, "GET / HTTP/1.1\r\nHost: "+decoyName+"\r\n\r\n")
		got, _ := io.ReadAll(c)
		if !strings.HasPrefix(string(got), "HTTP/1.0 400 Bad Request") {
			t.Errorf("answer = %q, want the decoy's own", got)
		}
	})
}

// Customers sign in as before, also while strangers are being refused.
func TestRealitySignIn(t *testing.T) {
	host := newSharedHost(t)
	node := newRealityNode(t, host)
	other := hello(t, "www.other.test", tls.VersionTLS13)
	for i := 0; i < 20; i++ {
		go func() {
			if c, err := net.Dial("tcp", node.addr); err == nil {
				c.Write(other)
				io.Copy(io.Discard, c)
				c.Close()
			}
		}()
	}
	for _, fingerprint := range []string{"chrome", "firefox", "safari"} {
		t.Run(fingerprint, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			raw := node.dial(t)
			c, err := xreality.UClient(raw, node.client(fingerprint), ctx, xnet.DestinationFromAddr(raw.RemoteAddr()))
			if err != nil {
				t.Fatal(err)
			}
			if !c.(*xreality.UConn).Verified {
				t.Fatal("the node did not prove itself: the client saw the decoy")
			}
			want := make([]byte, 200_000)
			rand.Read(want)
			go c.Write(want)
			got := make([]byte, len(want))
			if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("echo differs, %v", err)
			}
		})
	}
}
