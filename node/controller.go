package node

import (
	"context"
	"fmt"
	"sync"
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
	counters                trafficCounters
	apiClient               panel.API
	tag                     string
	limiter                 *limiter.Limiter
	userList                []panel.UserInfo
	aliveMap                map[int]int
	listLock                sync.Mutex // userList and aliveMap
	conf                    *conf.NodeConfig
	info                    *panel.NodeInfo
	state                   *state
	changed                 chan<- struct{} // a new config is waiting in state
	stuck                   chan struct{}   // a task hangs, see task.Task
	nodeInfoMonitorPeriodic *task.Task
	userReportPeriodic      *task.Task
	renewCertPeriodic       *task.Task
}

// trafficCounters is the part of the core that holds the traffic counters.
type trafficCounters interface {
	GetUserTrafficSlice(tag string, mintraffic int) ([]panel.UserTraffic, error)
	RestoreUserTraffic(tag string, traffic []panel.UserTraffic)
}

// launch is everything a node needs to start. It is complete before the
// running core is touched.
type launch struct {
	conf  conf.NodeConfig
	api   panel.API
	info  *panel.NodeInfo
	users []panel.UserInfo
	alive map[int]int
}

func newController(l *launch, st *state) *Controller {
	return &Controller{
		apiClient: l.api,
		conf:      &l.conf,
		info:      l.info,
		userList:  l.users,
		aliveMap:  l.alive,
		state:     st,
	}
}

// lists returns the node's users and online counts as last synced.
func (c *Controller) lists() ([]panel.UserInfo, map[int]int) {
	c.listLock.Lock()
	defer c.listLock.Unlock()
	return c.userList, c.aliveMap
}

// Start implement the Start() function of the service interface
func (c *Controller) Start(x *core.V2Core) error {
	// Init Core
	c.server = x
	c.counters = x
	var err error
	node := c.info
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
	log.WithField("tag", c.tag).Infof("Added %d new users", added)
	c.startTasks(node)
	// Resend v3 traffic batches left on disk by the last run (or by a final
	// report that could not reach the panel) now, not one push interval
	// later. Nothing is sent on the v1/v2 API.
	go func(api panel.API) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		api.RetryPendingTraffic(ctx)
	}(c.apiClient)
	return nil
}

// Close implement the Close() function of the service interface
func (c *Controller) Close() error {
	if c.nodeInfoMonitorPeriodic != nil {
		c.nodeInfoMonitorPeriodic.Close()
	}
	if c.userReportPeriodic != nil {
		c.userReportPeriodic.Close()
	}
	if c.renewCertPeriodic != nil {
		c.renewCertPeriodic.Close()
	}
	if c.server == nil {
		return nil
	}
	// Push the traffic counted since the last report before the counters go
	// away with the core. Without this every reload or restart silently lost
	// up to one push interval of traffic for all users.
	if c.limiter != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := c.flushUserTraffic(ctx); err != nil {
			log.WithField("tag", c.tag).WithError(err).Warn("Final traffic report failed")
		}
		cancel()
	}
	limiter.DeleteLimiter(c.tag)
	err := c.server.DelNode(c.tag)
	if err != nil {
		return fmt.Errorf("del node error: %s", err)
	}
	return nil
}
