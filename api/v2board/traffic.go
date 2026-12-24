package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/wyx2685/v2node/common/spool"
	"github.com/wyx2685/v2node/conf"
)

const (
	// maxBatchEntries is the panel's default entry limit per batch
	// (RELAYLINX_NODE_MAX_BATCH). Bigger reports are cut into several
	// batches; a panel set lower answers 413 and the batch is split.
	maxBatchEntries = 10000

	// Resend timing after an answer that leaves it unknown whether the panel
	// recorded the batch: exponential from backoffBase, capped at backoffMax,
	// at least what Retry-After asks (up to maxRetryAfter).
	backoffBase   = 2 * time.Second
	backoffMax    = 5 * time.Minute
	maxRetryAfter = time.Hour
	// setupRetry is the resend interval after 400, 401 or 404: the batch is
	// fine but the node's setup is wrong.
	setupRetry = 5 * time.Minute
	// maxDrainTime bounds one round of resending, so a long backlog never
	// makes the report task time out (three timeouts reload the core).
	maxDrainTime = 30 * time.Second
	// leftoverWarnEvery is how often waiting v3 batches are logged while the
	// v1/v2 API is in use.
	leftoverWarnEvery = time.Hour
	// diskWarnEvery is how often a disk that does not take batches is logged.
	diskWarnEvery = 10 * time.Minute
	// expireAfter is how long a batch waits here before it may be set aside
	// for its age, and it is sent at least once: a node that was switched off
	// for more than a week sends what it still has, a batch somebody moved
	// back from the dead-letter folder gets its chance, and a clock that is
	// wrong at boot does not throw good batches away.
	expireAfter = time.Hour
	// trafficStuckAfter is how long the panel may refuse v3 traffic while it
	// answers everything else before auto mode reports new traffic on v1/v2.
	trafficStuckAfter = 15 * time.Minute
	maxAgeText        = "7 days"
)

// trafficState is the v3 traffic spool of this node and the resend backoff.
type trafficState struct {
	mu       sync.Mutex
	dir      string
	maxBytes int64
	spool    *spool.Spool
	failures int
	nextTry  time.Time
	lastWarn time.Time
	diskWarn time.Time
	// waiting is what this process knows about the batches in the spool.
	waiting map[string]*batchNote
	// refusedSince is when the panel began to answer v3 traffic with anything
	// but success. Zero after a success; no answer at all does not count.
	refusedSince time.Time
}

// batchNote is what this process knows about a waiting batch. The times come
// from Go's monotonic clock, so setting the system clock does not change them.
type batchNote struct {
	cut   time.Time // when this process cut it; zero for one from elsewhere
	seen  time.Time // when this process first saw it in the spool
	tried bool      // sent at least once since
}

// ReportUserTraffic hands traffic drained from the counters to the panel.
//
// v1/v2: one POST. When it fails, Undelivered gives the whole slice back only
// if the panel certainly did not get it, so it is never counted twice.
//
// v3: the slice becomes one or more batches with random ids, which are
// written to the spool and then sent, oldest batch first. It returns nil once
// the spool has the traffic, whether or not the panel has confirmed it yet: a
// batch that is not confirmed is resent later with the same batch id, which
// the panel counts once.
//
// Whichever API takes the new traffic, batches already cut for v3 only ever go
// to v3: a slice of traffic is in exactly one place.
func (c *Client) ReportUserTraffic(ctx context.Context, userTraffic []UserTraffic) error {
	if c.useV3(ctx) && !c.leaveV3WhenTrafficStuck(ctx) {
		return c.reportTrafficV3(ctx, userTraffic)
	}
	err := c.reportTrafficV1(ctx, userTraffic)
	c.drainLeftovers(ctx)
	return err
}

// leaveV3WhenTrafficStuck moves auto mode back to v1/v2 when the panel has
// refused v3 traffic for a while although it answers the v1/v2 API. A panel
// that is down altogether is no reason: the spool loses nothing, v1 might.
func (c *Client) leaveV3WhenTrafficStuck(ctx context.Context) bool {
	if c.version != conf.APIVersionAuto || !c.trafficStuck() || !c.v1Answers(ctx) {
		return false
	}
	c.leaveV3("the panel has not accepted v3 traffic for " + trafficStuckAfter.String() + " while v1/v2 works")
	return true
}

func (c *Client) trafficStuck() bool {
	since := c.trafficRefusedSince()
	return !since.IsZero() && c.now().Sub(since) >= trafficStuckAfter
}

func (c *Client) trafficRefusedSince() time.Time {
	c.traffic.mu.Lock()
	defer c.traffic.mu.Unlock()
	return c.traffic.refusedSince
}

// reportTrafficV1 makes one POST. After a failure that leaves open whether the
// panel applied it, that traffic is given up (RequestNotDelivered). So that an
// outage costs one report and not one a minute, the next report waits until
// the panel answers a read again; until then the traffic stays in the counters.
func (c *Client) reportTrafficV1(ctx context.Context, userTraffic []UserTraffic) error {
	if c.v1Doubt.Load() && !c.v1Answers(ctx) {
		return errNotSent
	}
	err := c.pushV1(ctx, userTraffic)
	c.v1Doubt.Store(err != nil && !RequestNotDelivered(err))
	return err
}

func (c *Client) pushV1(ctx context.Context, userTraffic []UserTraffic) error {
	data := make(map[int][]int64, len(userTraffic))
	for i := range userTraffic {
		data[userTraffic[i].UID] = []int64{userTraffic[i].Upload, userTraffic[i].Download}
	}
	const path = "/api/v1/server/UniProxy/push"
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

// SpoolError means v3 traffic could not be written to the spool. Unsaved is
// the part that is not on disk and has to go back into the counters.
type SpoolError struct {
	Err     error
	Unsaved []UserTraffic
}

func (e *SpoolError) Error() string { return "write traffic spool: " + e.Err.Error() }
func (e *SpoolError) Unwrap() error { return e.Err }

// Undelivered returns the part of traffic that a failed ReportUserTraffic did
// not hand over, which the caller puts back into the counters for the next
// report:
//
//   - v3: only what could not be written to the spool. A spooled batch is
//     never put back; it is resent from disk with its own batch id.
//   - v1/v2: everything when the panel certainly did not get it
//     (RequestNotDelivered), nothing after an ambiguous failure, so the panel
//     never counts the same traffic twice.
func Undelivered(err error, traffic []UserTraffic) []UserTraffic {
	var se *SpoolError
	if errors.As(err, &se) {
		return se.Unsaved
	}
	if RequestNotDelivered(err) {
		return traffic
	}
	return nil
}

func (c *Client) reportTrafficV3(ctx context.Context, userTraffic []UserTraffic) error {
	sp, err := c.openSpool(true)
	if err != nil {
		return &SpoolError{Err: err, Unsaved: userTraffic}
	}
	batches, err := c.cutBatches(userTraffic)
	if err != nil {
		return &SpoolError{Err: err, Unsaved: userTraffic}
	}
	for i := range batches {
		c.traffic.mu.Lock()
		c.traffic.note(batches[i].ID, c.now()).cut = c.now()
		c.traffic.mu.Unlock()
		_, err := sp.Add(batches[i])
		if errors.Is(err, spool.ErrInMemory) {
			c.warnDisk(sp, err)
		} else if err != nil {
			c.logger().WithError(err).Errorf("Could not keep a traffic batch for %s; the traffic goes back into the counters for the next report", sp.Dir())
			return &SpoolError{Err: err, Unsaved: batchTraffic(batches[i:])}
		}
	}
	c.drainSpool(ctx, sp)
	return nil
}

// warnDisk logs that batches are only in memory, at most every ten minutes.
func (c *Client) warnDisk(sp *spool.Spool, err error) {
	c.traffic.mu.Lock()
	now := c.now()
	due := c.traffic.diskWarn.IsZero() || now.Sub(c.traffic.diskWarn) >= diskWarnEvery
	if due {
		c.traffic.diskWarn = now
	}
	c.traffic.mu.Unlock()
	if due {
		c.logger().WithError(err).Errorf("Traffic batches cannot be written to %s. They are sent from memory; those the panel has not confirmed are lost if v2node stops before the disk works again", sp.Dir())
	}
}

// cutBatches turns a traffic slice into batches of at most maxBatchEntries
// entries, each with a new random id.
func (c *Client) cutBatches(traffic []UserTraffic) ([]spool.Batch, error) {
	now := c.now().Unix()
	var out []spool.Batch
	for start := 0; start < len(traffic); start += maxBatchEntries {
		end := min(start+maxBatchEntries, len(traffic))
		id, err := spool.NewID()
		if err != nil {
			return nil, err
		}
		b := spool.Batch{ID: id, GeneratedAt: now, Panel: c.APIHost, NodeID: c.NodeId,
			Traffic: make([]spool.Entry, 0, end-start)}
		for _, t := range traffic[start:end] {
			b.Traffic = append(b.Traffic, spool.Entry{UserID: t.UID, U: t.Upload, D: t.Download})
		}
		out = append(out, b)
	}
	return out, nil
}

func batchTraffic(batches []spool.Batch) []UserTraffic {
	var out []UserTraffic
	for _, b := range batches {
		for _, e := range b.Traffic {
			out = append(out, UserTraffic{UID: e.UserID, Upload: e.U, Download: e.D})
		}
	}
	return out
}

// RetryPendingTraffic resends v3 batches that are still waiting.
func (c *Client) RetryPendingTraffic(ctx context.Context) {
	if !c.useV3(ctx) {
		c.drainLeftovers(ctx)
		return
	}
	sp, err := c.openSpool(false)
	if err != nil {
		c.logger().WithError(err).Error("Open traffic spool failed")
		return
	}
	if sp != nil {
		c.drainSpool(ctx, sp)
	}
}

// openSpool opens this node's spool. Without create it returns nil, nil when
// there is none yet, so a node that never used v3 gets no new folders.
func (c *Client) openSpool(create bool) (*spool.Spool, error) {
	c.traffic.mu.Lock()
	defer c.traffic.mu.Unlock()
	if c.traffic.spool != nil {
		return c.traffic.spool, nil
	}
	open := spool.OpenExisting
	if create {
		open = spool.Open
	}
	sp, err := open(c.traffic.dir)
	if err != nil || sp == nil {
		return nil, err
	}
	c.traffic.spool = sp
	return sp, nil
}

// drainLeftovers runs while the v1/v2 API is in use. Batches cut for v3 never
// go through v1/v2 (v1 has no batch ids, so a batch whose answer was lost would
// be counted twice). They are still offered to the v3 traffic route every few
// minutes, whatever /api/v3/meta says: a panel that is on its way back to v1
// (RELAYLINX_NODE_API=drain) lists v3 no more but takes them. A node that never
// used v3 has no spool and sends nothing here.
func (c *Client) drainLeftovers(ctx context.Context) {
	sp, err := c.openSpool(false)
	if err != nil {
		c.logger().WithError(err).Warn("Open traffic spool failed")
		return
	}
	if sp != nil {
		c.drainSpool(ctx, sp)
	}
}

// warnLeftovers logs, once an hour, that v3 batches wait while the v3 traffic
// route is not there.
func (c *Client) warnLeftovers(sp *spool.Spool, waiting int, oldest time.Time) {
	c.traffic.mu.Lock()
	now := c.now()
	due := c.traffic.lastWarn.IsZero() || now.Sub(c.traffic.lastWarn) >= leftoverWarnEvery
	if due {
		c.traffic.lastWarn = now
	}
	c.traffic.mu.Unlock()
	if due {
		c.logger().Warnf("%d traffic batches cut for the v3 node API (oldest from %s) are waiting in %s, but the panel does not take v3 traffic now. "+
			"They are never sent through v1/v2. Set RELAYLINX_NODE_API=drain on the panel to take them; after %s they move to the dead-letter folder",
			waiting, oldest.Format(time.RFC3339), sp.Dir(), maxAgeText)
	}
}

// drainSpool sends the waiting batches, oldest first, until one is not
// confirmed, the backoff says wait, or the time budget is used up.
func (c *Client) drainSpool(ctx context.Context, sp *spool.Spool) {
	if !sp.TryLockDrain() {
		return // another report is sending this node's batches right now
	}
	defer sp.UnlockDrain()
	if err := sp.Persist(); err != nil {
		c.warnDisk(sp, err)
	}
	listed := c.now()
	items, err := sp.List()
	if err != nil {
		c.logger().WithError(err).Error("Read traffic spool failed")
		return
	}
	c.noteWaiting(items, listed)
	items = c.setAside(sp, items)
	if len(items) == 0 {
		// Nothing is waiting, so nothing is stuck (any more).
		c.traffic.mu.Lock()
		c.traffic.refusedSince = time.Time{}
		c.traffic.mu.Unlock()
		return
	}
	if wait := c.retryAt(); c.now().Before(wait) {
		c.logger().Debugf("%d traffic batches waiting; next attempt at %s", len(items), wait.Format(time.TimeOnly))
		return
	}
	stop := time.Now().Add(drainBudget(ctx))
	sent := 0
	for len(items) > 0 && ctx.Err() == nil && time.Now().Before(stop) {
		it := items[0]
		items = items[1:]
		b, err := sp.Load(it)
		if errors.Is(err, fs.ErrNotExist) {
			continue // handled meanwhile
		}
		var corrupt *spool.CorruptError
		if errors.As(err, &corrupt) {
			c.deadLetter(sp, it, nil, "unreadable batch file: "+err.Error())
			continue
		}
		if err != nil {
			// Too many open files, an I/O error: says nothing about the batch.
			c.logger().WithError(err).Errorf("Reading traffic batch %s failed; it stays in the spool", it.ID)
			c.holdOff(metaRetryInterval)
			return
		}
		res := c.sendBatch(ctx, b)
		switch res.outcome {
		case outcomeDone:
			if err := sp.Remove(it); err != nil {
				c.logger().WithError(err).Errorf("Traffic batch %s was accepted but could not be removed from the spool; "+
					"it will be resent and answered as a duplicate", it.ID)
			}
			c.sendSucceeded()
			sent++
			c.logger().Debugf("Traffic batch %s: HTTP %d %s", it.ID, res.status, res.code)
		case outcomeReject:
			c.deadLetter(sp, it, b, "the panel refused it for good ("+res.describe()+"); resending cannot help")
		case outcomeSplit:
			parts, ok := spool.Split(b)
			if !ok {
				c.deadLetter(sp, it, b, "the panel says it is too large ("+res.describe()+") and it cannot be split further")
				continue
			}
			if err := sp.Replace(it, parts); err != nil {
				c.logger().WithError(err).Errorf("Splitting traffic batch %s failed; it stays in the spool", it.ID)
				return
			}
			c.logger().Infof("Panel says traffic batch %s (%d users) is too large; split it into %s and %s",
				it.ID, len(b.Traffic), parts[0].ID, parts[1].ID)
			if items, err = sp.List(); err != nil {
				return
			}
		case outcomeGone:
			if !c.onV3() {
				c.holdOff(setupRetry)
				c.warnLeftovers(sp, len(items)+1, it.Created)
				return
			}
			if c.version == conf.APIVersionAuto {
				c.recheckSoon()
				c.holdOff(metaRetryInterval)
				c.logger().Warnf("Panel answered 404 for the v3 traffic route; checking whether it still offers the v3 node API. "+
					"%d traffic batches stay on disk", len(items)+1)
				return
			}
			fallthrough
		case outcomeSetup:
			c.holdOff(setupRetry)
			c.logger().Errorf("Panel refused traffic batch %s: %s. The node's setup is wrong (ApiKey, NodeID, or the node was deleted in the panel); "+
				"%d traffic batches are kept on disk and retried every %s until it is fixed", it.ID, res.describe(), len(items)+1, setupRetry)
			return
		default: // outcomeRetry
			wait := c.retryLater(res.retryAfter)
			c.logger().Warnf("Traffic batch %s not confirmed (%s); kept on disk, resending it with the same batch id in %s (%d batches waiting)",
				it.ID, res.describe(), wait.Round(time.Second), len(items)+1)
			return
		}
	}
	if sent > 0 && (sent > 1 || len(items) > 0) {
		c.logger().Infof("Sent %d waiting traffic batches; %d still waiting", sent, len(items))
	}
}

func drainBudget(ctx context.Context) time.Duration {
	budget := maxDrainTime
	if dl, ok := ctx.Deadline(); ok {
		if half := time.Until(dl) / 2; half < budget {
			budget = half
		}
	}
	return budget
}

// setAside moves batches older than spool.MaxAge, then the oldest batches
// beyond the size cap, to the dead-letter folder, and returns the rest.
func (c *Client) setAside(sp *spool.Spool, items []spool.Item) []spool.Item {
	expired, over, keep := spool.Overdue(items, c.batchAge, c.traffic.maxBytes)
	for _, it := range expired {
		c.deadLetter(sp, it, nil, "not accepted by the panel within "+maxAgeText+" of being cut; "+
			"the panel forgets batch ids after 30 days, so it is not resent any more")
	}
	for _, it := range over {
		c.deadLetter(sp, it, nil, fmt.Sprintf("the spool went over its size limit (SpoolMaxMB %d); the oldest batches are set aside first",
			c.traffic.maxBytes>>20))
	}
	return keep
}

// note returns the notes on a batch, new ones if need be. t.mu is held.
func (t *trafficState) note(id string, now time.Time) *batchNote {
	n := t.waiting[id]
	if n == nil {
		n = &batchNote{seen: now}
		if t.waiting == nil {
			t.waiting = map[string]*batchNote{}
		}
		t.waiting[id] = n
	}
	return n
}

// noteWaiting starts notes for the batches found in the spool at the given
// time and drops those of batches that left it, so a batch that comes back
// starts anew.
func (c *Client) noteWaiting(items []spool.Item, at time.Time) {
	c.traffic.mu.Lock()
	defer c.traffic.mu.Unlock()
	here := make(map[string]bool, len(items))
	for _, it := range items {
		here[it.ID] = true
		c.traffic.note(it.ID, at)
	}
	for id, n := range c.traffic.waiting {
		if !here[id] && n.seen.Before(at) {
			delete(c.traffic.waiting, id)
		}
	}
}

// batchAge is how long ago a batch was cut; 0 for one that has not had its
// chance to be sent yet (see expireAfter).
func (c *Client) batchAge(it spool.Item) time.Duration {
	c.traffic.mu.Lock()
	defer c.traffic.mu.Unlock()
	now := c.now()
	n := c.traffic.waiting[it.ID]
	if n == nil || !n.tried || now.Sub(n.seen) < expireAfter {
		return 0
	}
	if !n.cut.IsZero() {
		return now.Sub(n.cut)
	}
	return now.Sub(it.Created)
}

// deadLetter moves a batch to the dead-letter folder and logs it loudly: its
// traffic is not counted by the panel until someone settles it by hand.
func (c *Client) deadLetter(sp *spool.Spool, it spool.Item, b *spool.Batch, reason string) {
	if b == nil {
		b, _ = sp.Load(it) // only for the totals in the log
	}
	dst, err := sp.DeadLetter(it, reason)
	if err != nil {
		c.logger().WithError(err).Errorf("Could not move traffic batch %s to the dead-letter folder; it stays pending", it.ID)
		return
	}
	c.traffic.mu.Lock()
	delete(c.traffic.waiting, it.ID)
	c.traffic.mu.Unlock()
	if dst == "" {
		return
	}
	l := c.logger().WithField("file", dst)
	if b != nil {
		users, up, down := b.Totals()
		l = l.WithFields(logrus.Fields{"users": users, "upload": up, "download": down})
	}
	l.Errorf("TRAFFIC NOT COUNTED: batch %s (cut %s) moved to the dead-letter folder: %s. Review the file and settle it by hand",
		it.ID, it.Created.Format(time.RFC3339), reason)
}

type outcome int

const (
	outcomeDone   outcome = iota // 2xx naming the batch: the panel owns it
	outcomeRetry                 // unknown whether it arrived: resend the same batch later
	outcomeSetup                 // 400, 401, 404 node_not_found, anything unexpected: keep, retry slowly
	outcomeGone                  // 404 without a v3 body: the panel has no v3 routes
	outcomeSplit                 // 413: nothing recorded, split into new batches
	outcomeReject                // 409, 422 with a v3 error code: can never be accepted, dead-letter
)

type sendResult struct {
	outcome    outcome
	status     int    // HTTP status, 0 without an answer
	code       string // v3 error code, or data.status on success
	message    string
	retryAfter time.Duration
	err        error
}

func (r sendResult) describe() string {
	if r.err != nil {
		return r.err.Error()
	}
	s := "HTTP " + strconv.Itoa(r.status)
	if r.code != "" {
		s += " " + r.code
	}
	if r.message != "" {
		s += ": " + r.message
	}
	return s
}

type trafficBody struct {
	BatchID     string        `json:"batch_id"`
	GeneratedAt int64         `json:"generated_at,omitempty"`
	Traffic     []spool.Entry `json:"traffic"`
}

// sendBatch sends one batch to POST /api/v3/node/traffic. A transport error
// (timeout, reset connection) leaves it unknown whether the panel recorded
// the batch, which is safe to resolve by resending the same batch.
func (c *Client) sendBatch(ctx context.Context, b *spool.Batch) sendResult {
	r, err := c.v3req(ctx).
		SetBody(trafficBody{BatchID: b.ID, GeneratedAt: b.GeneratedAt, Traffic: b.Traffic}).
		Post(pathV3Traffic)
	c.traffic.mu.Lock()
	c.traffic.note(b.ID, c.now()).tried = true
	c.traffic.mu.Unlock()
	if err != nil {
		return sendResult{outcome: outcomeRetry, err: c.redact(err)}
	}
	res := classifyTraffic(b.ID, r.StatusCode(), r.Header(), r.Body(), c.now())
	res.message = c.redactString(res.message)
	c.traffic.mu.Lock()
	defer c.traffic.mu.Unlock()
	switch res.outcome {
	case outcomeDone, outcomeReject, outcomeSplit:
		c.traffic.refusedSince = time.Time{}
	default:
		if c.traffic.refusedSince.IsZero() {
			c.traffic.refusedSince = c.now()
		}
	}
	return res
}

// classifyTraffic decides what to do with batch id from the panel's answer.
// A batch leaves the spool only on an answer that is certainly the v3 node
// API's own: a success must name the batch, a refusal for good must carry a v3
// error code. Anything a proxy, a login page or a cut connection can produce
// (a 200 with HTML, half a body) leaves it unknown, and the batch is resent.
func classifyTraffic(id string, status int, h http.Header, body []byte, now time.Time) sendResult {
	res := sendResult{status: status}
	var env struct {
		Data struct {
			BatchID string `json:"batch_id"`
			Status  string `json:"status"`
		} `json:"data"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"` // v2board's own error body
	}
	_ = json.Unmarshal(body, &env)
	res.code = env.Error.Code
	if res.code == "" {
		res.code = env.Data.Status
	}
	res.message = env.Error.Message
	if res.message == "" {
		res.message = env.Message
	}
	if len(res.message) > 200 {
		res.message = res.message[:200] + "..."
	}
	switch {
	case status >= 200 && status < 300:
		switch {
		case env.Data.BatchID == id && (env.Data.Status == "accepted" || env.Data.Status == "duplicate"):
			res.outcome = outcomeDone
		default:
			res.outcome = outcomeRetry
			res.message = "the answer is not the panel's confirmation of this batch"
		}
	case env.Error.Code != "" && (status == http.StatusConflict || status == http.StatusUnprocessableEntity):
		res.outcome = outcomeReject
	case status == http.StatusRequestEntityTooLarge:
		res.outcome = outcomeSplit
	case status == http.StatusNotFound && env.Error.Code == "":
		res.outcome = outcomeGone
	case status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500:
		res.outcome = outcomeRetry
		res.retryAfter = parseRetryAfter(h.Get("Retry-After"), now)
	default:
		// 400, 401, 404 node_not_found, and anything unexpected: the batch is
		// fine, the node's setup (or something in front of the panel) is not.
		res.outcome = outcomeSetup
	}
	return res
}

// parseRetryAfter reads Retry-After as seconds or an HTTP date.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	var d time.Duration
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs > int64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		d = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(v); err == nil {
		d = t.Sub(now)
	}
	if d <= 0 {
		return 0
	}
	return min(d, maxRetryAfter)
}

func (c *Client) retryAt() time.Time {
	c.traffic.mu.Lock()
	defer c.traffic.mu.Unlock()
	return c.traffic.nextTry
}

func (c *Client) sendSucceeded() {
	c.traffic.mu.Lock()
	defer c.traffic.mu.Unlock()
	c.traffic.failures = 0
	c.traffic.nextTry = time.Time{}
}

// retryLater schedules the next resend after an unconfirmed batch and
// returns the wait.
func (c *Client) retryLater(retryAfter time.Duration) time.Duration {
	c.traffic.mu.Lock()
	defer c.traffic.mu.Unlock()
	c.traffic.failures++
	d := backoffBase << min(c.traffic.failures-1, 8)
	d = min(c.jitter(min(d, backoffMax)), backoffMax)
	if retryAfter > d {
		d = min(retryAfter, maxRetryAfter)
	}
	c.traffic.nextTry = c.now().Add(d)
	return d
}

// holdOff waits a fixed time before the next resend.
func (c *Client) holdOff(d time.Duration) {
	c.traffic.mu.Lock()
	defer c.traffic.mu.Unlock()
	c.traffic.nextTry = c.now().Add(d)
}

// defaultJitter spreads the resends of many nodes: d plus or minus 25%.
func defaultJitter(d time.Duration) time.Duration {
	if d < 4 {
		return d
	}
	return d - d/4 + rand.N(d/2)
}
