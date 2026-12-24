package node

import (
	"context"
	"errors"
	"time"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/task"
	vCore "github.com/wyx2685/v2node/core"
)

func (c *Controller) startTasks(node *panel.NodeInfo) {
	// fetch node info task
	c.nodeInfoMonitorPeriodic = &task.Task{
		Name:     "nodeInfoMonitor",
		Interval: node.PullInterval,
		Execute:  c.nodeInfoMonitor,
		ReloadCh: c.stuck,
	}
	// fetch user list task
	c.userReportPeriodic = &task.Task{
		Name:     "reportUserTrafficTask",
		Interval: node.PushInterval,
		Execute:  c.reportUserTrafficTask,
		ReloadCh: c.stuck,
	}
	log.WithField("tag", c.tag).Info("Start monitor node status")
	// delay to start nodeInfoMonitor
	_ = c.nodeInfoMonitorPeriodic.Start(false)
	log.WithField("tag", c.tag).Info("Start report node status")
	_ = c.userReportPeriodic.Start(false)
	if node.Security == panel.Tls {
		switch c.info.Common.CertInfo.CertMode {
		case "none", "", "file", "self", "remote":
		default:
			c.renewCertPeriodic = &task.Task{
				Name:     "renewCertTask",
				Interval: time.Hour * 24,
				Execute:  c.renewCertTask,
				ReloadCh: c.stuck,
			}
			log.WithField("tag", c.tag).Info("Start renew cert")
			// delay to start renewCert
			_ = c.renewCertPeriodic.Start(true)
		}
	}
}

// withoutFailed drops users the core rejected from the remembered list, so
// they show up as "added" again and are retried on the next sync.
func withoutFailed(users []panel.UserInfo, err error) []panel.UserInfo {
	var ue *vCore.UserErrors
	if !errors.As(err, &ue) || len(ue.Failed) == 0 {
		return users
	}
	kept := make([]panel.UserInfo, 0, len(users))
	for _, u := range users {
		if _, failed := ue.Failed[u.Uuid]; !failed {
			kept = append(kept, u)
		}
	}
	return kept
}

func (c *Controller) nodeInfoMonitor(ctx context.Context) (err error) {
	// get node info
	newN, err := c.apiClient.GetNodeInfo(ctx)
	var bad *panel.ConfigError
	switch {
	case errors.As(err, &bad):
		// The node runs on with what it has, so its users are still synced.
		c.state.refuse(refusal{hash: bad.Hash, reason: bad.Error(), unread: true}, true)
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return err
	case err != nil:
		log.WithFields(log.Fields{
			"tag": c.tag,
			"err": err,
		}).Error("Get node info failed")
		return nil
	case newN == nil:
		c.state.same()
		log.WithField("tag", c.tag).Debug("Node info no change")
	case newN.Hash == c.info.Hash:
		c.state.back()
	case c.state.offer(newN):
		log.WithField("tag", c.tag).Info("Got new node info, reload")
		select {
		case c.changed <- struct{}{}:
		default: // a reload is already due
		}
		// The whole node is about to be rebuilt; syncing users now is wasted
		// work. If it is not rebuilt, the next round syncs them.
		return nil
	}

	// get user info
	newU, err := c.apiClient.GetUserList(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		log.WithFields(log.Fields{
			"tag": c.tag,
			"err": err,
		}).Error("Get user list failed")
		return nil
	}
	// get user alive
	newA, err := c.apiClient.GetUserAlive(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		log.WithFields(log.Fields{
			"tag": c.tag,
			"err": err,
		}).Error("Get alive list failed")
		return nil
	}

	// update alive list
	if newA != nil {
		c.limiter.SetAliveList(newA)
		c.listLock.Lock()
		c.aliveMap = newA
		c.listLock.Unlock()
	}
	// nil means HTTP 304 (unchanged); an empty, non-nil list means the panel
	// really has no users for this node any more and they must be removed.
	if newU == nil {
		log.WithField("tag", c.tag).Debug("User list no change")
		return nil
	}
	deleted, added, modified := compareUserList(c.userList, newU)
	if len(deleted) > 0 {
		// have deleted users; errors are per user and do not abort the sync
		if err := c.server.DelUsers(deleted, c.tag, c.info); err != nil {
			log.WithFields(log.Fields{
				"tag": c.tag,
				"err": err,
			}).Error("Delete users failed")
		}
	}
	if len(added) > 0 {
		// have added users
		if _, err := c.server.AddUsers(&vCore.AddUsersParams{
			Tag:      c.tag,
			NodeInfo: c.info,
			Users:    added,
		}); err != nil {
			log.WithFields(log.Fields{
				"tag": c.tag,
				"err": err,
			}).Error("Add users failed")
			newU = withoutFailed(newU, err)
		}
	}
	if len(added) > 0 || len(deleted) > 0 || len(modified) > 0 {
		// update Limiter
		c.limiter.UpdateUser(c.tag, added, deleted, modified)
	}
	c.listLock.Lock()
	c.userList = newU
	c.listLock.Unlock()
	log.WithField("tag", c.tag).Infof("%d user deleted, %d user added, %d user modified", len(deleted), len(added), len(modified))
	return nil
}
