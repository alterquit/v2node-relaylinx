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

// newTestClient returns a client pinned to the v1/v2 node API.
func newTestClient(t *testing.T, url string) *Client {
	t.Helper()
	retry := 0
	c, err := New(&conf.NodeConfig{APIHost: url, NodeID: 7, Key: testToken, Timeout: 2, RetryCount: &retry, APIVersion: conf.APIVersionV1, SpoolDir: t.TempDir()})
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
	c, _ := New(&conf.NodeConfig{APIHost: srv.URL, NodeID: 7, Key: testToken, Timeout: 2, RetryCount: &retry, APIVersion: conf.APIVersionV1})
	err := c.ReportUserTraffic(context.Background(), []UserTraffic{{UID: 1, Upload: 10, Download: 20}})
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusBadGateway {
		t.Fatalf("want StatusError 502, got %v", err)
	}
	if RequestNotDelivered(err) {
		t.Fatal("a proxy's 502 may follow a report the panel took")
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("token leaked in error body: %v", err)
	}
	if n := posts.Load(); n != 1 {
		t.Fatalf("POST must not be retried automatically, got %d attempts", n)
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

// Only what is surely a refusal goes back into the counters on v1/v2.
func TestV1RequestNotDelivered(t *testing.T) {
	const own = `{"message":"token is error"}`
	const page = `<html><body>Bad Gateway</body></html>`
	c := &Client{}
	for _, tc := range []struct {
		code int
		body string
		want bool
	}{
		{500, own, true}, // v2board's abort(500, ...)
		{500, `{"message":""}`, true},
		{503, own, true},
		{500, page, false},
		{500, "", false}, // PHP died halfway
		{503, page, false},
		{502, page, false},
		{504, page, false},
		{504, `{"message":"The upstream server is timing out"}`, false}, // an API gateway
		{520, page, false},
		{524, page, false},
		{400, "", true},
		{403, page, true},
		{413, page, true},
		{429, "", true},
	} {
		if got := RequestNotDelivered(c.statusError("/push", tc.code, []byte(tc.body))); got != tc.want {
			t.Errorf("HTTP %d %q: got %v", tc.code, tc.body, got)
		}
	}
}

// A panel behind a proxy goes down: the one report whose fate is unknown is
// given up, the next ones wait until the panel answers again.
func TestV1OutageCostsOneReport(t *testing.T) {
	var up atomic.Bool
	var pushes, reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		push := strings.HasSuffix(r.URL.Path, "/push")
		if push {
			pushes.Add(1)
		} else {
			reads.Add(1)
		}
		if !up.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if push {
			w.Write([]byte(`{"data":true}`))
			return
		}
		w.Write([]byte(fakeConfig))
	}))
	defer srv.Close()
	retry := 0
	c, _ := New(&conf.NodeConfig{APIHost: srv.URL, NodeID: 7, Key: testToken, Timeout: 2, RetryCount: &retry, APIVersion: conf.APIVersionV1, SpoolDir: t.TempDir()})
	traffic := []UserTraffic{{UID: 1, Upload: 10, Download: 20}}
	ctx := context.Background()
	if err := c.ReportUserTraffic(ctx, traffic); len(Undelivered(err, traffic)) != 0 {
		t.Fatalf("the first report may have arrived: %v", err)
	}
	for range 3 {
		if err := c.ReportUserTraffic(ctx, traffic); len(Undelivered(err, traffic)) != 1 {
			t.Fatalf("the next reports must be kept: %v", err)
		}
	}
	if n := pushes.Load(); n != 1 {
		t.Fatalf("pushed %d times into an outage", n)
	}
	up.Store(true)
	if err := c.ReportUserTraffic(ctx, traffic); err != nil {
		t.Fatal(err)
	}
	before := reads.Load()
	if err := c.ReportUserTraffic(ctx, traffic); err != nil || reads.Load() != before || pushes.Load() != 3 {
		t.Fatalf("once it works, a report is one request again: %v", err)
	}
	// A failed read is a warning too: nothing is pushed into the outage.
	up.Store(false)
	c.GetNodeInfo(ctx)
	if err := c.ReportUserTraffic(ctx, traffic); len(Undelivered(err, traffic)) != 1 || pushes.Load() != 3 {
		t.Fatalf("must be kept: %v", err)
	}
}

// PHP turns an empty object of the form into a list.
func TestEmptySettingsFromTheForm(t *testing.T) {
	c := &Client{NodeId: 1}
	n, err := c.parseNodeInfo([]byte(`{"protocol":"vless","server_port":443,"network":"tcp","network_settings":[]}`))
	if err != nil || string(n.Common.NetworkSettings) != "{}" {
		t.Fatalf("%v %+v", err, n)
	}
	_, err = c.parseNodeInfo([]byte(`{"protocol":"vless","server_port":0}`))
	if err == nil {
		t.Fatal("port 0")
	}
}
