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

// panelMemory is how long the panel's online count can still hold an address
// after this node reported it for the last time: the panel keeps a report for
// 120 s and its list for 60 s, and the node reads the list every 60 s.
const panelMemory = 4 * time.Minute

// unlimited is a rate (bytes per second) no node reaches.
const unlimited = 1 << 36

var limitLock sync.RWMutex
var limiter = map[string]*Limiter{}

// seenBefore keeps each node's known addresses across a reload, which makes a
// new Limiter for the same tag.
var seenBefore = map[string]lastSeen{}

type lastSeen struct {
	seen   *sync.Map
	window int64
}

func Init() {
	limitLock.Lock()
	limiter = map[string]*Limiter{}
	seenBefore = map[string]lastSeen{}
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

	// seen holds the addresses of the report windows that ended within
	// panelMemory. Key: device, value: int64, when its last window ended.
	seen       *sync.Map
	lastWindow atomic.Int64 // when the previous window ended, unix ns
	// freshUntil (unix ns) is set at the first start of the process: the
	// panel's count then still holds addresses nobody here remembers.
	freshUntil int64
	windowLock sync.Mutex // one GetOnlineDevice at a time
	pruned     time.Time
	now        func() time.Time

	aliveList atomic.Pointer[map[int]int] // Key: Uid, value: alive_ip (read-only snapshot)

	// CountConns switches the count below on. Off unless the panel asks for
	// connection records (node/audit.go).
	CountConns atomic.Bool
	conns      sync.Map // Key: Uid, value: *atomic.Int64, connections let through since TakeConns
}

// device is one address of one customer. Two customers can share an address.
type device struct {
	uid int
	ip  string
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
		now:           time.Now,
	}
	l.SetAliveList(aliveList)
	for i := range users {
		l.UserLimitInfo.Store(format.UserTag(tag, users[i].Uuid), &UserLimitInfo{
			UID:         users[i].Id,
			SpeedLimit:  users[i].SpeedLimit,
			DeviceLimit: users[i].DeviceLimit,
		})
	}
	limitLock.Lock()
	defer limitLock.Unlock()
	if last, ok := seenBefore[tag]; ok {
		l.seen = last.seen
		l.lastWindow.Store(last.window)
	} else {
		l.seen = new(sync.Map)
		l.freshUntil = l.now().Add(panelMemory).UnixNano()
	}
	limiter[tag] = l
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
	defer limitLock.Unlock()
	if l, ok := limiter[tag]; ok {
		l.GetOnlineDevice() // ends the window
		seenBefore[tag] = lastSeen{l.seen, l.lastWindow.Load()}
	}
	delete(limiter, tag)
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
		} else if v, ok := l.SpeedLimiter.LoadAndDelete(key); ok {
			// Connections that are open keep this bucket: lift it for them too.
			v.(*rate.DynamicBucket).Update(unlimited)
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
	// Fast path: this IP is already known in the current window. This is the
	// common case (many connections per device) and needs no allocation.
	v, ok := l.UserOnlineIP.Load(taguuid)
	if ok {
		if _, ok := v.(*sync.Map).Load(ip); ok {
			return false
		}
	}
	if l.overLimit(uid, ip, deviceLimit) {
		return true
	}
	if !ok {
		v, _ = l.UserOnlineIP.LoadOrStore(taguuid, new(sync.Map))
	}
	v.(*sync.Map).Store(ip, uid)
	return false
}

// overLimit judges an address that is new in this window by the panel's
// online count. That count is up to panelMemory old and holds the addresses
// this node reported itself, so a device must not be refused for its own.
func (l *Limiter) overLimit(uid int, ip string, deviceLimit int) bool {
	if deviceLimit <= 0 {
		return false
	}
	alive := l.aliveIP(uid)
	if alive < deviceLimit {
		return false
	}
	now := l.now()
	if now.UnixNano() < l.freshUntil {
		return false
	}
	if at, ok := l.seen.Load(device{uid, ip}); ok {
		if at.(int64) == l.lastWindow.Load() {
			return false
		}
		if now.Sub(time.Unix(0, at.(int64))) < panelMemory {
			alive--
		}
	}
	return alive >= deviceLimit
}

// GetOnlineDevice returns the addresses seen since the last call and starts a
// new window.
func (l *Limiter) GetOnlineDevice() (*[]panel.OnlineUser, error) {
	l.windowLock.Lock()
	defer l.windowLock.Unlock()
	var onlineUser []panel.OnlineUser
	now := l.now()
	at := now.UnixNano()
	l.lastWindow.Store(at)
	l.UserOnlineIP.Range(func(key, value interface{}) bool {
		taguuid := key.(string)
		ipMap := value.(*sync.Map)
		ipMap.Range(func(key, value interface{}) bool {
			uid := value.(int)
			ip := key.(string)
			l.seen.Store(device{uid, ip}, at)
			onlineUser = append(onlineUser, panel.OnlineUser{UID: uid, IP: ip})
			return true
		})
		l.UserOnlineIP.Delete(taguuid) // Reset online device
		return true
	})
	if now.Sub(l.pruned) >= time.Minute {
		l.pruned = now
		l.seen.Range(func(key, value interface{}) bool {
			if now.Sub(time.Unix(0, value.(int64))) >= panelMemory {
				l.seen.Delete(key)
			}
			return true
		})
	}
	return &onlineUser, nil
}

type UserIpList struct {
	Uid    int      `json:"Uid"`
	IpList []string `json:"Ips"`
}
