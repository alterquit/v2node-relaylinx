package panel

import (
	"context"
	"fmt"
	"net/http/httptrace"
	"strings"
	"sync/atomic"

	"encoding/json/jsontext"
	"encoding/json/v2"

	"github.com/sirupsen/logrus"
	"github.com/vmihailenco/msgpack/v5"
)

type OnlineUser struct {
	UID int
	IP  string
}

type UserInfo struct {
	Id          int    `json:"id" msgpack:"id"`
	Uuid        string `json:"uuid" msgpack:"uuid"`
	SpeedLimit  int    `json:"speed_limit" msgpack:"speed_limit"`
	DeviceLimit int    `json:"device_limit" msgpack:"device_limit"`
}

type UserListBody struct {
	Users []UserInfo `json:"users" msgpack:"users"`
}

type AliveMap struct {
	Alive map[int]int `json:"alive"`
}

// GetUserList pulls the node's users from v2board.
//
// It returns (nil, nil) when the list has not changed since the last call
// (HTTP 304). A changed list is always non-nil, even when it is empty, so the
// caller can tell "no change" apart from "the panel removed every user".
func (c *Client) GetUserList(ctx context.Context) ([]UserInfo, error) {
	const path = "/api/v1/server/UniProxy/user"
	r, err := c.client.R().
		SetContext(ctx).
		SetHeader("If-None-Match", c.userEtag).
		SetHeader("X-Response-Format", "msgpack").
		SetDoNotParseResponse(true).
		Get(path)
	if err != nil {
		return nil, c.redact(err)
	}
	if r == nil || r.RawResponse == nil {
		return nil, fmt.Errorf("received nil response or raw response")
	}
	defer r.RawResponse.Body.Close()

	if r.StatusCode() == 304 {
		return nil, nil
	}
	if code := r.StatusCode(); code < 200 || code >= 300 {
		return nil, &StatusError{Path: path, Code: code}
	}
	userlist := &UserListBody{}
	if strings.Contains(r.Header().Get("Content-Type"), "application/x-msgpack") {
		decoder := msgpack.NewDecoder(r.RawResponse.Body)
		if err := decoder.Decode(userlist); err != nil {
			return nil, fmt.Errorf("decode user list error: %w", err)
		}
	} else {
		dec := jsontext.NewDecoder(r.RawResponse.Body)
		for {
			tok, err := dec.ReadToken()
			if err != nil {
				return nil, fmt.Errorf("decode user list error: %w", err)
			}
			if tok.Kind() == '"' && tok.String() == "users" {
				break
			}
		}
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, fmt.Errorf("decode user list error: %w", err)
		}
		if tok.Kind() != '[' {
			return nil, fmt.Errorf(`decode user list error: expected "users" array`)
		}
		for dec.PeekKind() != ']' {
			val, err := dec.ReadValue()
			if err != nil {
				return nil, fmt.Errorf("decode user list error: read user object: %w", err)
			}
			var u UserInfo
			if err := json.Unmarshal(val, &u); err != nil {
				return nil, fmt.Errorf("decode user list error: unmarshal user error: %w", err)
			}
			userlist.Users = append(userlist.Users, u)
		}
	}
	if userlist.Users == nil {
		userlist.Users = []UserInfo{}
	}
	c.userEtag = r.Header().Get("ETag")
	if len(userlist.Users) == 0 {
		c.userEtag = "" // no 304 next time: the caller asks again to be sure
	}
	return userlist.Users, nil
}

// GetUserAlive fetches the panel's online-IP count per user. Errors other
// than cancellation fail open (empty map) so a panel hiccup never blocks
// users through the device limit.
func (c *Client) GetUserAlive(ctx context.Context) (map[int]int, error) {
	const path = "/api/v1/server/UniProxy/alivelist"
	alive := &AliveMap{}
	r, err := c.client.R().
		SetContext(ctx).
		ForceContentType("application/json").
		Get(path)
	if err != nil {
		// Only when the caller gave up. The client's own timeout also reads as
		// DeadlineExceeded, and that is a hiccup of the panel.
		if ctx.Err() != nil {
			return nil, c.redact(err)
		}
		return make(map[int]int), nil
	}
	if r == nil || r.StatusCode() >= 300 {
		return make(map[int]int), nil
	}
	if err := json.Unmarshal(r.Body(), alive); err != nil {
		logrus.WithError(err).Warn("unmarshal user alive list error")
		return make(map[int]int), nil
	}
	if alive.Alive == nil {
		alive.Alive = make(map[int]int)
	}
	c.AliveMap = alive
	return alive.Alive, nil
}

type UserTraffic struct {
	UID      int
	Upload   int64
	Download int64
}

// ReportUserTraffic reports the user traffic
func (c *Client) ReportUserTraffic(ctx context.Context, userTraffic []UserTraffic) error {
	data := make(map[int][]int64, len(userTraffic))
	for i := range userTraffic {
		data[userTraffic[i].UID] = []int64{userTraffic[i].Upload, userTraffic[i].Download}
	}
	const path = "/api/v1/server/UniProxy/push"
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	r, err := c.client.R().
		SetContext(ctx).
		SetBody(data).
		ForceContentType("application/json").
		Post(path)
	if err != nil {
		if !connected.Load() {
			return &notDeliveredError{c.redact(err)}
		}
		return c.redact(err)
	}
	if err := c.checkStatus(path, r); err != nil {
		return err
	}
	// A maintenance or parking page also comes with status 200.
	if body := jsontext.Value(r.Body()); len(body) > 0 && !body.IsValid() {
		return &notDeliveredError{fmt.Errorf("%s: the answer is not the panel's", path)}
	}
	return nil
}

func (c *Client) ReportNodeOnlineUsers(ctx context.Context, data *map[int][]string) error {
	const path = "/api/v1/server/UniProxy/alive"
	r, err := c.client.R().
		SetContext(ctx).
		SetBody(data).
		ForceContentType("application/json").
		Post(path)
	if err != nil {
		return c.redact(err)
	}
	return c.checkStatus(path, r)
}
