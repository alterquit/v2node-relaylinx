package core

import (
	"fmt"
	"runtime/debug"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/inbound"
)

// Check tells whether a node could run with this config, without touching
// anything that runs on this core: it builds the node's inbound, DNS servers,
// outbounds and routing rules, adds one of its users to the inbound, and lets
// go of all of it again. A value the core cannot take is found here, while the
// nodes are still running.
//
// With listen it also opens the node's port for a moment. Leave it out for a
// port that one of the running nodes holds.
func (v *V2Core) Check(info *panel.NodeInfo, users []panel.UserInfo, listen bool) (err error) {
	defer func() {
		// A value nobody expected must not end the process either.
		if r := recover(); r != nil {
			log.WithField("tag", info.Tag).Debugf("panic while checking the node config: %v\n%s", r, debug.Stack())
			err = fmt.Errorf("the core cannot handle this config: %v", r)
		}
	}()
	if v.Server == nil {
		return fmt.Errorf("the core is not running")
	}
	in, err := buildInbound(info, info.Tag)
	if err != nil {
		return fmt.Errorf("build inbound error: %s", err)
	}
	dnsConfig, outbounds, routerConfig, err := GetCustomConfig([]*panel.NodeInfo{info})
	if err != nil {
		return fmt.Errorf("build routes error: %s", err)
	}
	parts := []interface{}{dnsConfig, routerConfig}
	for _, o := range outbounds {
		parts = append(parts, o)
	}
	for _, part := range parts {
		obj, err := core.CreateObject(v.Server, part)
		if err != nil {
			return fmt.Errorf("build routes error: %s", err)
		}
		_ = common.Close(obj)
	}

	obj, err := core.CreateObject(v.Server, in)
	if err != nil {
		return fmt.Errorf("add inbound error: %s", err)
	}
	defer common.Close(obj)
	handler, ok := obj.(inbound.Handler)
	if !ok {
		return fmt.Errorf("add inbound error: not an inbound handler")
	}
	if err := checkUsers(handler, info, users); err != nil {
		return fmt.Errorf("add users error: %s", err)
	}
	if listen {
		if err := handler.Start(); err != nil {
			return fmt.Errorf("listen error: %s", err)
		}
	}
	return nil
}

// checkUsers fails when the inbound takes none of the users.
func checkUsers(handler inbound.Handler, info *panel.NodeInfo, users []panel.UserInfo) error {
	if len(users) == 0 {
		return nil
	}
	man, err := userManagerOf(handler, info.Tag)
	if err != nil {
		return err
	}
	accounts, err := buildUsers(info.Tag, info, users)
	if err != nil {
		return err
	}
	for _, a := range accounts {
		if _, err = addUser(man, a); err == nil {
			return nil
		}
	}
	return err
}
