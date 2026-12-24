package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vmihailenco/msgpack/v5"
	"github.com/wyx2685/v2node/conf"
)

// fakePanel is a V2Board panel with the Relaylinx v3 node API, for tests.
type fakePanel struct {
	*httptest.Server
	t *testing.T

	mu         sync.Mutex
	meta       string // "v3", "none" (200 without node-v3), "404", "500", "html"
	broken     int    // every v3 route but meta answers this with a proxy's page (403, 502, or 200)
	drain      bool   // the panel's drain mode: of the v3 routes only traffic is there
	v3         bool   // v3 node routes exist
	statuses   []int  // answers for the next traffic POSTs; 0 drops the connection; empty means 200
	retryAfter string
	maxEntries int // more entries than this answers 413
	usersETag  string

	requests []fakeRequest
	batches  []trafficBody         // every v3 traffic body received
	pushes   []map[string][2]int64 // every v1 push body received
	online   [][]byte              // every v3 alive body received
}

type fakeRequest struct {
	Method, Path, RawQuery          string
	Auth, NodeID, NodeType, IfMatch string
	Status                          int
}

const fakeConfig = `{"protocol":"vless","listen_ip":"0.0.0.0","server_port":443,"network":"tcp","base_config":{"push_interval":60,"pull_interval":60}}`

func newFakePanel(t *testing.T) *fakePanel {
	t.Helper()
	fp := &fakePanel{t: t, meta: "v3", v3: true, usersETag: `"u1"`}
	fp.Server = httptest.NewServer(http.HandlerFunc(fp.handle))
	t.Cleanup(fp.Close)
	return fp
}

func (fp *fakePanel) set(f func(fp *fakePanel)) {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	f(fp)
}

func (fp *fakePanel) snapshot() (reqs []fakeRequest, batches []trafficBody, pushes []map[string][2]int64) {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	return append([]fakeRequest(nil), fp.requests...), append([]trafficBody(nil), fp.batches...), append([]map[string][2]int64(nil), fp.pushes...)
}

func (fp *fakePanel) count(path string) int {
	reqs, _, _ := fp.snapshot()
	n := 0
	for _, r := range reqs {
		if r.Path == path {
			n++
		}
	}
	return n
}

func writeJSON(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	io.WriteString(w, body)
}

func v3Error(w http.ResponseWriter, code int, errCode string) {
	writeJSON(w, code, `{"error":{"code":"`+errCode+`","message":"`+errCode+` from the fake panel"}}`)
}

func (fp *fakePanel) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	fp.mu.Lock()
	rec := fakeRequest{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery,
		Auth: r.Header.Get("Authorization"), NodeID: r.Header.Get("X-Node-Id"),
		NodeType: r.Header.Get("X-Node-Type"), IfMatch: r.Header.Get("If-None-Match")}
	idx := len(fp.requests)
	fp.requests = append(fp.requests, rec)
	fp.mu.Unlock()
	status := fp.serve(w, r, body)
	fp.mu.Lock()
	fp.requests[idx].Status = status
	fp.mu.Unlock()
}

func (fp *fakePanel) serve(w http.ResponseWriter, r *http.Request, body []byte) int {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	path := r.URL.Path
	switch {
	case path == pathMeta:
		switch fp.meta {
		case "v3":
			writeJSON(w, 200, `{"data":{"api":"v3","legacy_apis":["v1","v2"],"features":["node-v3"]}}`)
			return 200
		case "none":
			writeJSON(w, 200, `{"data":{"api":"v3","features":[]}}`)
			return 200
		case "500":
			writeJSON(w, 500, `{"message":"Server Error"}`)
			return 500
		case "html":
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "<html>panel</html>")
			return 200
		default:
			writeJSON(w, 404, `{"message":"Not Found"}`)
			return 404
		}
	case strings.HasPrefix(path, "/api/v3/node/"):
		return fp.serveV3(w, r, body)
	default:
		return fp.serveV1(w, r, body)
	}
}

func (fp *fakePanel) serveV3(w http.ResponseWriter, r *http.Request, body []byte) int {
	if fp.broken != 0 {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(fp.broken)
		io.WriteString(w, "<html>not the panel</html>")
		return fp.broken
	}
	if !fp.v3 || fp.drain && r.URL.Path != pathV3Traffic {
		writeJSON(w, 404, `{"message":"Not Found"}`)
		return 404
	}
	if r.URL.Query().Has("token") {
		v3Error(w, 400, "token_in_query")
		return 400
	}
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		v3Error(w, 401, "invalid_token")
		return 401
	}
	if r.Header.Get("X-Node-Id") != "7" || r.Header.Get("X-Node-Type") != "v2node" {
		v3Error(w, 400, "missing_node_header")
		return 400
	}
	switch r.URL.Path {
	case pathV3Config:
		w.Header().Set("ETag", `"cfg1"`)
		if r.Header.Get("If-None-Match") == `"cfg1"` {
			w.WriteHeader(304)
			return 304
		}
		writeJSON(w, 200, fakeConfig)
		return 200
	case pathV3Users:
		return fp.serveUsers(w, r)
	case pathV3AliveList:
		writeJSON(w, 200, `{"alive":{"1":2}}`)
		return 200
	case pathV3Alive:
		fp.online = append(fp.online, body)
		writeJSON(w, 200, `{"data":{"users":1}}`)
		return 200
	case pathV3Traffic:
		if r.Method != http.MethodPost {
			writeJSON(w, 405, `{"message":"Method Not Allowed"}`)
			return 405
		}
		var b trafficBody
		if err := json.Unmarshal(body, &b); err != nil {
			v3Error(w, 422, "invalid_json")
			return 422
		}
		fp.batches = append(fp.batches, b)
		status := 200
		if len(fp.statuses) > 0 {
			status = fp.statuses[0]
			fp.statuses = fp.statuses[1:]
		} else if fp.maxEntries > 0 && len(b.Traffic) > fp.maxEntries {
			status = 413
		}
		switch status {
		case 0:
			// The panel got the batch but the answer is lost.
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					conn.Close()
				}
			}
		case 200:
			writeJSON(w, 200, `{"data":{"batch_id":"`+b.BatchID+`","status":"accepted","users":`+strconv.Itoa(len(b.Traffic))+`}}`)
		case 298: // a 200 that is not the panel's (a login page, a proxy)
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "<html>sign in to the network</html>")
			status = 200
		case 297: // the panel's answer to another batch
			writeJSON(w, 200, `{"data":{"batch_id":"someone-elses-batch","status":"accepted"}}`)
			status = 200
		case 296: // the answer is cut off after the headers
			w.Header().Set("Content-Length", "500")
			io.WriteString(w, `{"data":{"batch_id":"`+b.BatchID+`","sta`)
			status = 200
		case 410:
			writeJSON(w, 409, `{"message":"a proxy's conflict"}`)
			status = 409
		case 409:
			v3Error(w, 409, "batch_conflict")
		case 413:
			v3Error(w, 413, "batch_too_large")
		case 422:
			v3Error(w, 422, "invalid_payload")
		case 400:
			v3Error(w, 400, "invalid_node_id")
		case 401:
			v3Error(w, 401, "invalid_token")
		case 404:
			v3Error(w, 404, "node_not_found")
		case 503:
			if fp.retryAfter != "" {
				w.Header().Set("Retry-After", fp.retryAfter)
			}
			v3Error(w, 503, "unavailable")
		case 299: // duplicate
			writeJSON(w, 200, `{"data":{"batch_id":"`+b.BatchID+`","status":"duplicate","first_seen_at":1765800003}}`)
			status = 200
		default:
			writeJSON(w, status, `{"message":"proxy says no"}`)
		}
		return status
	}
	writeJSON(w, 404, `{"message":"Not Found"}`)
	return 404
}

func (fp *fakePanel) serveUsers(w http.ResponseWriter, r *http.Request) int {
	w.Header().Set("ETag", fp.usersETag)
	if r.Header.Get("If-None-Match") == fp.usersETag {
		w.WriteHeader(304)
		return 304
	}
	users := UserListBody{Users: []UserInfo{{Id: 1, Uuid: "a"}, {Id: 2, Uuid: "b", SpeedLimit: 5}}}
	if r.Header.Get("X-Response-Format") == "msgpack" {
		b, _ := msgpack.Marshal(users)
		w.Header().Set("Content-Type", "application/x-msgpack")
		w.Write(b)
		return 200
	}
	b, _ := json.Marshal(users)
	writeJSON(w, 200, string(b))
	return 200
}

func (fp *fakePanel) serveV1(w http.ResponseWriter, r *http.Request, body []byte) int {
	q := r.URL.Query()
	if q.Get("token") != testToken || q.Get("node_id") != "7" || q.Get("node_type") != "v2node" {
		writeJSON(w, 403, `{"message":"token is error"}`)
		return 403
	}
	switch r.URL.Path {
	case "/api/v2/server/config":
		writeJSON(w, 200, fakeConfig)
		return 200
	case "/api/v1/server/UniProxy/user":
		return fp.serveUsers(w, r)
	case "/api/v1/server/UniProxy/alivelist":
		writeJSON(w, 200, `{"alive":{"1":2}}`)
		return 200
	case "/api/v1/server/UniProxy/alive":
		writeJSON(w, 200, `{"data":true}`)
		return 200
	case "/api/v1/server/UniProxy/push":
		var data map[string][2]int64
		json.Unmarshal(body, &data)
		fp.pushes = append(fp.pushes, data)
		writeJSON(w, 200, `{"data":true}`)
		return 200
	}
	writeJSON(w, 404, `{"message":"Not Found"}`)
	return 404
}

// newV3TestClient returns a client for the fake panel with its own spool,
// no automatic retries, a fixed clock and no jitter.
func newV3TestClient(t *testing.T, url, version string) *Client {
	t.Helper()
	retry := 0
	c, err := New(&conf.NodeConfig{APIHost: url, NodeID: 7, Key: testToken, Timeout: 2, RetryCount: &retry,
		APIVersion: version, SpoolDir: t.TempDir(), SpoolMaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now()
	c.now = func() time.Time { return base }
	c.jitter = func(d time.Duration) time.Duration { return d }
	return c
}

// advance moves the client's clock forward.
func advance(c *Client, d time.Duration) {
	now := c.now().Add(d)
	c.now = func() time.Time { return now }
}
