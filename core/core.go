package core

import (
	"fmt"
	"sync"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/core/app/dispatcher"
	_ "github.com/wyx2685/v2node/core/distro/all"
	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/app/stats"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/inbound"
	"github.com/xtls/xray-core/features/outbound"
	"github.com/xtls/xray-core/features/routing"
	coreConf "github.com/xtls/xray-core/infra/conf"
	"google.golang.org/protobuf/proto"
)

type AddUsersParams struct {
	Tag   string
	Users []panel.UserInfo
	*panel.NodeInfo
}

type V2Core struct {
	Config     *conf.Conf
	ReloadCh   chan struct{}
	access     sync.Mutex
	Server     *core.Instance
	users      *UserMap
	ihm        inbound.Manager
	ohm        outbound.Manager
	dispatcher *dispatcher.DefaultDispatcher
	before     *dispatcher.DefaultDispatcher // of the core this one replaces
}

type UserMap struct {
	uidMap map[string]int
	// removed holds the users that are gone and whose counters are still read:
	// a connection that is being closed adds its last bytes after the removal.
	removed map[string]struct{}
	// pending holds the batches whose report failed.
	pending map[string][]panel.UserTraffic
	mapLock sync.RWMutex
}

func New(config *conf.Conf) *V2Core {
	core := &V2Core{
		Config: config,
		users: &UserMap{
			uidMap: make(map[string]int),
		},
	}
	return core
}

// Continue makes v carry on for the running core it is going to replace in a
// reload: the connections that are open, their traffic and what is still to be
// reported pass to v. Call it before old is closed and before v starts.
func (v *V2Core) Continue(old *V2Core) {
	v.users, v.before = old.users, old.dispatcher
}

// Prepare builds everything from the panel's settings that can be wrong in
// them, so that a reload finds out while the running core is still there.
func (v *V2Core) Prepare(infos []*panel.NodeInfo) error {
	for _, info := range infos {
		if info.Security == panel.Tls {
			continue // needs the certificate, which the node gets when it starts
		}
		if _, err := buildInbound(info, info.Tag); err != nil {
			return fmt.Errorf("node %s: %w", info.Tag, err)
		}
	}
	v.access.Lock()
	defer v.access.Unlock()
	server, err := getCore(v.Config, infos)
	if err != nil {
		return err
	}
	v.Server = server
	return nil
}

func (v *V2Core) Start(infos []*panel.NodeInfo) error {
	v.access.Lock()
	defer v.access.Unlock()
	if v.Server == nil {
		server, err := getCore(v.Config, infos)
		if err != nil {
			return err
		}
		v.Server = server
	}
	if err := v.Server.Start(); err != nil {
		return err
	}
	v.ihm = v.Server.GetFeature(inbound.ManagerType()).(inbound.Manager)
	v.ohm = v.Server.GetFeature(outbound.ManagerType()).(outbound.Manager)
	v.dispatcher = v.Server.GetFeature(routing.DispatcherType()).(*dispatcher.DefaultDispatcher)
	if v.before != nil {
		v.dispatcher.Continue(v.before)
		v.before = nil
	}
	return nil
}

func (v *V2Core) Close() error {
	v.access.Lock()
	defer v.access.Unlock()
	v.Config = nil
	v.ihm = nil
	v.ohm = nil
	v.dispatcher = nil
	if v.Server == nil {
		return nil
	}
	err := v.Server.Close()
	v.Server = nil
	return err
}

// coreLogLevel is the level of Xray's own log. At "info" it writes several
// lines for every connection, with the site the customer opens. "info" is also
// what a config without a level gets, and is meant for what the node says
// about itself, so only "debug" asks for those lines.
func coreLogLevel(level string) string {
	switch level {
	case "", "info":
		return "warning"
	}
	return level
}

func getCore(c *conf.Conf, infos []*panel.NodeInfo) (*core.Instance, error) {
	// Log Config
	coreLogConfig := &coreConf.LogConfig{
		LogLevel:  coreLogLevel(c.LogConfig.Level),
		AccessLog: c.LogConfig.Access,
		ErrorLog:  c.LogConfig.Output,
	}
	// Custom config
	dnsConfig, outBoundConfig, routeConfig, err := GetCustomConfig(infos)
	if err != nil {
		return nil, fmt.Errorf("failed to build custom config: %w", err)
	}
	// Inbound config
	var inBoundConfig []*core.InboundHandlerConfig

	// Policy config
	levelPolicyConfig := &coreConf.Policy{
		StatsUserUplink:   true,
		StatsUserDownlink: true,
		Handshake:         proto.Uint32(4),
		ConnectionIdle:    proto.Uint32(120),
		UplinkOnly:        proto.Uint32(2),
		DownlinkOnly:      proto.Uint32(4),
		BufferSize:        proto.Int32(128),
	}
	corePolicyConfig := &coreConf.PolicyConfig{}
	corePolicyConfig.Levels = map[uint32]*coreConf.Policy{0: levelPolicyConfig}
	policyConfig, err := corePolicyConfig.Build()
	if err != nil {
		return nil, fmt.Errorf("failed to build policy config: %w", err)
	}
	logConfig := coreLogConfig.Build()
	// Build Xray conf
	config := &core.Config{
		App: []*serial.TypedMessage{
			serial.ToTypedMessage(logConfig),
			serial.ToTypedMessage(&dispatcher.Config{}),
			serial.ToTypedMessage(&stats.Config{}),
			serial.ToTypedMessage(&proxyman.InboundConfig{}),
			serial.ToTypedMessage(&proxyman.OutboundConfig{}),
			serial.ToTypedMessage(policyConfig),
			serial.ToTypedMessage(dnsConfig),
			serial.ToTypedMessage(routeConfig),
		},
		Inbound:  inBoundConfig,
		Outbound: outBoundConfig,
	}
	server, err := core.New(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create instance: %w", err)
	}
	log.Info("Xray Core Version: ", core.Version())
	return server, nil
}
