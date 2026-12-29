package panel

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vmihailenco/msgpack/v5"
	"github.com/wyx2685/v2node/conf"
)

const testToken = "s3cr3t-node-token"

func newTestClient(t *testing.T, url string) *Client {
	t.Helper()
	retry := 0
	c, err := New(&conf.NodeConfig{APIHost: url, NodeID: 7, Key: testToken, Timeout: 2, RetryCount: &retry})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestIntervalToTime(t *testing.T) {
	cases := []struct {
		in   interface{}
		want time.Duration
	}{
		{nil, defaultInterval},
		{float64(60), 60 * time.Second},
		{"120", 120 * time.Second},
		{" 30 ", 30 * time.Second},
		{"abc", defaultInterval},
		{float64(0), defaultInterval},
		{float64(-5), defaultInterval},
		{float64(1), minInterval},
		{int(90), 90 * time.Second},
		{true, defaultInterval},
	}
	for _, c := range cases {
		if got := intervalToTime(c.in); got != c.want {
			t.Errorf("intervalToTime(%#v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestErrorsDoNotLeakToken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens: connection refused
	c := newTestClient(t, "http://"+addr)
	_, err = c.GetNodeInfo(context.Background())
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("token leaked in error: %v", err)
	}
	if !RequestNotDelivered(err) {
		t.Fatalf("connection refused should count as not delivered: %v", err)
	}
}

func TestReportTrafficStatusChecked(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte("bad gateway " + r.URL.Query().Get("token")))
	}))
	defer srv.Close()
	retry := 3
	c, _ := New(&conf.NodeConfig{APIHost: srv.URL, NodeID: 7, Key: testToken, Timeout: 2, RetryCount: &retry})
	err := c.ReportUserTraffic(context.Background(), []UserTraffic{{UID: 1, Upload: 10, Download: 20}})
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusBadGateway {
		t.Fatalf("want StatusError 502, got %v", err)
	}
	if !RequestNotDelivered(err) {
		t.Fatal("5xx must count as not delivered")
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("token leaked in error body: %v", err)
	}
	if n := posts.Load(); n != 1 {
		t.Fatalf("POST must not be retried automatically, got %d attempts", n)
	}
}

func TestReportAnsweredBySomethingElse(t *testing.T) {
	body := `<html>Down for maintenance</html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	report := func() error {
		return c.ReportUserTraffic(context.Background(), []UserTraffic{{UID: 1, Upload: 10, Download: 20}})
	}
	if err := report(); !RequestNotDelivered(err) {
		t.Fatalf("a maintenance page counts as the panel's receipt: %v", err)
	}
	for _, body = range []string{`{"data":true}`, ``} {
		if err := report(); err != nil {
			t.Fatalf("answer %q: %v", body, err)
		}
	}
}

func TestGetUserListNotModifiedVsEmpty(t *testing.T) {
	var mode atomic.Value
	mode.Store("json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != testToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch mode.Load().(string) {
		case "304":
			w.WriteHeader(http.StatusNotModified)
		case "empty":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"users":[]}`))
		case "msgpack":
			w.Header().Set("Content-Type", "application/x-msgpack")
			b, _ := msgpack.Marshal(UserListBody{Users: []UserInfo{{Id: 3, Uuid: "u3"}}})
			w.Write(b)
		case "500":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"v1"`)
			json.NewEncoder(w).Encode(map[string]any{"users": []map[string]any{{"id": 1, "uuid": "a", "speed_limit": 5, "device_limit": 2}, {"id": 2, "uuid": "b"}}})
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)

	users, err := c.GetUserList(context.Background())
	if err != nil || len(users) != 2 || users[0].SpeedLimit != 5 || users[0].DeviceLimit != 2 {
		t.Fatalf("json list: %v %+v", err, users)
	}
	mode.Store("304")
	if users, err := c.GetUserList(context.Background()); err != nil || users != nil {
		t.Fatalf("304 must return nil, nil; got %v %v", users, err)
	}
	mode.Store("empty")
	if users, err := c.GetUserList(context.Background()); err != nil || users == nil || len(users) != 0 {
		t.Fatalf("empty list must be non-nil and empty; got %#v %v", users, err)
	}
	mode.Store("msgpack")
	if users, err := c.GetUserList(context.Background()); err != nil || len(users) != 1 || users[0].Id != 3 {
		t.Fatalf("msgpack list: %v %+v", err, users)
	}
	mode.Store("500")
	if _, err := c.GetUserList(context.Background()); err == nil {
		t.Fatal("500 must be an error")
	}
}

func TestGetNodeInfoRetriesAfterBadBody(t *testing.T) {
	var body atomic.Value
	body.Store(`{"protocol":"unknown-proto","server_port":443}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	if _, err := c.GetNodeInfo(context.Background()); err == nil {
		t.Fatal("unsupported protocol must fail")
	}
	// The same body must be parsed (and fail) again, not reported as unchanged.
	if n, err := c.GetNodeInfo(context.Background()); err == nil || n != nil {
		t.Fatalf("bad body was cached as unchanged: %v %v", n, err)
	}
	body.Store(`{"protocol":"vless","server_port":443,"network":"tcp"}`)
	n, err := c.GetNodeInfo(context.Background())
	if err != nil || n == nil || n.Type != "vless" {
		t.Fatalf("good body: %v %+v", err, n)
	}
	if n.PushInterval != defaultInterval || n.PullInterval != defaultInterval {
		t.Fatalf("missing base_config must default intervals, got %v/%v", n.PushInterval, n.PullInterval)
	}
	if n2, err := c.GetNodeInfo(context.Background()); err != nil || n2 != nil {
		t.Fatalf("unchanged body must return nil, nil: %v %v", n2, err)
	}
}

func TestRestyLoggerRedacts(t *testing.T) {
	l := &redactingLogger{token: testToken}
	if got := l.clean("GET http://x/?token=%s failed", testToken); strings.Contains(got, testToken) {
		t.Fatalf("not redacted: %s", got)
	}
}
