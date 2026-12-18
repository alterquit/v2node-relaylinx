package node

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/spool"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/core"
)

type Node struct {
	controllers []*Controller
	NodeInfos   []*panel.NodeInfo
}

func New(nodes []conf.NodeConfig) (*Node, error) {
	n := &Node{
		controllers: make([]*Controller, len(nodes)),
		NodeInfos:   make([]*panel.NodeInfo, len(nodes)),
	}
	for i, node := range nodes {
		p, err := panel.New(&node)
		if err != nil {
			return nil, err
		}
		info, err := p.GetNodeInfo(context.Background())
		if err != nil {
			return nil, err
		}
		n.controllers[i] = NewController(p, &node, info)
		n.NodeInfos[i] = info
	}
	warnOrphanSpools(nodes)
	return n, nil
}

// warnOrphanSpools logs spool folders that still hold v3 traffic batches but
// belong to no configured node (ApiHost or NodeID changed). Nothing sends
// from them, so their traffic would otherwise sit there unnoticed.
func warnOrphanSpools(nodes []conf.NodeConfig) {
	inUse := make(map[string][]string)
	for _, n := range nodes {
		if n.SpoolDir != "" {
			base := filepath.Dir(n.SpoolDir)
			inUse[base] = append(inUse[base], n.SpoolDir)
		}
	}
	for base, dirs := range inUse {
		orphans, err := spool.Orphans(base, dirs)
		if err != nil {
			log.WithError(err).Warn("Check traffic spool folders failed")
			continue
		}
		for _, o := range orphans {
			log.Warnf("%s holds %d v3 traffic batches but no configured node uses it (did ApiHost or NodeID change?). "+
				"Nothing sends them from there: if they belong to a node of this panel, move the files in its pending folder "+
				"into that node's pending folder under %s; batches older than 7 days must not be resent", o.Dir, o.Batches, base)
		}
	}
}

func (n *Node) Start(nodes []conf.NodeConfig, core *core.V2Core) error {
	for i, node := range nodes {
		err := n.controllers[i].Start(core)
		if err != nil {
			return fmt.Errorf("start node controller [%s-%d] error: %s",
				node.APIHost,
				node.NodeID,
				err)
		}
	}
	return nil
}

func (n *Node) Close() error {
	var errs []error
	for _, c := range n.controllers {
		if c == nil {
			continue
		}
		// Keep closing the others so each one still reports its traffic.
		if err := c.Close(); err != nil {
			log.Errorf("close controller failed: %v", err)
			errs = append(errs, err)
		}
	}
	n.controllers = nil
	return errors.Join(errs...)
}
