package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
	panel "github.com/wyx2685/v2node/api/v2board"
)

// Audit records for the panel (REWORK.md, "Audit records"). There is no
// setting on the node: it asks the panel what it takes, and with the panel's
// switches off (the default) nothing is kept or sent. Records wait in memory,
// so a crash or a power cut loses what was not sent yet, at most about five
// minutes while the panel answers.

const (
	auditModeEvery   = 5 * time.Minute
	auditMaxEvents   = 300    // waiting; the oldest go first
	auditMaxConns    = 100000 // waiting; new ones are left out above it
	auditSendEvents  = 100    // in one report
	auditSendConns   = 5000
	auditSendReports = 30 // in one run
)

// Version is the node's own version, set by cmd.
var Version string

var (
	stopping   atomic.Bool
	auditorsMu sync.Mutex
	auditors   = map[string]*auditor{}
)

type connKey struct {
	hour int64
	uid  int
}

// auditor holds one node's records. It outlives the controller, so a reload
// loses nothing.
type auditor struct {
	sending sync.Mutex // one sync at a time

	mu         sync.Mutex
	known      bool // the panel has said what it takes
	enabled    bool
	conns      bool
	askedAt    time.Time
	events     []panel.AuditEvent
	uses       map[connKey]*panel.AuditConn
	pending    *panel.AuditReport
	dropped    int64
	runs       int
	failures   int
	failedAt   time.Time
	seenChange [sha256.Size]byte
	now        func() time.Time
}

func newAuditor() *auditor {
	return &auditor{uses: map[connKey]*panel.AuditConn{}, now: time.Now}
}

func auditorFor(host string, id int) *auditor {
	auditorsMu.Lock()
	defer auditorsMu.Unlock()
	key := host + "#" + itoa(id)
	a, ok := auditors[key]
	if !ok {
		a = newAuditor()
		auditors[key] = a
	}
	return a
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func everyAuditor(f func(*auditor)) {
	auditorsMu.Lock()
	defer auditorsMu.Unlock()
	for _, a := range auditors {
		f(a)
	}
}

// Stopping notes that the process is about to end; the nodes' Close then
// sends what is left.
func Stopping() {
	if stopping.Swap(true) {
		return
	}
	everyAuditor(func(a *auditor) { a.event("node_stopped", nil) })
}

// ReloadFailed notes that a new config was not taken and the old one runs on.
func ReloadFailed() {
	everyAuditor(func(a *auditor) { a.event("reload_failed", nil) })
}

func (a *auditor) event(code string, detail map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.eventLocked(code, detail)
}

func (a *auditor) eventLocked(code string, detail map[string]any) {
	if a.known && !a.enabled {
		return
	}
	if len(a.events) >= auditMaxEvents {
		a.events = a.events[1:]
		a.dropped++
	}
	a.events = append(a.events, panel.AuditEvent{At: a.now().Unix(), Code: code, Detail: detail})
}

func (a *auditor) started(n *panel.NodeInfo) {
	a.mu.Lock()
	defer a.mu.Unlock()
	how := "start"
	if a.runs > 0 {
		how = "reload"
	}
	a.runs++
	a.eventLocked("node_started", map[string]any{"how": how, "protocol": n.Type, "port": n.Common.ServerPort})
}

// configChanged names the settings that differ, never their values: private
// keys are among them.
func (a *auditor) configChanged(old, new *panel.NodeInfo) {
	was, is := settings(old), settings(new)
	h := sha256.New()
	var names []string
	for k := range is {
		if !bytes.Equal(was[k], is[k]) {
			names = append(names, k)
		}
	}
	for k := range was {
		if _, ok := is[k]; !ok {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	for _, k := range names {
		h.Write([]byte(k))
		h.Write(is[k])
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	a.mu.Lock()
	defer a.mu.Unlock()
	// A reload that fails is tried again on every poll: note the change once.
	if len(names) == 0 || sum == a.seenChange {
		return
	}
	a.seenChange = sum
	a.eventLocked("config_changed", map[string]any{"settings": strings.Join(names, " ")})
}

func settings(n *panel.NodeInfo) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	if n == nil || n.Common == nil {
		return out
	}
	b, err := json.Marshal(n.Common)
	if err != nil {
		return out
	}
	_ = json.Unmarshal(b, &out)
	delete(out, "CertInfo") // made from tls_settings
	return out
}

// panelFailed is told of every failed poll; two in a row are an event.
func (a *auditor) panelFailed(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failures++
	if a.failures == 1 {
		a.failedAt = a.now()
	}
	if a.failures == 2 {
		a.eventLocked("panel_unreachable", map[string]any{"reason": panel.Reason(err)})
	}
}

func (a *auditor) panelAnswered() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failures >= 2 {
		a.eventLocked("panel_recovered", map[string]any{"seconds": int64(a.now().Sub(a.failedAt).Seconds())})
	}
	a.failures = 0
}

func (a *auditor) wantsConns() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.conns
}

func (a *auditor) addTraffic(list []panel.UserTraffic) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range list {
		if u := a.useLocked(t.UID); u != nil {
			u.Upload += t.Upload
			u.Download += t.Download
		}
	}
}

func (a *auditor) addConns(list map[int]int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for uid, n := range list {
		if u := a.useLocked(uid); u != nil {
			u.Conns += n
		}
	}
}

func (a *auditor) useLocked(uid int) *panel.AuditConn {
	if !a.conns || uid <= 0 {
		return nil
	}
	now := a.now().Unix()
	k := connKey{hour: now - now%3600, uid: uid}
	u, ok := a.uses[k]
	if !ok {
		if len(a.uses) >= auditMaxConns {
			a.dropped++
			return nil
		}
		u = &panel.AuditConn{Hour: k.hour, UID: uid}
		a.uses[k] = u
	}
	return u
}

func (a *auditor) setMode(enabled, conns bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.known, a.enabled, a.conns, a.askedAt = true, enabled, enabled && conns, a.now()
	if !a.enabled {
		a.events, a.pending, a.dropped = nil, nil, 0
	}
	if !a.conns {
		// Switched off means nothing more is stored, also not what is waiting.
		clear(a.uses)
		if a.pending != nil && len(a.pending.Connections) > 0 {
			// Its events are sent again under another id.
			a.events = append(a.pending.Events, a.events...)
			a.pending = nil
		}
	}
}

// next is the report to send now: the one still waiting for an answer, or a
// new one, or nil.
func (a *auditor) next() *panel.AuditReport {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.enabled {
		return nil
	}
	if a.pending != nil {
		return a.pending
	}
	if a.dropped > 0 {
		n := a.dropped
		a.dropped = 0
		a.eventLocked("records_dropped", map[string]any{"count": n})
	}
	if len(a.events) == 0 && len(a.uses) == 0 {
		return nil
	}
	n := min(len(a.events), auditSendEvents)
	r := &panel.AuditReport{
		ID:          panel.NewAuditReportID(),
		Version:     Version,
		Events:      append([]panel.AuditEvent{}, a.events[:n]...),
		Connections: []panel.AuditConn{},
	}
	a.events = append([]panel.AuditEvent(nil), a.events[n:]...)
	for k, u := range a.uses {
		if len(r.Connections) == auditSendConns {
			break
		}
		r.Connections = append(r.Connections, *u)
		delete(a.uses, k)
	}
	a.pending = r
	return r
}

func (a *auditor) done(r *panel.AuditReport) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pending == r {
		a.pending = nil
	}
}

func (a *auditor) sync(ctx context.Context, api *panel.Client) {
	if !a.sending.TryLock() {
		return
	}
	defer a.sending.Unlock()
	a.mu.Lock()
	ask := !a.known || a.now().Sub(a.askedAt) >= auditModeEvery
	a.mu.Unlock()
	if ask {
		enabled, conns, err := api.GetAuditMode(ctx)
		if err != nil {
			log.WithField("err", err).Debug("Audit: the panel did not say what it takes")
			return // as it was before; what waits goes with the next run
		}
		a.setMode(enabled, conns)
	}
	for range auditSendReports {
		r := a.next()
		if r == nil {
			return
		}
		if err := api.ReportAudit(ctx, r); err != nil {
			if !panel.AuditRefused(err) {
				log.WithField("err", err).Warn("Audit report not delivered, sending it again later")
				return
			}
			log.WithField("err", err).Error("Audit report refused by the panel, dropped")
		}
		a.done(r)
	}
}

func (c *Controller) auditTask(ctx context.Context) error {
	c.audit.sync(ctx, c.apiClient)
	c.limiter.CountConns.Store(c.audit.wantsConns())
	return nil
}
