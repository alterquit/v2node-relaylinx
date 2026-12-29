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

// emptyListPolls is how many empty user lists in a row it takes to disconnect
// everybody: one can come from a panel in the middle of an import or a repair.
const emptyListPolls = 3

func (c *Controller) startTasks(node *panel.NodeInfo) {
	// fetch node info task
	c.nodeInfoMonitorPeriodic = &task.Task{
		Name:     "nodeInfoMonitor",
		Interval: node.PullInterval,
		Execute:  c.nodeInfoMonitor,
		ReloadCh: c.server.ReloadCh,
	}
	// fetch user list task
	c.userReportPeriodic = &task.Task{
		Name:     "reportUserTrafficTask",
		Interval: node.PushInterval,
		Execute:  c.reportUserTrafficTask,
		ReloadCh: c.server.ReloadCh,
	}
	// send audit records, when the panel takes them (first run asks it)
	c.auditPeriodic = &task.Task{
		Name:     "auditTask",
		Interval: min(5*node.PushInterval, 5*time.Minute),
		Execute:  c.auditTask,
		ReloadCh: nil, // never a reason to restart the core
	}
	_ = c.auditPeriodic.Start(true)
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
				ReloadCh: c.server.ReloadCh,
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
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			c.audit.panelFailed(err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		log.WithFields(log.Fields{
			"tag": c.tag,
			"err": err,
		}).Error("Get node info failed")
		c.audit.panelFailed(err)
		return nil
	}
	c.audit.panelAnswered()
	if newN != nil {
		c.audit.configChanged(c.info, newN)
		log.WithField("tag", c.tag).Info("Got new node info, reload")
		if c.server.ReloadCh != nil {
			select {
			case c.server.ReloadCh <- struct{}{}:
			default:
			}
		} else {
			log.WithField("tag", c.tag).Error("Node info changed but no reload channel is set")
		}
		c.apiClient.ForgetNodeInfo()
		// The whole node is about to be rebuilt; syncing users now is wasted work.
		return nil
	}
	log.WithField("tag", c.tag).Debug("Node info no change")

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
		log.WithFields(log.Fields{
			"tag": c.tag,
			"err": err,
		}).Error("Get alive list failed")
		// Go on: the panel answers "unchanged" to the next request for the
		// users, so a list that is not taken over now is lost.
	}

	// update alive list
	if newA != nil {
		c.limiter.SetAliveList(newA)
	}
	// nil means HTTP 304 (unchanged); an empty, non-nil list means the panel
	// really has no users for this node any more and they must be removed.
	if newU == nil {
		log.WithField("tag", c.tag).Debug("User list no change")
		return nil
	}
	if len(newU) == 0 && len(c.userList) > 0 {
		c.emptyLists++
		if c.emptyLists < emptyListPolls {
			log.WithField("tag", c.tag).Warnf("The panel says this node has no users (%d of %d times in a row): keeping its %d users until it is sure",
				c.emptyLists, emptyListPolls, len(c.userList))
			return nil
		}
	}
	c.emptyLists = 0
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
	c.userList = newU
	log.WithField("tag", c.tag).Infof("%d user deleted, %d user added, %d user modified", len(deleted), len(added), len(modified))
	return nil
}
