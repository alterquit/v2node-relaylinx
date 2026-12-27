package node

import (
	"context"
	"errors"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
)

func (c *Controller) reportThresholds() (reportmin, devicemin int) {
	if c.info != nil && c.info.Common != nil && c.info.Common.BaseConfig != nil {
		reportmin = c.info.Common.BaseConfig.NodeReportMinTraffic
		devicemin = c.info.Common.BaseConfig.DeviceOnlineMinTraffic
	}
	return
}

// pushUserTraffic drains the counters and reports them. On failure the batch
// is kept for the next report when the panel certainly did not apply it (an
// error status or no connection); after an ambiguous failure, such as a
// timeout once the request was sent, it is dropped so the panel never counts
// the same traffic twice.
func (c *Controller) pushUserTraffic(ctx context.Context, reportmin int) ([]panel.UserTraffic, error) {
	userTraffic, _ := c.server.GetUserTrafficSlice(c.tag, reportmin)
	if len(userTraffic) == 0 {
		return nil, nil
	}
	err := c.apiClient.ReportUserTraffic(ctx, userTraffic)
	if err == nil {
		log.WithField("tag", c.tag).Infof("Report %d users traffic", len(userTraffic))
		c.audit.addTraffic(userTraffic)
		return userTraffic, nil
	}
	if panel.RequestNotDelivered(err) {
		c.server.RestoreUserTraffic(c.tag, userTraffic)
		log.WithFields(log.Fields{"tag": c.tag, "err": err}).
			Warnf("Report user traffic failed, keeping %d users' traffic for the next report", len(userTraffic))
	} else {
		c.audit.addTraffic(userTraffic) // it was used, whatever the panel counted
		log.WithFields(log.Fields{"tag": c.tag, "err": err}).
			Errorf("Report user traffic failed after sending; not resending %d users' traffic to avoid double counting", len(userTraffic))
	}
	return userTraffic, err
}

// flushUserTraffic is the final report made when the controller stops.
func (c *Controller) flushUserTraffic(ctx context.Context) error {
	// Report everything, including users below the usual threshold, since
	// the counters are about to be discarded.
	_, err := c.pushUserTraffic(ctx, 0)
	return err
}

func (c *Controller) reportUserTrafficTask(ctx context.Context) (err error) {
	reportmin, devicemin := c.reportThresholds()
	c.audit.addConns(c.limiter.TakeConns())
	userTraffic, err := c.pushUserTraffic(ctx, reportmin)
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return err
	}

	if onlineDevice, err := c.limiter.GetOnlineDevice(); err != nil {
		log.WithFields(log.Fields{
			"tag": c.tag,
			"err": err,
		}).Info("Get online device failed")
	} else if len(*onlineDevice) > 0 {
		var result []panel.OnlineUser
		var nocountUID = make(map[int]struct{})
		for _, traffic := range userTraffic {
			total := traffic.Upload + traffic.Download
			if total < int64(devicemin*1000) {
				nocountUID[traffic.UID] = struct{}{}
			}
		}
		for _, online := range *onlineDevice {
			if _, ok := nocountUID[online.UID]; !ok {
				result = append(result, online)
			}
		}
		data := make(map[int][]string)
		for _, onlineuser := range result {
			// json structure: { UID1:["ip1","ip2"],UID2:["ip3","ip4"] }
			data[onlineuser.UID] = append(data[onlineuser.UID], onlineuser.IP)
		}
		if len(data) != 0 {
			err := c.apiClient.ReportNodeOnlineUsers(ctx, &data)
			if err != nil {
				log.WithFields(log.Fields{
					"tag": c.tag,
					"err": err,
				}).Info("Report online users failed")
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return err
				}
			}
		}
		log.WithField("tag", c.tag).Infof("Total %d online users, %d Reported", len(*onlineDevice), len(result))
	}

	return nil
}

func compareUserList(old, new []panel.UserInfo) (deleted, added, modified []panel.UserInfo) {
	oldMap := make(map[string]panel.UserInfo, len(old))
	for _, u := range old {
		oldMap[u.Uuid] = u
	}

	for _, u := range new {
		if o, ok := oldMap[u.Uuid]; !ok {
			added = append(added, u)
		} else {
			if o.SpeedLimit != u.SpeedLimit || o.DeviceLimit != u.DeviceLimit {
				modified = append(modified, u)
			}
			delete(oldMap, u.Uuid)
		}
	}

	for _, o := range oldMap {
		deleted = append(deleted, o)
	}

	return deleted, added, modified
}
