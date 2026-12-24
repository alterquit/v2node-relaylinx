package panel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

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
	return callAPI(ctx, c, func(v3 bool) ([]UserInfo, error) { return c.getUserList(ctx, v3) })
}

func (c *Client) getUserList(ctx context.Context, v3 bool) ([]UserInfo, error) {
	path := "/api/v1/server/UniProxy/user"
	if v3 {
		path = pathV3Users
	}
	r, err := c.request(ctx, v3).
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
		if v3 {
			// The v3 error body tells a deleted node (node_not_found) from
			// a missing route.
			raw, _ := io.ReadAll(io.LimitReader(r.RawResponse.Body, 4096))
			return nil, c.statusError(path, code, raw)
		}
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
	return userlist.Users, nil
}

// GetUserAlive fetches the panel's online-IP count per user. Errors other
// than cancellation fail open (empty map) so a panel hiccup never blocks
// users through the device limit.
func (c *Client) GetUserAlive(ctx context.Context) (map[int]int, error) {
	alive, err := callAPI(ctx, c, func(v3 bool) (map[int]int, error) {
		alive, failed, err := c.getUserAlive(ctx, v3)
		if err == nil && failed != nil {
			return alive, failed
		}
		return alive, err
	})
	var failed *StatusError
	if errors.As(err, &failed) {
		return make(map[int]int), nil
	}
	return alive, err
}

// getUserAlive returns the alive map; failed is the panel's error status when
// it answered with one (the map is then empty: fail open).
func (c *Client) getUserAlive(ctx context.Context, v3 bool) (map[int]int, *StatusError, error) {
	path := "/api/v1/server/UniProxy/alivelist"
	if v3 {
		path = pathV3AliveList
	}
	alive := &AliveMap{}
	r, err := c.request(ctx, v3).
		ForceContentType("application/json").
		Get(path)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, err
		}
		return make(map[int]int), nil, nil
	}
	if r == nil {
		return make(map[int]int), nil, nil
	}
	if r.StatusCode() >= 300 {
		return make(map[int]int), c.statusError(path, r.StatusCode(), r.Body()), nil
	}
	if err := json.Unmarshal(r.Body(), alive); err != nil {
		logrus.WithError(err).Warn("unmarshal user alive list error")
		return make(map[int]int), nil, nil
	}
	if alive.Alive == nil {
		alive.Alive = make(map[int]int)
	}
	c.AliveMap = alive
	return alive.Alive, nil, nil
}

type UserTraffic struct {
	UID      int
	Upload   int64
	Download int64
}

// ReportNodeOnlineUsers reports the IPs each user is online from
// ({uid: [ip, ...]}). The panel keeps only the latest report per node, so a
// failed report is not kept: the next interval sends the current one.
func (c *Client) ReportNodeOnlineUsers(ctx context.Context, data *map[int][]string) error {
	if data == nil {
		return nil
	}
	_, err := callAPI(ctx, c, func(v3 bool) (struct{}, error) {
		if v3 {
			return struct{}{}, c.reportOnlineV3(ctx, *data)
		}
		return struct{}{}, c.reportOnlineV1(ctx, data)
	})
	return err
}

func (c *Client) reportOnlineV1(ctx context.Context, data *map[int][]string) error {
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

type onlineEntry struct {
	UserID int      `json:"user_id"`
	IPs    []string `json:"ips"`
}

type onlineReport struct {
	Online []onlineEntry `json:"online"`
}

// reportOnlineV3 sends POST /api/v3/node/alive {"online": [{"user_id", "ips"}]}.
func (c *Client) reportOnlineV3(ctx context.Context, data map[int][]string) error {
	body := onlineReport{Online: make([]onlineEntry, 0, len(data))}
	for uid, ips := range data {
		body.Online = append(body.Online, onlineEntry{UserID: uid, IPs: ips})
	}
	sort.Slice(body.Online, func(i, j int) bool { return body.Online[i].UserID < body.Online[j].UserID })
	r, err := c.v3req(ctx).
		SetBody(body).
		ForceContentType("application/json").
		Post(pathV3Alive)
	if err != nil {
		return c.redact(err)
	}
	return c.checkStatus(pathV3Alive, r)
}
