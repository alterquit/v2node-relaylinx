package panel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"

	"github.com/go-resty/resty/v2"
)

// The audit report: what the node did (started, stopped, its config changed,
// the panel was out of reach) and, only when the panel asks for it, how many
// connections and bytes each customer had on this node in each hour.
//
// It never holds a destination, a domain, a customer's address or their UUID.
// These types are the whole of what is sent: do not add such a field.

// AuditFeature is the name in /api/v3/meta that says the panel takes reports.
const AuditFeature = "node-audit"

const (
	metaPath  = "/api/v3/meta"
	auditPath = "/api/v3/node/audit"
)

// AuditEvent is something the node did. Detail holds short words and numbers,
// never an error's own text: that can name hosts or carry the node token.
type AuditEvent struct {
	At     int64          `json:"at"`
	Code   string         `json:"code"`
	Detail map[string]any `json:"detail,omitempty"`
}

// AuditConn is one customer's use of this node in one hour.
type AuditConn struct {
	Hour     int64 `json:"hour"` // unix time the hour began
	UID      int   `json:"user_id"`
	Conns    int64 `json:"conns"`
	Upload   int64 `json:"u"`
	Download int64 `json:"d"`
}

// AuditReport is sent unchanged, with the same ID, until the panel has
// answered it: the panel counts an ID once, so resending is always safe.
type AuditReport struct {
	ID          string       `json:"report_id"`
	Version     string       `json:"version,omitempty"`
	Events      []AuditEvent `json:"events"`
	Connections []AuditConn  `json:"connections"`
}

func NewAuditReportID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return hex.EncodeToString(b)
}

// newHeaderClient makes the client for /api/v3, where the node token travels
// in a header and is refused in the URL.
func newHeaderClient(p *Client) *resty.Client {
	c := resty.New().
		SetBaseURL(p.APIHost).
		SetTimeout(p.client.GetClient().Timeout).
		SetLogger(&redactingLogger{token: p.Token}).
		SetRedirectPolicy(resty.NoRedirectPolicy())
	checkConns(c)
	return c
}

func (c *Client) v3(ctx context.Context) *resty.Request {
	c.headerOnce.Do(func() { c.header = newHeaderClient(c) })
	return c.header.R().SetContext(ctx).SetHeader("Accept", "application/json")
}

// GetAuditMode asks the panel what it takes. A panel without the overlay, or
// with the feature off, is (false, false, nil).
func (c *Client) GetAuditMode(ctx context.Context) (enabled, connections bool, err error) {
	r, err := c.v3(ctx).Get(metaPath)
	if err != nil {
		return false, false, c.redact(err)
	}
	if r.StatusCode() == http.StatusNotFound {
		return false, false, nil
	}
	if err := c.checkStatus(metaPath, r); err != nil {
		return false, false, err
	}
	var body struct {
		Data struct {
			Features  []string `json:"features"`
			NodeAudit struct {
				Connections bool `json:"connections"`
			} `json:"node_audit"`
		} `json:"data"`
	}
	if err := json.Unmarshal(r.Body(), &body); err != nil {
		return false, false, fmt.Errorf("%s: not the panel's answer", metaPath)
	}
	enabled = slices.Contains(body.Data.Features, AuditFeature)
	return enabled, enabled && body.Data.NodeAudit.Connections, nil
}

// ReportAudit sends one report. Only an answer that names the report's own ID
// counts as delivered.
func (c *Client) ReportAudit(ctx context.Context, report *AuditReport) error {
	r, err := c.v3(ctx).
		SetAuthToken(c.Token).
		SetHeader("X-Node-Id", strconv.Itoa(c.NodeId)).
		SetHeader("X-Node-Type", "v2node").
		SetBody(report).
		Post(auditPath)
	if err != nil {
		return c.redact(err)
	}
	if err := c.checkStatus(auditPath, r); err != nil {
		return err
	}
	var body struct {
		Data struct {
			ID string `json:"report_id"`
		} `json:"data"`
	}
	if json.Unmarshal(r.Body(), &body) != nil || body.Data.ID != report.ID {
		return fmt.Errorf("%s: the answer does not confirm the report", auditPath)
	}
	return nil
}

// AuditRefused reports whether the panel will never take this report as it is.
func AuditRefused(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && (se.Code == http.StatusRequestEntityTooLarge || se.Code == http.StatusUnprocessableEntity)
}

// Reason puts an error into one word for an audit event.
func Reason(err error) string {
	var se *StatusError
	if errors.As(err, &se) {
		return "http_" + strconv.Itoa(se.Code)
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "dns"
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return "timeout"
	}
	var op *net.OpError
	if errors.As(err, &op) {
		return "connect"
	}
	return "other"
}
