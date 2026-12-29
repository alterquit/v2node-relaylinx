package panel

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A panel whose server is off does not refuse the connection: nothing comes
// back at all. The traffic of the whole outage has to be kept.
func TestReportToSilentHostIsNotDelivered(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	raw, _ := ln.(*net.TCPListener).SyscallConn()
	raw.Control(func(fd uintptr) { syscall.Listen(int(fd), 0) })
	for i := 0; ; i++ { // fill the queue; from then on the kernel drops who comes
		c, err := net.DialTimeout("tcp", ln.Addr().String(), 300*time.Millisecond)
		if err != nil {
			break
		}
		defer c.Close()
		if i == 10 {
			t.Skip("this system does not drop connections")
		}
	}
	c := newTestClient(t, "http://"+ln.Addr().String())
	err = c.ReportUserTraffic(context.Background(), []UserTraffic{{UID: 1, Upload: 10, Download: 20}})
	if err == nil || !RequestNotDelivered(err) {
		t.Fatalf("no connection was made, but the report counts as sent: %v", err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("token leaked in error: %v", err)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(3 * time.Second) }))
	defer slow.Close()
	err = newTestClient(t, slow.URL).ReportUserTraffic(context.Background(), []UserTraffic{{UID: 1, Upload: 10, Download: 20}})
	if err == nil || RequestNotDelivered(err) {
		t.Fatalf("the panel has the report and may have counted it: %v", err)
	}
}

// tunnel stands between the node and the panel and can go dead: what is
// connected stays so, but nothing passes any more. New connections work.
type tunnel struct {
	net.Listener
	dead atomic.Int64 // connections up to this one are dead
}

func newTunnel(t *testing.T, to string) *tunnel {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	tu := &tunnel{Listener: ln}
	go func() {
		for n := int64(1); ; n++ {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", to)
			if err != nil {
				a.Close()
				continue
			}
			pass := func(dst, src net.Conn) {
				for buf := make([]byte, 4096); ; {
					m, err := src.Read(buf)
					if err != nil {
						dst.Close()
						return
					}
					if tu.dead.Load() < n {
						dst.Write(buf[:m])
					}
				}
			}
			go pass(a, b)
			go pass(b, a)
		}
	}()
	return tu
}

func TestDeadConnectionIsNotUsedForever(t *testing.T) {
	defer func(d time.Duration) { connCheck = d }(connCheck)
	connCheck = 200 * time.Millisecond
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Error("not HTTP/2, the test shows nothing")
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	way := newTunnel(t, srv.Listener.Addr().String())
	c := newTestClient(t, "https://"+way.Addr().String())
	c.client.SetTLSClientConfig(&tls.Config{InsecureSkipVerify: true})
	report := func() error {
		return c.ReportUserTraffic(context.Background(), []UserTraffic{{UID: 1, Upload: 10, Download: 20}})
	}
	if err := report(); err != nil {
		t.Fatal(err)
	}
	way.dead.Store(1)
	time.Sleep(time.Second)
	if err := report(); err != nil {
		t.Fatalf("the panel can be reached, but the node waits on the dead connection: %v", err)
	}
}
