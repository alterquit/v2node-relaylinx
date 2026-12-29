package node

import (
	"context"
	"errors"
	"fmt"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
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
		if err := n.controllers[i].fetchUsers(context.Background()); err != nil {
			return nil, err
		}
		n.NodeInfos[i] = info
	}
	return n, nil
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

// Close stops every node.
func (n *Node) Close() error { return n.Handover(nil) }

// Handover stops every node for next, which takes over in a reload. Only the
// nodes that are not in next lose their connections.
func (n *Node) Handover(next *Node) error {
	goesOn := map[string]bool{}
	if next != nil {
		for _, info := range next.NodeInfos {
			goesOn[info.Tag] = true
		}
	}
	var errs []error
	for _, c := range n.controllers {
		if c == nil {
			continue
		}
		// Keep closing the others so each one still reports its traffic.
		end := c.Close
		if goesOn[c.tag] {
			end = c.Handover
		}
		if err := end(); err != nil {
			log.Errorf("close controller failed: %v", err)
			errs = append(errs, err)
		}
	}
	n.controllers = nil
	return errors.Join(errs...)
}
