package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	panel "github.com/wyx2685/v2node/api/v2board"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/limiter"
)

const auditToken = "s3cr3t-node-token"

// auditPanel is a panel's /api/v3 as the node sees it.
type auditPanel struct {
	mu       sync.Mutex
	meta     string // body of /api/v3/meta, "" is a 404
	answers  []int  // status codes of the next reports; 200 when empty
	bodies   []string
	reports  []panel.AuditReport // the accepted ones
	badCalls []string
}

func (p *auditPanel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.URL.RawQuery != "" {
		p.badCalls = append(p.badCalls, "query "+r.URL.RawQuery)
	}
	switch r.URL.Path {
	case "/api/v3/meta":
		if r.Header.Get("Authorization") != "" {
			p.badCalls = append(p.badCalls, "token sent to meta")
		}
		if p.meta == "" {
			w.WriteHeader(404)
			return
		}
		io.WriteString(w, p.meta)
	case "/api/v3/node/audit":
		if r.Header.Get("Authorization") != "Bearer "+auditToken || r.Header.Get("X-Node-Id") != "7" || r.Header.Get("X-Node-Type") != "v2node" {
			p.badCalls = append(p.badCalls, "headers")
		}
		b, _ := io.ReadAll(r.Body)
		p.bodies = append(p.bodies, string(b))
		if len(p.answers) > 0 {
			code := p.answers[0]
			p.answers = p.answers[1:]
			if code != 200 {
				w.WriteHeader(code)
				return
			}
		}
		var rep panel.AuditReport
		json.Unmarshal(b, &rep)
		p.reports = append(p.reports, rep)
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"report_id": rep.ID}})
	default:
		w.WriteHeader(404)
	}
}

const (
	metaOff    = `{"data":{"features":["status"]}}`
	metaEvents = `{"data":{"features":["node-audit"],"node_audit":{"connections":false}}}`
	metaAll    = `{"data":{"features":["node-audit"],"node_audit":{"connections":true}}}`
)

func auditSetup(t *testing.T, meta string) (*auditPanel, *panel.Client, *auditor, *time.Time) {
	t.Helper()
	p := &auditPanel{meta: meta}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	api, err := panel.New(&conf.NodeConfig{APIHost: srv.URL, NodeID: 7, Key: auditToken, Timeout: 2})
	if err != nil {
		t.Fatal(err)
	}
	a := newAuditor()
	now := time.Unix(1798000000, 0)
	a.now = func() time.Time { return now }
	t.Cleanup(func() {
		if len(p.badCalls) > 0 {
			t.Errorf("bad calls: %v", p.badCalls)
		}
	})
	return p, api, a, &now
}

func TestAuditOffKeepsAndSendsNothing(t *testing.T) {
	for _, meta := range []string{"", metaOff} {
		p, api, a, _ := auditSetup(t, meta)
		a.event("node_started", nil)
		a.addConns(map[int]int64{5: 3})
		a.sync(context.Background(), api)
		a.event("cert_failed", nil)
		a.addTraffic([]panel.UserTraffic{{UID: 5, Upload: 1, Download: 2}})
		a.sync(context.Background(), api)
		if len(p.bodies) != 0 || len(a.events) != 0 || len(a.uses) != 0 {
			t.Fatalf("meta %q: sent %v, kept %v %v", meta, p.bodies, a.events, a.uses)
		}
	}
}

func TestAuditEventsOnlyWithoutConnections(t *testing.T) {
	p, api, a, _ := auditSetup(t, metaEvents)
	a.event("node_started", nil)
	a.sync(context.Background(), api)
	a.addConns(map[int]int64{5: 3})
	a.event("cert_failed", nil)
	a.sync(context.Background(), api)
	if len(p.reports) != 2 || p.reports[0].Events[0].Code != "node_started" || a.wantsConns() {
		t.Fatalf("%+v", p.reports)
	}
	for _, r := range p.reports {
		if len(r.Connections) != 0 {
			t.Fatal("connections sent without being asked for")
		}
	}
}

func TestAuditConnectionsByHour(t *testing.T) {
	p, api, a, now := auditSetup(t, metaAll)
	a.sync(context.Background(), api) // learns the mode
	a.addConns(map[int]int64{5: 3})
	a.addTraffic([]panel.UserTraffic{{UID: 5, Upload: 10, Download: 20}, {UID: 6, Upload: 1, Download: 1}})
	a.addConns(map[int]int64{5: 2})
	first := now.Unix() - now.Unix()%3600
	*now = now.Add(time.Hour)
	a.addTraffic([]panel.UserTraffic{{UID: 5, Upload: 7, Download: 7}})
	a.sync(context.Background(), api)
	got := map[connKey]panel.AuditConn{}
	for _, r := range p.reports {
		for _, c := range r.Connections {
			got[connKey{c.Hour, c.UID}] = c
		}
	}
	if len(got) != 3 || got[connKey{first, 5}] != (panel.AuditConn{Hour: first, UID: 5, Conns: 5, Upload: 10, Download: 20}) || got[connKey{first + 3600, 5}].Upload != 7 {
		t.Fatalf("%+v", got)
	}
	// Exactly these fields travel: no address, no UUID, no destination.
	var body struct {
		Connections []map[string]any `json:"connections"`
	}
	json.Unmarshal([]byte(p.bodies[len(p.bodies)-1]), &body)
	for _, c := range body.Connections {
		if len(c) != 5 {
			t.Fatalf("fields: %v", c)
		}
	}
}

func TestAuditResendsTheSameReport(t *testing.T) {
	p, api, a, _ := auditSetup(t, metaAll)
	a.sync(context.Background(), api)
	p.answers = []int{503, 502}
	a.addConns(map[int]int64{5: 1})
	a.sync(context.Background(), api)
	a.addConns(map[int]int64{5: 1}) // must not get into the report that waits
	a.sync(context.Background(), api)
	a.sync(context.Background(), api)
	if len(p.bodies) != 4 || p.bodies[0] != p.bodies[1] || p.bodies[1] != p.bodies[2] {
		t.Fatalf("a report changed between tries: %v", p.bodies)
	}
	if len(p.reports) != 2 || p.reports[0].ID == p.reports[1].ID || p.reports[0].Connections[0].Conns+p.reports[1].Connections[0].Conns != 2 {
		t.Fatalf("%+v", p.reports)
	}
	// A refusal for good is dropped and does not block the next one.
	p.answers = []int{422}
	a.event("x", nil)
	a.sync(context.Background(), api)
	a.event("y", nil)
	a.sync(context.Background(), api)
	if last := p.reports[len(p.reports)-1]; len(last.Events) != 1 || last.Events[0].Code != "y" {
		t.Fatalf("%+v", last)
	}
}

func TestAuditSwitchedOffDropsWhatWaits(t *testing.T) {
	p, api, a, now := auditSetup(t, metaAll)
	a.sync(context.Background(), api)
	p.answers = []int{503}
	a.event("cert_failed", nil)
	a.addConns(map[int]int64{5: 1})
	a.sync(context.Background(), api)
	a.addConns(map[int]int64{6: 1})
	p.mu.Lock()
	p.meta = metaEvents
	p.mu.Unlock()
	*now = now.Add(auditModeEvery)
	a.sync(context.Background(), api)
	if len(p.reports) != 1 || len(p.reports[0].Connections) != 0 || len(p.reports[0].Events) != 1 {
		t.Fatalf("%+v", p.reports)
	}
}

func TestAuditBounded(t *testing.T) {
	p, api, a, _ := auditSetup(t, metaAll)
	a.sync(context.Background(), api)
	for range auditMaxEvents + 50 {
		a.event("cert_failed", nil)
	}
	many := map[int]int64{}
	for i := 1; i <= auditMaxConns+10; i++ {
		many[i] = 1
	}
	a.addConns(many)
	if len(a.events) != auditMaxEvents || len(a.uses) != auditMaxConns {
		t.Fatal(len(a.events), len(a.uses))
	}
	a.sync(context.Background(), api)
	conns, told := 0, false
	for _, r := range p.reports {
		conns += len(r.Connections)
		if len(r.Connections) > auditSendConns || len(r.Events) > auditSendEvents {
			t.Fatal("report too large")
		}
		for _, e := range r.Events {
			told = told || e.Code == "records_dropped" && e.Detail["count"].(float64) >= 60
		}
	}
	if conns != auditMaxConns || !told {
		t.Fatal(conns, told)
	}
}

func TestAuditConfigChangeNamesOnly(t *testing.T) {
	a := newAuditor()
	mk := func(port int, key string) *panel.NodeInfo {
		return &panel.NodeInfo{Common: &panel.CommonNode{ServerPort: port, TlsSettings: panel.TlsSettings{PrivateKey: key}}}
	}
	a.configChanged(mk(1, "OLDKEY"), mk(2, "NEWKEY"))
	a.configChanged(mk(1, "OLDKEY"), mk(2, "NEWKEY")) // the reload failed, seen again
	a.configChanged(mk(1, "OLDKEY"), mk(1, "OLDKEY"))
	b, _ := json.Marshal(a.events)
	if len(a.events) != 1 || a.events[0].Detail["settings"] != "server_port tls_settings" || strings.Contains(string(b), "KEY") {
		t.Fatalf("%s", b)
	}
}

func TestAuditPanelOutage(t *testing.T) {
	a := newAuditor()
	now := time.Unix(1798000000, 0)
	a.now = func() time.Time { return now }
	a.panelFailed(errors.New("secret text"))
	a.panelAnswered() // one blip is nothing
	for range 5 {
		a.panelFailed(&panel.StatusError{Code: 502, Body: "secret text"})
		now = now.Add(time.Minute)
	}
	a.panelAnswered()
	a.panelAnswered()
	b, _ := json.Marshal(a.events)
	if len(a.events) != 2 || a.events[0].Detail["reason"] != "http_502" || a.events[1].Detail["seconds"] != int64(300) || strings.Contains(string(b), "secret") {
		t.Fatalf("%s", b)
	}
}

func TestLimiterCountsOnlyWhenAsked(t *testing.T) {
	l := limiter.AddLimiter("vless", "t", []panel.UserInfo{{Id: 9, Uuid: "u"}}, nil)
	defer limiter.DeleteLimiter("t")
	l.CheckLimit("t|u", "1.2.3.4", true)
	if len(l.TakeConns()) != 0 {
		t.Fatal("counted while off")
	}
	l.CountConns.Store(true)
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() { l.CheckLimit("t|u", "1.2.3.4", true); l.CheckLimit("t|nobody", "1.2.3.4", true) })
	}
	wg.Wait()
	if got := l.TakeConns(); len(got) != 1 || got[9] != 50 {
		t.Fatal(got)
	}
	if len(l.TakeConns()) != 0 {
		t.Fatal("taken twice")
	}
}
