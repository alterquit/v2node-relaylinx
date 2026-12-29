package core

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/format"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/limiter"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/log"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
)

type logged struct {
	log.Handler
	mu    sync.Mutex
	lines []string
}

func (l *logged) Handle(m log.Message) {
	if g, ok := m.(*log.GeneralMessage); ok && g.Severity <= log.Severity_Warning {
		l.mu.Lock()
		l.lines = append(l.lines, g.String())
		l.mu.Unlock()
	}
}

// Nothing about a customer in the log of a node as it is installed: not their
// UUID, which is also their password, and not where they go.
func TestDefaultLogSaysNothingAboutCustomers(t *testing.T) {
	if got := coreLogLevel(conf.New().LogConfig.Level); got != "warning" {
		t.Errorf("a config without a level logs the core at %q", got)
	}
	const tag = "test-log"
	vc := New(conf.New())
	if err := vc.Start(nil); err != nil {
		t.Fatal(err)
	}
	defer vc.Close()
	out := &logged{}
	log.RegisterHandler(out)
	limiter.Init()
	l := limiter.AddLimiter("anytls", tag, []panel.UserInfo{{Id: 7, Uuid: visionUser, DeviceLimit: 1}}, map[int]int{7: 5})
	user := &protocol.MemoryUser{Email: format.UserTag(tag, visionUser)}
	vc.dispatcher.RegisterUser(user.Email)
	open := func(to string) error {
		ctx := session.ContextWithInbound(context.Background(), &session.Inbound{
			Name: "anytls", Tag: tag, User: user, CanSpliceCopy: 3, Source: xnet.TCPDestination(xnet.ParseAddress("192.0.2.1"), 1),
		})
		dest, _ := xnet.ParseDestination(to)
		link, err := vc.dispatcher.Dispatch(ctx, dest)
		if err != nil {
			return err
		}
		b := buf.New()
		io.WriteString(b, "x")
		link.Writer.WriteMultiBuffer(buf.MultiBuffer{b})
		return nil
	}
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	closed.Close()
	for _, to := range []string{"tcp:192.168.7.7:80", "tcp:" + closed.Addr().String(), "udp:10.7.7.7:443"} {
		if err := open(to); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(500 * time.Millisecond)
	// The core's inbounds write this error into the log as a warning.
	l.UpdateUser(tag, nil, []panel.UserInfo{{Uuid: visionUser}}, nil)
	err := open("tcp:192.168.7.7:80")
	if err == nil {
		t.Fatal("not refused")
	}
	if strings.Contains(err.Error(), visionUser) {
		t.Errorf("the refusal holds the customer's UUID: %v", err)
	}
	out.mu.Lock()
	defer out.mu.Unlock()
	for _, line := range out.lines {
		for _, secret := range []string{visionUser, "192.0.2.1", "192.168.7.7", "10.7.7.7"} {
			if strings.Contains(line, secret) {
				t.Errorf("logged by default: %s", line)
			}
		}
	}
}
