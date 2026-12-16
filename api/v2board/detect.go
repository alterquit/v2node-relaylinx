package panel

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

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
)

// detectState is auto mode's view of whether the panel offers the v3 node
// API.
type detectState struct {
	mu        sync.Mutex
	known     bool // a clear answer has been seen
	v3        bool
	nextCheck time.Time
	lastProbe time.Time
}

func apiName(v3 bool) string {
	if v3 {
		return "the v3 node API"
	}
	return "the v1/v2 node API"
}

// useV3 reports whether requests go to the v3 node API now. In auto mode it
// reads the panel's /api/v3/meta when a check is due.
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
	switch {
	case !d.known && offered:
		c.logger().Info("Panel offers the v3 node API (node-v3 in /api/v3/meta); using it")
	case !d.known:
		c.logger().Info("Panel does not offer the v3 node API; using the v1/v2 node API")
	case offered && !d.v3:
		c.logger().Info("Panel now offers the v3 node API; switching to it")
	case !offered && d.v3:
		c.logger().Warn("Panel no longer offers the v3 node API; falling back to the v1/v2 node API. " +
			"Traffic batches waiting on disk are kept and sent once the panel offers v3 again")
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

// v3Gone is called after a v3 request failed. When the route was missing
// (the panel's overlay was removed, or RELAYLINX_NODE_API=false) auto mode
// reads the meta again; it returns true when the request should be repeated
// on the v1/v2 API. Forced v3 never falls back.
func (c *Client) v3Gone(ctx context.Context, err error) bool {
	if c.version != conf.APIVersionAuto || !routeMissing(err) {
		return false
	}
	c.recheckSoon()
	return !c.useV3(ctx)
}
