package core

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/format"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/limiter"
	"github.com/xtls/xray-core/common/buf"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/session"
)

// No customer may reach what listens on the node itself or in its private
// network, whatever the node's protocol. The names are the ones the core's
// inbounds give themselves.
func TestPrivateNetworkIsOutOfReach(t *testing.T) {
	allow := `{"tag":"allow","protocol":"freedom","settings":{"finalRules":[{"action":"allow","ip":["127.0.0.1/32"]}]}}`
	own := `{"tag":"own","protocol":"freedom"}`
	reaches := func(t *testing.T, name string, routes []panel.Route) bool {
		local, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer local.Close()
		reached := make(chan struct{})
		go func() {
			if c, err := local.Accept(); err == nil {
				close(reached)
				c.Close()
			}
		}()
		const tag = "test-private"
		vc := New(&conf.Conf{LogConfig: conf.LogConfig{Level: "error", Access: "none"}})
		if err := vc.Start([]*panel.NodeInfo{{Tag: tag, Common: &panel.CommonNode{Routes: routes}}}); err != nil {
			t.Fatal(err)
		}
		defer vc.Close()
		limiter.Init()
		limiter.AddLimiter(name, tag, []panel.UserInfo{{Id: 7, Uuid: visionUser}}, nil)
		user := &protocol.MemoryUser{Email: format.UserTag(tag, visionUser)}
		vc.dispatcher.RegisterUser(user.Email)
		ctx := session.ContextWithInbound(context.Background(), &session.Inbound{
			Name: name, Tag: tag, User: user, CanSpliceCopy: 3, Source: xnet.TCPDestination(xnet.ParseAddress("192.0.2.1"), 1),
		})
		link, err := vc.dispatcher.Dispatch(ctx, xnet.DestinationFromAddr(local.Addr()))
		if err != nil {
			t.Fatal(err)
		}
		b := buf.New()
		io.WriteString(b, "x")
		link.Writer.WriteMultiBuffer(buf.MultiBuffer{b})
		select {
		case <-reached:
			return true
		case <-time.After(300 * time.Millisecond):
			return false
		}
	}
	for _, name := range []string{"vless", "vmess", "trojan", "shadowsocks", "shadowsocks-2022-multi", "hysteria", "tuic", "anytls"} {
		t.Run(name, func(t *testing.T) {
			if reaches(t, name, nil) {
				t.Error("reached by the node's default route")
			}
			if reaches(t, name, []panel.Route{{Action: "default_out", ActionValue: &own}}) {
				t.Error("reached by an outbound of the panel that does not allow it")
			}
			if !reaches(t, name, []panel.Route{{Action: "default_out", ActionValue: &allow}}) {
				t.Error("not reached where the panel allows it")
			}
		})
	}
}
