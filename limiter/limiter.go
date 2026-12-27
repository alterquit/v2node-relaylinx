package limiter

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/format"
	"github.com/wyx2685/v2node/common/rate"
)

var limitLock sync.RWMutex
var limiter = map[string]*Limiter{}

func Init() {
	limitLock.Lock()
	limiter = map[string]*Limiter{}
	limitLock.Unlock()
}

// Limiter enforces per-user speed and device limits for one inbound.
//
// CheckLimit runs on every new connection, concurrently with the periodic
// user/alive-list sync, so every shared structure here is either a sync.Map,
// an atomic pointer that is replaced as a whole, or an immutable value.
// (The previous version wrote plain maps that CheckLimit read concurrently,
// which can crash the process with "concurrent map read and map write".)
type Limiter struct {
	Nodetype      string    // Node type, e.g. "vless", "trojan", "shadowsocks"
	SpeedLimit    int       // Node speed limit in Mbps
	UserOnlineIP  *sync.Map // Key: TagUUID, value: *sync.Map{Key: Ip, value: Uid}
	UserLimitInfo *sync.Map // Key: TagUUID, value: *UserLimitInfo (never mutated after Store)
	SpeedLimiter  *sync.Map // Key: TagUUID, value: *rate.DynamicBucket

	oldUserOnline atomic.Pointer[sync.Map]    // Key: Ip, value: Uid (previous report window)
	aliveList     atomic.Pointer[map[int]int] // Key: Uid, value: alive_ip (read-only snapshot)

	// CountConns switches the count below on. Off unless the panel asks for
	// connection records (node/audit.go).
	CountConns atomic.Bool
	conns      sync.Map // Key: Uid, value: *atomic.Int64, connections let through since TakeConns
}

// UserLimitInfo is treated as immutable once stored: updates store a copy.
type UserLimitInfo struct {
	UID               int
	SpeedLimit        int
	DeviceLimit       int
	DynamicSpeedLimit int
	ExpireTime        int64
	OverLimit         bool
}

func AddLimiter(nodetype string, tag string, users []panel.UserInfo, aliveList map[int]int) *Limiter {
	l := &Limiter{
		Nodetype:      nodetype,
		UserOnlineIP:  new(sync.Map),
		UserLimitInfo: new(sync.Map),
		SpeedLimiter:  new(sync.Map),
	}
	l.oldUserOnline.Store(new(sync.Map))
	l.SetAliveList(aliveList)
	for i := range users {
		l.UserLimitInfo.Store(format.UserTag(tag, users[i].Uuid), &UserLimitInfo{
			UID:         users[i].Id,
			SpeedLimit:  users[i].SpeedLimit,
			DeviceLimit: users[i].DeviceLimit,
		})
	}
	limitLock.Lock()
	limiter[tag] = l
	limitLock.Unlock()
	return l
}

func GetLimiter(tag string) (info *Limiter, err error) {
	limitLock.RLock()
	info, ok := limiter[tag]
	limitLock.RUnlock()
	if !ok {
		return nil, errors.New("not found")
	}
	return info, nil
}

func DeleteLimiter(tag string) {
	limitLock.Lock()
	delete(limiter, tag)
	limitLock.Unlock()
}

// SetAliveList replaces the panel's online-IP counts. The map must not be
// modified by the caller afterwards.
func (l *Limiter) SetAliveList(alive map[int]int) {
	if alive == nil {
		alive = map[int]int{}
	}
	l.aliveList.Store(&alive)
}

func (l *Limiter) aliveIP(uid int) int {
	if m := l.aliveList.Load(); m != nil {
		return (*m)[uid]
	}
	return 0
}

func (l *Limiter) UpdateUser(tag string, added []panel.UserInfo, deleted []panel.UserInfo, modified []panel.UserInfo) {
	for i := range deleted {
		key := format.UserTag(tag, deleted[i].Uuid)
		l.UserLimitInfo.Delete(key)
		l.UserOnlineIP.Delete(key)
		l.SpeedLimiter.Delete(key)
	}
	for i := range modified {
		key := format.UserTag(tag, modified[i].Uuid)
		if v, ok := l.UserLimitInfo.Load(key); ok {
			u := *v.(*UserLimitInfo)
			u.SpeedLimit = modified[i].SpeedLimit
			u.DeviceLimit = modified[i].DeviceLimit
			l.UserLimitInfo.Store(key, &u)
		}
		limit := int64(determineSpeedLimit(l.SpeedLimit, modified[i].SpeedLimit)) * 1000000 / 8
		if limit > 0 {
			if v, ok := l.SpeedLimiter.Load(key); ok {
				v.(*rate.DynamicBucket).Update(limit)
			} else {
				l.SpeedLimiter.Store(key, rate.NewDynamicBucket(limit))
			}
		} else {
			l.SpeedLimiter.Delete(key)
		}
	}
	for i := range added {
		l.UserLimitInfo.Store(format.UserTag(tag, added[i].Uuid), &UserLimitInfo{
			UID:         added[i].Id,
			SpeedLimit:  added[i].SpeedLimit,
			DeviceLimit: added[i].DeviceLimit,
		})
	}
}

func (l *Limiter) UpdateDynamicSpeedLimit(tag, uuid string, limit int, expire time.Time) error {
	key := format.UserTag(tag, uuid)
	v, ok := l.UserLimitInfo.Load(key)
	if !ok {
		return errors.New("not found")
	}
	info := *v.(*UserLimitInfo)
	info.DynamicSpeedLimit = limit
	info.ExpireTime = expire.Unix()
	l.UserLimitInfo.Store(key, &info)
	return nil
}

// CheckLimit runs once for every connection of a user.
func (l *Limiter) CheckLimit(taguuid string, ip string, noUDPsource bool) (DynamicBucket *rate.DynamicBucket, Reject bool) {
	bucket, reject := l.checkLimit(taguuid, ip, noUDPsource)
	if !reject && l.CountConns.Load() {
		if v, ok := l.UserLimitInfo.Load(taguuid); ok {
			uid := v.(*UserLimitInfo).UID
			n, ok := l.conns.Load(uid)
			if !ok {
				n, _ = l.conns.LoadOrStore(uid, new(atomic.Int64))
			}
			n.(*atomic.Int64).Add(1)
		}
	}
	return bucket, reject
}

// TakeConns returns how many connections each user (by id) made since the
// last call. It knows nothing else about them.
func (l *Limiter) TakeConns() map[int]int64 {
	out := make(map[int]int64)
	l.conns.Range(func(uid, n any) bool {
		if c := n.(*atomic.Int64).Swap(0); c > 0 {
			out[uid.(int)] = c
		}
		return true
	})
	return out
}

func (l *Limiter) checkLimit(taguuid string, ip string, noUDPsource bool) (DynamicBucket *rate.DynamicBucket, Reject bool) {
	// check if ipv4 mapped ipv6
	ip = strings.TrimPrefix(ip, "::ffff:")

	// check and gen speed limit Bucket
	nodeLimit := l.SpeedLimit
	v, ok := l.UserLimitInfo.Load(taguuid)
	if !ok {
		return nil, true
	}
	u := v.(*UserLimitInfo)
	deviceLimit := u.DeviceLimit
	uid := u.UID
	var userLimit int
	if u.ExpireTime != 0 && u.ExpireTime < time.Now().Unix() {
		// The dynamic limit expired: fall back to the user's own limit. (The
		// old code deleted the whole entry when the user had no base limit,
		// which then rejected every later connection of that user.)
		userLimit = u.SpeedLimit
		nu := *u
		nu.DynamicSpeedLimit = 0
		nu.ExpireTime = 0
		l.UserLimitInfo.CompareAndSwap(taguuid, u, &nu)
	} else {
		userLimit = determineSpeedLimit(u.SpeedLimit, u.DynamicSpeedLimit)
	}
	if noUDPsource || l.Nodetype == "hysteria2" || l.Nodetype == "tuic" {
		if l.checkDevice(taguuid, ip, uid, deviceLimit) {
			return nil, true
		}
	}

	limit := int64(determineSpeedLimit(nodeLimit, userLimit)) * 1000000 / 8 // If you need the Speed limit
	if limit <= 0 {
		return nil, false
	}
	if v, ok := l.SpeedLimiter.Load(taguuid); ok {
		return v.(*rate.DynamicBucket), false
	}
	d, _ := l.SpeedLimiter.LoadOrStore(taguuid, rate.NewDynamicBucket(limit))
	return d.(*rate.DynamicBucket), false
}

// checkDevice records ip as online for the user and reports whether the
// connection must be rejected by the device limit.
func (l *Limiter) checkDevice(taguuid, ip string, uid, deviceLimit int) (reject bool) {
	old := l.oldUserOnline.Load()
	// Fast path: this IP is already known in the current window. This is the
	// common case (many connections per device) and needs no allocation.
	if v, ok := l.UserOnlineIP.Load(taguuid); ok {
		ipMap := v.(*sync.Map)
		if _, ok := ipMap.Load(ip); ok {
			return false
		}
		if _, loaded := ipMap.LoadOrStore(ip, uid); loaded {
			return false
		}
		// A new IP for this user in the current window.
		if prev, ok := old.Load(ip); ok {
			if prev.(int) == uid {
				old.Delete(ip)
			}
			return false
		}
		if deviceLimit > 0 && deviceLimit <= l.aliveIP(uid) {
			ipMap.Delete(ip)
			return true
		}
		return false
	}
	newIPMap := new(sync.Map)
	newIPMap.Store(ip, uid)
	if v, loaded := l.UserOnlineIP.LoadOrStore(taguuid, newIPMap); loaded {
		// Lost a race with another first connection: retry on the stored map.
		ipMap := v.(*sync.Map)
		if _, loaded := ipMap.LoadOrStore(ip, uid); loaded {
			return false
		}
		if prev, ok := old.Load(ip); ok {
			if prev.(int) == uid {
				old.Delete(ip)
			}
			return false
		}
		if deviceLimit > 0 && deviceLimit <= l.aliveIP(uid) {
			ipMap.Delete(ip)
			return true
		}
		return false
	}
	if prev, ok := old.Load(ip); ok {
		if prev.(int) == uid {
			old.Delete(ip)
		}
		return false
	}
	if deviceLimit > 0 && deviceLimit <= l.aliveIP(uid) {
		l.UserOnlineIP.Delete(taguuid)
		return true
	}
	return false
}

func (l *Limiter) GetOnlineDevice() (*[]panel.OnlineUser, error) {
	var onlineUser []panel.OnlineUser
	newOld := new(sync.Map)
	l.UserOnlineIP.Range(func(key, value interface{}) bool {
		taguuid := key.(string)
		ipMap := value.(*sync.Map)
		ipMap.Range(func(key, value interface{}) bool {
			uid := value.(int)
			ip := key.(string)
			newOld.Store(ip, uid)
			onlineUser = append(onlineUser, panel.OnlineUser{UID: uid, IP: ip})
			return true
		})
		l.UserOnlineIP.Delete(taguuid) // Reset online device
		return true
	})
	l.oldUserOnline.Store(newOld)
	return &onlineUser, nil
}

type UserIpList struct {
	Uid    int      `json:"Uid"`
	IpList []string `json:"Ips"`
}
