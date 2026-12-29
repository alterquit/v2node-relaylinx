package core

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/common/counter"
	"github.com/wyx2685/v2node/common/format"
	"github.com/wyx2685/v2node/core/app/dispatcher"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/proxy"
	"github.com/xtls/xray-core/proxy/anytls"
	hyaccount "github.com/xtls/xray-core/proxy/hysteria/account"
	"github.com/xtls/xray-core/proxy/shadowsocks"
	"github.com/xtls/xray-core/proxy/shadowsocks_2022"
	"github.com/xtls/xray-core/proxy/trojan"
	"github.com/xtls/xray-core/proxy/tuic"
	"github.com/xtls/xray-core/proxy/vless"
)

func (v *V2Core) GetUserManager(tag string) (proxy.UserManager, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	handler, err := v.ihm.GetHandler(ctx, tag)
	if err != nil {
		return nil, fmt.Errorf("no such inbound tag: %s", err)
	}
	inboundInstance, ok := handler.(proxy.GetInbound)
	if !ok {
		return nil, fmt.Errorf("handler %s is not implement proxy.GetInbound", tag)
	}
	userManager, ok := inboundInstance.GetInbound().(proxy.UserManager)
	if !ok {
		return nil, fmt.Errorf("handler %s is not implement proxy.UserManager", tag)
	}
	return userManager, nil
}

func (vc *V2Core) DelUsers(users []panel.UserInfo, tag string, _ *panel.NodeInfo) error {
	userManager, err := vc.GetUserManager(tag)
	if err != nil {
		return fmt.Errorf("get user manager error: %s", err)
	}
	vc.users.mapLock.Lock()
	defer vc.users.mapLock.Unlock()
	var errs []error
	for i := range users {
		user := format.UserTag(tag, users[i].Uuid)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := userManager.RemoveUser(ctx, user)
		cancel()
		if err != nil {
			// Keep going: one stale user must not block removing the rest.
			errs = append(errs, fmt.Errorf("remove %s: %w", users[i].Uuid, err))
		}
		vc.dropLocked(tag, user)
	}
	return errors.Join(errs...)
}

// DropOthers closes the connections of users who are not in the list: those
// from before a reload whose user the panel removed meanwhile.
func (vc *V2Core) DropOthers(tag string, users []panel.UserInfo) {
	stay := make(map[string]struct{}, len(users))
	for i := range users {
		stay[format.UserTag(tag, users[i].Uuid)] = struct{}{}
	}
	vc.users.mapLock.Lock()
	defer vc.users.mapLock.Unlock()
	for user := range vc.users.uidMap {
		if _, ok := stay[user]; !ok && strings.HasPrefix(user, format.UserTag(tag, "")) {
			vc.dropLocked(tag, user)
		}
	}
}

// EndConnections closes every connection of the node and waits until the
// counters hold all of their traffic. Stop the node's inbound first.
func (vc *V2Core) EndConnections(tag string) {
	var links []*dispatcher.ManagedWriter
	vc.users.mapLock.RLock()
	for user := range vc.users.uidMap {
		if strings.HasPrefix(user, format.UserTag(tag, "")) {
			links = append(links, vc.dispatcher.UnregisterUser(user)...)
		}
	}
	vc.users.mapLock.RUnlock()
	dispatcher.WaitEnded(links, time.Second)
}

func (vc *V2Core) dropLocked(tag, user string) {
	vc.dispatcher.UnregisterUser(user)
	if _, used := vc.dispatcher.TrafficCounter(tag).Counters.Load(user); used {
		// The counter and the user's id stay until a report finds nothing new.
		vc.users.removedLocked(user)
	} else {
		delete(vc.users.uidMap, user)
	}
}

// GetUserTrafficSlice drains the counters of users above the report threshold
// (in KB, as configured in the panel) and returns them together with any
// traffic of removed users and of failed reports. Counters are
// drained with an atomic swap, so bytes counted concurrently are not lost.
// If the report fails, hand the slice back with RestoreUserTraffic.
func (vc *V2Core) GetUserTrafficSlice(tag string, mintraffic int) ([]panel.UserTraffic, error) {
	vc.users.mapLock.Lock()
	defer vc.users.mapLock.Unlock()
	byUID := make(map[int]*panel.UserTraffic)
	order := make([]int, 0)
	add := func(t panel.UserTraffic) {
		if cur, ok := byUID[t.UID]; ok {
			cur.Upload += t.Upload
			cur.Download += t.Download
			return
		}
		tt := t
		byUID[t.UID] = &tt
		order = append(order, t.UID)
	}
	for _, t := range vc.users.pending[tag] {
		add(t)
	}
	delete(vc.users.pending, tag)

	threshold := int64(mintraffic) * 1000
	if v, ok := vc.dispatcher.Counter.Load(tag); ok {
		c := v.(*counter.TrafficCounter)
		c.Counters.Range(func(key, value interface{}) bool {
			email := key.(string)
			traffic := value.(*counter.TrafficStorage)
			sum := traffic.UpCounter.Load() + traffic.DownCounter.Load()
			if _, ok := vc.users.removed[email]; ok {
				if sum == 0 {
					c.Delete(email)
					delete(vc.users.uidMap, email)
					delete(vc.users.removed, email)
					return true
				}
			} else if sum <= threshold {
				return true
			}
			uid := vc.users.uidMap[email]
			if uid == 0 {
				c.Delete(email)
				return true
			}
			up, down := traffic.Drain()
			if up+down > 0 {
				add(panel.UserTraffic{UID: uid, Upload: up, Download: down})
			}
			return true
		})
	}
	if len(order) == 0 {
		return nil, nil
	}
	trafficSlice := make([]panel.UserTraffic, 0, len(order))
	for _, uid := range order {
		trafficSlice = append(trafficSlice, *byUID[uid])
	}
	return trafficSlice, nil
}

// RestoreUserTraffic keeps traffic from a failed report so the next report
// retries it.
func (vc *V2Core) RestoreUserTraffic(tag string, traffic []panel.UserTraffic) {
	if len(traffic) == 0 {
		return
	}
	vc.users.mapLock.Lock()
	defer vc.users.mapLock.Unlock()
	for _, t := range traffic {
		vc.users.addPendingLocked(tag, t)
	}
}

func (u *UserMap) removedLocked(email string) {
	if u.removed == nil {
		u.removed = make(map[string]struct{})
	}
	u.removed[email] = struct{}{}
}

func (u *UserMap) addPendingLocked(tag string, t panel.UserTraffic) {
	if u.pending == nil {
		u.pending = make(map[string][]panel.UserTraffic)
	}
	list := u.pending[tag]
	for i := range list {
		if list[i].UID == t.UID {
			list[i].Upload += t.Upload
			list[i].Download += t.Download
			return
		}
	}
	u.pending[tag] = append(list, t)
}

func (v *V2Core) AddUsers(p *AddUsersParams) (added int, err error) {
	var users []*protocol.User
	switch p.NodeInfo.Type {
	case "vmess":
		users = buildVmessUsers(p.Tag, p.Users)
	case "vless":
		users = buildVlessUsers(p.Tag, p.Users, p.Common.Flow)
	case "trojan":
		users = buildTrojanUsers(p.Tag, p.Users)
	case "shadowsocks":
		users = buildSSUsers(p.Tag,
			p.Users,
			p.Common.Cipher,
			p.Common.ServerKey)
	case "hysteria2":
		users = buildHysteria2Users(p.Tag, p.Users)
	case "tuic":
		users = buildTuicUsers(p.Tag, p.Users)
	case "anytls":
		users = buildAnyTLSUsers(p.Tag, p.Users)
	default:
		return 0, fmt.Errorf("unsupported node type: %s", p.NodeInfo.Type)
	}
	man, err := v.GetUserManager(p.Tag)
	if err != nil {
		return 0, fmt.Errorf("get user manager error: %s", err)
	}
	v.users.mapLock.Lock()
	defer v.users.mapLock.Unlock()
	failed := &UserErrors{}
	for i, u := range users {
		if u == nil {
			failed.add(p.Users[i].Uuid, errors.New("invalid account"))
			continue
		}
		mUser, err := u.ToMemoryUser()
		if err != nil {
			failed.add(p.Users[i].Uuid, err)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = man.AddUser(ctx, mUser)
		cancel()
		if err != nil {
			failed.add(p.Users[i].Uuid, err)
			continue
		}
		v.users.uidMap[u.Email] = p.Users[i].Id
		delete(v.users.removed, u.Email)
		v.dispatcher.RegisterUser(u.Email)
		added++
	}
	if len(failed.Failed) > 0 {
		return added, failed
	}
	return added, nil
}

// UserErrors lists the users (by UUID) the core rejected, so callers can
// retry just those on the next sync.
type UserErrors struct {
	Failed map[string]error
}

func (e *UserErrors) add(uuid string, err error) {
	if e.Failed == nil {
		e.Failed = make(map[string]error)
	}
	e.Failed[uuid] = err
}

func (e *UserErrors) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d user(s) rejected", len(e.Failed))
	n := 0
	for uuid, err := range e.Failed {
		if n == 3 {
			b.WriteString(", ...")
			break
		}
		short := uuid
		if len(short) > 8 {
			short = short[:8]
		}
		fmt.Fprintf(&b, "; %s: %v", short, err)
		n++
	}
	return b.String()
}

func buildVmessUsers(tag string, userInfo []panel.UserInfo) (users []*protocol.User) {
	users = make([]*protocol.User, len(userInfo))
	for i, user := range userInfo {
		users[i] = buildVmessUser(tag, &user)
	}
	return users
}

func buildVmessUser(tag string, userInfo *panel.UserInfo) (user *protocol.User) {
	vmessAccount := &conf.VMessAccount{
		ID:       userInfo.Uuid,
		Security: "auto",
	}
	return &protocol.User{
		Level:   0,
		Email:   format.UserTag(tag, userInfo.Uuid),
		Account: serial.ToTypedMessage(vmessAccount.Build()),
	}
}

func buildVlessUsers(tag string, userInfo []panel.UserInfo, flow string) (users []*protocol.User) {
	users = make([]*protocol.User, len(userInfo))
	for i := range userInfo {
		users[i] = buildVlessUser(tag, &(userInfo)[i], flow)
	}
	return users
}

func buildVlessUser(tag string, userInfo *panel.UserInfo, flow string) (user *protocol.User) {
	vlessAccount := &vless.Account{
		Id: userInfo.Uuid,
	}
	vlessAccount.Flow = flow
	return &protocol.User{
		Level:   0,
		Email:   format.UserTag(tag, userInfo.Uuid),
		Account: serial.ToTypedMessage(vlessAccount),
	}
}

func buildTrojanUsers(tag string, userInfo []panel.UserInfo) (users []*protocol.User) {
	users = make([]*protocol.User, len(userInfo))
	for i := range userInfo {
		users[i] = buildTrojanUser(tag, &(userInfo)[i])
	}
	return users
}

func buildTrojanUser(tag string, userInfo *panel.UserInfo) (user *protocol.User) {
	trojanAccount := &trojan.Account{
		Password: userInfo.Uuid,
	}
	return &protocol.User{
		Level:   0,
		Email:   format.UserTag(tag, userInfo.Uuid),
		Account: serial.ToTypedMessage(trojanAccount),
	}
}

func buildSSUsers(tag string, userInfo []panel.UserInfo, cypher string, serverKey string) (users []*protocol.User) {
	users = make([]*protocol.User, len(userInfo))
	for i := range userInfo {
		users[i] = buildSSUser(tag, &userInfo[i], cypher, serverKey)
	}
	return users
}

func buildSSUser(tag string, userInfo *panel.UserInfo, cypher string, serverKey string) (user *protocol.User) {
	if serverKey == "" {
		ssAccount := &shadowsocks.Account{
			Password:   userInfo.Uuid,
			CipherType: getCipherFromString(cypher),
		}
		return &protocol.User{
			Level:   0,
			Email:   format.UserTag(tag, userInfo.Uuid),
			Account: serial.ToTypedMessage(ssAccount),
		}
	} else {
		var keyLength int
		switch cypher {
		case "2022-blake3-aes-128-gcm":
			keyLength = 16
		case "2022-blake3-aes-256-gcm":
			keyLength = 32
		case "2022-blake3-chacha20-poly1305":
			keyLength = 32
		}
		if keyLength == 0 || len(userInfo.Uuid) < keyLength {
			// Unknown 2022 cipher or a malformed UUID from the panel: skip the
			// user instead of panicking on the slice below.
			return nil
		}
		ssAccount := &shadowsocks_2022.Account{
			Key: base64.StdEncoding.EncodeToString([]byte(userInfo.Uuid[:keyLength])),
		}
		return &protocol.User{
			Level:   0,
			Email:   format.UserTag(tag, userInfo.Uuid),
			Account: serial.ToTypedMessage(ssAccount),
		}
	}
}

func getCipherFromString(c string) shadowsocks.CipherType {
	switch strings.ToLower(c) {
	case "aes-128-gcm", "aead_aes_128_gcm":
		return shadowsocks.CipherType_AES_128_GCM
	case "aes-256-gcm", "aead_aes_256_gcm":
		return shadowsocks.CipherType_AES_256_GCM
	case "chacha20-poly1305", "aead_chacha20_poly1305", "chacha20-ietf-poly1305":
		return shadowsocks.CipherType_CHACHA20_POLY1305
	default:
		return shadowsocks.CipherType_UNKNOWN
	}
}

func buildHysteria2Users(tag string, userInfo []panel.UserInfo) (users []*protocol.User) {
	users = make([]*protocol.User, len(userInfo))
	for i := range userInfo {
		users[i] = buildHysteria2User(tag, &userInfo[i])
	}
	return users
}

func buildHysteria2User(tag string, userInfo *panel.UserInfo) (user *protocol.User) {
	hysteria2Account := &hyaccount.Account{
		Auth: userInfo.Uuid,
	}
	return &protocol.User{
		Level:   0,
		Email:   format.UserTag(tag, userInfo.Uuid),
		Account: serial.ToTypedMessage(hysteria2Account),
	}
}

func buildTuicUsers(tag string, userInfo []panel.UserInfo) (users []*protocol.User) {
	users = make([]*protocol.User, len(userInfo))
	for i := range userInfo {
		users[i] = buildTuicUser(tag, &userInfo[i])
	}
	return users
}

func buildTuicUser(tag string, userInfo *panel.UserInfo) (user *protocol.User) {
	tuicAccount := &tuic.Account{
		Uuid:     userInfo.Uuid,
		Password: userInfo.Uuid,
	}
	return &protocol.User{
		Level:   0,
		Email:   format.UserTag(tag, userInfo.Uuid),
		Account: serial.ToTypedMessage(tuicAccount),
	}
}

func buildAnyTLSUsers(tag string, userInfo []panel.UserInfo) (users []*protocol.User) {
	users = make([]*protocol.User, len(userInfo))
	for i := range userInfo {
		users[i] = buildAnyTLSUser(tag, &userInfo[i])
	}
	return users
}

func buildAnyTLSUser(tag string, userInfo *panel.UserInfo) (user *protocol.User) {
	anyTLSAccount := &anytls.Account{
		Password: userInfo.Uuid,
	}
	return &protocol.User{
		Level:   0,
		Email:   format.UserTag(tag, userInfo.Uuid),
		Account: serial.ToTypedMessage(anyTLSAccount),
	}
}
