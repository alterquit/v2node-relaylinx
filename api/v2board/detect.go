package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/wyx2685/v2node/conf"
)

const (
	pathMeta      = "/api/v3/meta"
	featureNodeV3 = "node-v3"

	// metaRecheckInterval is how often auto mode reads /api/v3/meta again
	// after a clear answer, so a panel that gains or loses the v3 node API
	// is followed without a restart.
	metaRecheckInterval = time.Hour
	// metaRetryInterval is the wait after the panel could not answer
	// (network error, 5xx); the previous decision stands meanwhile.
	metaRetryInterval = time.Minute
	// minRecheckGap limits how often a v3 route answering 404 triggers an
	// early meta check.
	minRecheckGap = time.Minute
	// v3RetryInterval is the wait before auto mode tries v3 again on a panel
	// that offers it but does not serve it.
	v3RetryInterval = 10 * time.Minute
	// maxV3Misses is how many reads in a row v3 may fail that v1/v2 answers
	// before auto mode goes back to v1/v2.
	maxV3Misses = 3
)

// detectState is auto mode's view of whether the panel offers the v3 node
// API.
type detectState struct {
	mu        sync.Mutex
	known     bool // a clear answer has been seen
	v3        bool
	nextCheck time.Time
	lastProbe time.Time
	misses    int // reads in a row that failed on v3 and worked on v1/v2
}

func apiName(v3 bool) string {
	if v3 {
		return "the v3 node API"
	}
	return "the v1/v2 node API"
}

// useV3 reports whether requests go to the v3 node API now. In auto mode it
// reads the panel's /api/v3/meta when a check is due. A panel that lists v3
// must also serve it before the node moves over: meta needs no token, so it
// says nothing about a proxy that drops the Authorization header or a firewall
// in front of /api/v3/node.
func (c *Client) useV3(ctx context.Context) bool {
	switch c.version {
	case conf.APIVersionV1:
		return false
	case conf.APIVersionV3:
		return true
	}
	d := &c.detect
	d.mu.Lock()
	defer d.mu.Unlock()
	now := c.now()
	if !d.nextCheck.IsZero() && now.Before(d.nextCheck) {
		return d.v3
	}
	offered, definite, err := c.probeMeta(ctx)
	d.lastProbe = now
	if !definite {
		if ctx.Err() != nil {
			// Cancelled (shutdown or task timeout): check again next time.
			d.nextCheck = time.Time{}
			return d.v3
		}
		d.nextCheck = now.Add(metaRetryInterval)
		c.logger().WithError(err).Warnf("Could not check whether the panel offers the v3 node API; using %s for now", apiName(d.v3))
		return d.v3
	}
	d.nextCheck = now.Add(metaRecheckInterval)
	if offered && !d.v3 {
		if err := c.v3Unusable(ctx); err != nil {
			if ctx.Err() != nil {
				d.nextCheck = time.Time{}
				return false
			}
			d.known = true
			d.nextCheck = now.Add(v3RetryInterval)
			c.logger().WithError(err).Warnf("Panel lists the v3 node API but does not serve it to this node; using the v1/v2 node API and trying again in %s", v3RetryInterval)
			return false
		}
		d.misses = 0
	}
	switch {
	case !d.known && offered:
		c.logger().Info("Panel offers the v3 node API (node-v3 in /api/v3/meta); using it")
	case !d.known:
		c.logger().Info("Panel does not offer the v3 node API; using the v1/v2 node API")
	case offered && !d.v3:
		c.logger().Info("Panel now offers the v3 node API; switching to it")
	case !offered && d.v3:
		c.logger().Warn("Panel no longer offers the v3 node API; falling back to the v1/v2 node API. " +
			"Traffic batches waiting on disk are still only sent to the v3 traffic route")
	}
	d.known = true
	d.v3 = offered
	return d.v3
}

// probeMeta asks the panel whether it offers the v3 node API. definite is false
// when the panel could not answer (network error, timeout, 408, 429, 5xx); a
// 404, any other status, or a body without "node-v3" is a clear no.
func (c *Client) probeMeta(ctx context.Context) (offered, definite bool, err error) {
	// No Authorization header: meta is public, and the token is not needed.
	r, err := c.v3client.R().SetContext(ctx).SetHeader("Accept", "application/json").Get(pathMeta)
	if err != nil {
		return false, false, c.redact(err)
	}
	code := r.StatusCode()
	if code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500 {
		return false, false, c.statusError(pathMeta, code, r.Body())
	}
	if code != http.StatusOK {
		return false, true, nil
	}
	var meta struct {
		Data struct {
			Features []string `json:"features"`
		} `json:"data"`
	}
	if json.Unmarshal(r.Body(), &meta) != nil {
		return false, true, nil
	}
	return slices.Contains(meta.Data.Features, featureNodeV3), true, nil
}

// v3Unusable tries an authenticated v3 read, and remembers whether the panel
// still refuses v3 traffic this node has waiting. nil: v3 can be used.
func (c *Client) v3Unusable(ctx context.Context) error {
	if since := c.trafficRefusedSince(); !since.IsZero() {
		return fmt.Errorf("it has refused this node's v3 traffic since %s", since.Format(time.RFC3339))
	}
	r, err := c.v3req(ctx).SetHeader("Accept", "application/json").Get(pathV3Config)
	if err != nil {
		return c.redact(err)
	}
	return c.checkConfigAnswer(pathV3Config, r)
}

// v1Answers reports whether the v1/v2 API serves this node right now.
func (c *Client) v1Answers(ctx context.Context) bool {
	r, err := c.client.R().SetContext(ctx).Get(pathV2Config)
	return err == nil && c.checkConfigAnswer(pathV2Config, r) == nil
}

// checkConfigAnswer tells a node config from an error or somebody else's page.
func (c *Client) checkConfigAnswer(path string, r *resty.Response) error {
	if err := c.checkStatus(path, r); err != nil {
		return err
	}
	var cfg struct {
		Protocol string `json:"protocol"`
	}
	if json.Unmarshal(r.Body(), &cfg) != nil || cfg.Protocol == "" {
		return fmt.Errorf("%s: the answer is not a node config", path)
	}
	return nil
}

// onV3 is auto mode's current choice (or the forced one) without a check.
func (c *Client) onV3() bool {
	if c.version != conf.APIVersionAuto {
		return c.version == conf.APIVersionV3
	}
	c.detect.mu.Lock()
	defer c.detect.mu.Unlock()
	return c.detect.v3
}

// leaveV3 sends everything new to v1/v2 until the next check.
func (c *Client) leaveV3(why string) {
	d := &c.detect
	d.mu.Lock()
	defer d.mu.Unlock()
	d.v3 = false
	d.misses = 0
	d.nextCheck = c.now().Add(v3RetryInterval)
	c.logger().Errorf("Back to the v1/v2 node API for now: %s. Traffic batches waiting on disk are still only sent to v3; trying v3 again in %s", why, v3RetryInterval)
}

// callAPI runs a call that is safe to repeat (a read, or the online report,
// which only replaces the last one) on the API in use. In auto mode a call the
// panel answers but does not serve on v3 is repeated on v1/v2, so a broken v3
// never leaves the node without users or config; after maxV3Misses in a row
// the node goes back to v1/v2. No answer at all is not v3's fault, and v1/v2
// would only wait for the same timeout again.
func callAPI[T any](ctx context.Context, c *Client, call func(v3 bool) (T, error)) (T, error) {
	if !c.useV3(ctx) {
		out, err := call(false)
		if err != nil && !RequestNotDelivered(err) && !badConfig(err) {
			c.v1Doubt.Store(true)
		}
		return out, err
	}
	out, err := call(true)
	if err == nil {
		c.detect.mu.Lock()
		c.detect.misses = 0
		c.detect.mu.Unlock()
		return out, nil
	}
	if c.version != conf.APIVersionAuto || ctx.Err() != nil || !answered(err) || nodeNotFound(err) {
		return out, err
	}
	if routeMissing(err) {
		c.recheckSoon()
	}
	old, oldErr := call(false)
	if oldErr != nil {
		return out, err // the panel's trouble, not v3's
	}
	c.detect.mu.Lock()
	c.detect.misses++
	leave := c.detect.misses >= maxV3Misses && c.detect.v3
	c.detect.mu.Unlock()
	if leave {
		c.leaveV3("v3 failed " + strconv.Itoa(maxV3Misses) + " times in a row where v1/v2 works, last: " + err.Error())
	} else {
		c.logger().WithError(err).Warn("A v3 request failed; repeated it on the v1/v2 node API")
	}
	return old, nil
}

// answered reports whether the panel (or something in front of it) answered at
// all: resty returns a *url.Error when it did not.
func answered(err error) bool {
	var ue *url.Error
	return !errors.As(err, &ue) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func badConfig(err error) bool {
	var ce *ConfigError
	return errors.As(err, &ce)
}

func nodeNotFound(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.ErrCode == "node_not_found"
}

// recheckSoon makes the next call read /api/v3/meta again, but not sooner
// than minRecheckGap after the last read.
func (c *Client) recheckSoon() {
	d := &c.detect
	d.mu.Lock()
	defer d.mu.Unlock()
	at := d.lastProbe.Add(minRecheckGap)
	if at.Before(d.nextCheck) {
		d.nextCheck = at
	}
}

// routeMissing reports a 404 that did not come from the v3 node API (which
// always answers with an error code, such as node_not_found): the route does
// not exist on this panel.
func routeMissing(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == http.StatusNotFound && se.ErrCode == ""
}
