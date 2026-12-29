package node

import (
	"context"
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/task"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/core"
	"github.com/wyx2685/v2node/limiter"
)

type Controller struct {
	server                  *core.V2Core
	apiClient               *panel.Client
	tag                     string
	limiter                 *limiter.Limiter
	userList                []panel.UserInfo
	emptyLists              int // empty user lists in a row
	aliveMap                map[int]int
	conf                    *conf.NodeConfig
	info                    *panel.NodeInfo
	nodeInfoMonitorPeriodic *task.Task
	userReportPeriodic      *task.Task
	renewCertPeriodic       *task.Task
	auditPeriodic           *task.Task
	audit                   *auditor
}

// NewController return a Node controller with default parameters.
func NewController(api *panel.Client, conf *conf.NodeConfig, info *panel.NodeInfo) *Controller {
	controller := &Controller{
		apiClient: api,
		info:      info,
		conf:      conf,
		audit:     auditorFor(conf.APIHost, conf.NodeID),
	}
	return controller
}

// fetchUsers gets what Start needs from the panel, which can be slow or fail.
func (c *Controller) fetchUsers(ctx context.Context) (err error) {
	users, err := c.apiClient.GetUserList(ctx)
	if err != nil {
		return fmt.Errorf("get user list error: %w", err)
	}
	c.aliveMap, err = c.apiClient.GetUserAlive(ctx)
	if err != nil {
		return fmt.Errorf("failed to get user alive list: %w", err)
	}
	if users == nil {
		users = []panel.UserInfo{}
	}
	c.userList = users
	return nil
}

// Start implement the Start() function of the service interface
func (c *Controller) Start(x *core.V2Core) error {
	// Init Core
	c.server = x
	var err error
	// First fetch Node Info
	node := c.info
	if node == nil {
		c.info, err = c.apiClient.GetNodeInfo(context.Background())
		if err != nil {
			return fmt.Errorf("get node info error: %s", err)
		}
		node = c.info
	}
	if c.userList == nil {
		if err = c.fetchUsers(context.Background()); err != nil {
			return err
		}
	}
	if len(c.userList) == 0 {
		// Start anyway: users assigned later are picked up by the next sync,
		// instead of the service failing and restarting in a loop.
		log.WithField("tag", node.Tag).Warn("Panel returned no users for this node yet")
	}
	c.tag = node.Tag

	// add limiter
	l := limiter.AddLimiter(c.info.Type, c.tag, c.userList, c.aliveMap)
	c.limiter = l
	if node.Security == panel.Tls {
		err = c.requestCert()
		if err != nil {
			return fmt.Errorf("request cert error: %s", err)
		}
	}
	// Add new tag
	err = c.server.AddNode(c.tag, node)
	if err != nil {
		return fmt.Errorf("add new node error: %s", err)
	}
	added, err := c.server.AddUsers(&core.AddUsersParams{
		Tag:      c.tag,
		Users:    c.userList,
		NodeInfo: node,
	})
	if err != nil {
		if added == 0 && len(c.userList) > 0 {
			return fmt.Errorf("add users error: %s", err)
		}
		// Some users were rejected by the core (e.g. malformed keys); serve
		// the rest rather than taking the whole node down.
		log.WithField("tag", c.tag).WithError(err).Warn("Some users could not be added")
		c.userList = withoutFailed(c.userList, err)
	}
	if len(c.userList) > 0 { // one empty list says little, see emptyLists
		c.server.DropOthers(c.tag, c.userList)
	}
	log.WithField("tag", c.tag).Infof("Added %d new users", added)
	c.info = node
	c.audit.started(node)
	c.limiter.CountConns.Store(c.audit.wantsConns())
	c.startTasks(node)
	return nil
}

// Close stops the node: its connections end, and the last report holds all of
// their traffic.
func (c *Controller) Close() error { return c.close(false) }

// Handover stops the node for a reload in which it goes on: the connections
// stay open, and the new core reports them.
func (c *Controller) Handover() error { return c.close(true) }

func (c *Controller) close(goesOn bool) error {
	if c.nodeInfoMonitorPeriodic != nil {
		c.nodeInfoMonitorPeriodic.Close()
	}
	if c.userReportPeriodic != nil {
		// Not cut off: the panel may be counting the report it is sending.
		c.userReportPeriodic.CloseAfter(5 * time.Second)
	}
	if c.renewCertPeriodic != nil {
		c.renewCertPeriodic.Close()
	}
	if c.auditPeriodic != nil {
		c.auditPeriodic.Close()
	}
	if c.server == nil {
		return nil
	}
	var err error
	if !goesOn {
		// First of all: with a panel that takes its time, connections would
		// still be busy after the last report was made up.
		err = c.server.DelNode(c.tag)
		c.server.EndConnections(c.tag)
	}
	// Push the traffic counted since the last report before the counters go
	// away with the core. Without this every reload or restart silently lost
	// up to one push interval of traffic for all users.
	if c.limiter != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		flushErr := c.flushUserTraffic(ctx)
		if flushErr != nil {
			log.WithField("tag", c.tag).WithError(flushErr).Warn("Final traffic report failed")
		}
		cancel()
		c.audit.addConns(c.limiter.TakeConns())
		// On a reload the records stay in memory for the next controller.
		if stopping.Load() && flushErr == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			c.audit.sync(ctx, c.apiClient)
			cancel()
		}
	}
	limiter.DeleteLimiter(c.tag)
	if goesOn {
		err = c.server.DelNode(c.tag)
	}
	if err != nil {
		return fmt.Errorf("del node error: %s", err)
	}
	return nil
}
