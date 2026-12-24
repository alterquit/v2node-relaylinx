package panel

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/go-resty/resty/v2"
	"github.com/wyx2685/v2node/conf"
)

// Client talks to one node of a V2Board panel. It speaks both node APIs:
//
//   - v1/v2 (/api/v1/server/UniProxy/*, /api/v2/server/config): the node
//     token travels in the query string; traffic is pushed once and kept in
//     memory only when the panel certainly did not get it.
//   - v3 (/api/v3/node/*, Relaylinx panel overlay): the token travels in the
//     Authorization header; traffic batches carry an id, are written to a
//     disk spool first and resent with the same id until the panel confirms
//     them.
//
// Which one is used follows ApiVersion (see conf.APIVersionAuto); the node
// controller sees the same API either way.
type Client struct {
	client   *resty.Client // v1/v2 routes, token in the query string
	v3client *resty.Client // v3 routes, token in the Authorization header
	APIHost  string
	Token    string
	NodeId   int
	version  string // conf.APIVersionAuto, APIVersionV1 or APIVersionV3

	// Shared by both APIs: the v3 read routes return the v1/v2 bodies byte
	// for byte (with the same ETags), so switching API in auto mode neither
	// reloads the node nor resends the user list.
	nodeEtag         string
	userEtag         string
	responseBodyHash string
	UserList         *UserListBody
	AliveMap         *AliveMap

	detect  detectState
	traffic trafficState
	started time.Time

	now    func() time.Time
	jitter func(time.Duration) time.Duration
}

// New returns a client for one node. It makes no request: in auto mode the
// panel's /api/v3/meta is first read on the first call.
func New(c *conf.NodeConfig) (*Client, error) {
	if strings.TrimSpace(c.APIHost) == "" {
		return nil, errors.New("ApiHost is empty")
	}
	version, err := conf.ParseAPIVersion(c.APIVersion)
	if err != nil {
		return nil, err
	}
	p := &Client{
		Token:    c.Key,
		APIHost:  c.APIHost,
		NodeId:   c.NodeID,
		version:  version,
		UserList: &UserListBody{},
		AliveMap: &AliveMap{},
		now:      time.Now,
		started:  time.Now(),
		jitter:   defaultJitter,
	}
	p.traffic.dir = c.SpoolDir
	if p.traffic.dir == "" {
		p.traffic.dir = filepath.Join(conf.DefaultSpoolDir, conf.SpoolName(c.APIHost, c.NodeID))
	}
	p.traffic.maxBytes = c.SpoolMaxBytes
	if p.traffic.maxBytes <= 0 {
		p.traffic.maxBytes = conf.DefaultSpoolMaxMB << 20
	}

	p.client = p.newRestyClient(c)
	p.client.SetQueryParams(map[string]string{
		"node_type": "v2node",
		"node_id":   strconv.Itoa(c.NodeID),
		"token":     c.Key,
	})
	// v3: never a token in the URL. The Authorization header is added per
	// request (v3req), so the unauthenticated /api/v3/meta probe goes out
	// without it.
	p.v3client = p.newRestyClient(c)
	p.v3client.SetHeaders(map[string]string{
		"X-Node-Id":   strconv.Itoa(c.NodeID),
		"X-Node-Type": "v2node",
	})
	if version == conf.APIVersionV3 {
		p.logger().Info("Using the v3 node API (ApiVersion: v3)")
	}
	return p, nil
}

func (p *Client) newRestyClient(c *conf.NodeConfig) *resty.Client {
	client := resty.New()
	retryCount := conf.DefaultNodeRetryCount
	if c.RetryCount != nil {
		retryCount = *c.RetryCount
	}
	client.SetRetryCount(retryCount)
	// Only GET requests are retried automatically. On v1/v2 a repeated POST
	// (traffic or online-user report) after a timeout can make the panel
	// count it twice; failed reports are kept and resent on the next cycle
	// instead. On v3 a repeat would be safe (the batch id makes it a
	// duplicate), but the traffic spool already resends on the next cycle,
	// and an automatic retry would double how long a report can hang on a
	// panel that does not answer (three task timeouts in a row reload the
	// core).
	client.AddRetryCondition(func(r *resty.Response, err error) bool {
		if r != nil && r.Request != nil && r.Request.Method != "" && r.Request.Method != http.MethodGet {
			return false
		}
		if err != nil {
			return true
		}
		return r != nil && r.StatusCode() >= 500
	})
	client.SetHeader("User-Agent", fmt.Sprintf("v2node go-resty/%s (https://github.com/go-resty/resty)", resty.Version))
	if c.Timeout > 0 {
		client.SetTimeout(time.Duration(c.Timeout) * time.Second)
	} else {
		client.SetTimeout(time.Duration(conf.DefaultNodeTimeout) * time.Second)
	}
	// resty's built-in logger prints the full request URL (including the node
	// token on v1/v2) on every retry; route it through logrus with the token
	// removed.
	client.SetLogger(&redactingLogger{token: c.Key})
	client.OnError(func(req *resty.Request, err error) {
		var v *resty.ResponseError
		if errors.As(err, &v) {
			// v.Response contains the last response from the server
			// v.Err contains the original error
			logrus.Error(p.redact(v.Err))
		}
	})
	client.SetBaseURL(c.APIHost)
	return client
}

func (c *Client) logger() *logrus.Entry {
	return logrus.WithFields(logrus.Fields{"panel": c.APIHost, "node": c.NodeId})
}

// redactingLogger adapts resty's logger to logrus and strips the node token.
// Retry warnings are demoted to debug: the final error is logged by callers.
type redactingLogger struct{ token string }

func (l *redactingLogger) clean(format string, v ...interface{}) string {
	return withoutToken(strings.TrimSpace(fmt.Sprintf(format, v...)), l.token)
}

// withoutToken takes the node token out of a text, also as it looks inside a
// URL: a token with characters such as + or / is escaped there.
func withoutToken(s, token string) string {
	if token == "" {
		return s
	}
	s = strings.ReplaceAll(s, token, "***")
	for _, esc := range []string{url.QueryEscape(token), url.PathEscape(token)} {
		s = strings.ReplaceAll(s, esc, "***")
	}
	return s
}

func (l *redactingLogger) Errorf(format string, v ...interface{}) {
	logrus.Debug("resty: " + l.clean(format, v...))
}
func (l *redactingLogger) Warnf(format string, v ...interface{}) {
	logrus.Debug("resty: " + l.clean(format, v...))
}
func (l *redactingLogger) Debugf(format string, v ...interface{}) {
	logrus.Debug("resty: " + l.clean(format, v...))
}

// redactedError hides the node token, which the panel API carries as a query
// parameter and which Go's *url.Error prints as part of the request URL.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

func (c *Client) redact(err error) error {
	if err == nil || c.Token == "" {
		return err
	}
	msg := err.Error()
	clean := withoutToken(msg, c.Token)
	if clean == msg {
		return err
	}
	return &redactedError{msg: clean, err: err}
}

func (c *Client) redactString(s string) string {
	return withoutToken(s, c.Token)
}

// StatusError is returned when the panel answers with a non-2xx status.
type StatusError struct {
	Path string
	Code int
	Body string
	// ErrCode is the v3 error code ({"error": {"code": ...}}), if the body
	// had one. A v3 route that answers 404 without it does not exist.
	ErrCode string
}

func (e *StatusError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("%s: unexpected HTTP status %d", e.Path, e.Code)
	}
	return fmt.Sprintf("%s: unexpected HTTP status %d: %s", e.Path, e.Code, e.Body)
}

func (c *Client) checkStatus(path string, r *resty.Response) error {
	if r == nil {
		return fmt.Errorf("%s: received nil response", path)
	}
	code := r.StatusCode()
	if code >= 200 && code < 300 {
		return nil
	}
	return c.statusError(path, code, r.Body())
}

func (c *Client) statusError(path string, code int, raw []byte) *StatusError {
	// One line in the log, and no markup: an error page says nothing here.
	body := strings.Join(strings.Fields(string(raw)), " ")
	if strings.HasPrefix(body, "<") {
		body = "(an HTML page)"
	}
	if len(body) > 200 {
		body = body[:200] + "..."
	}
	return &StatusError{Path: path, Code: code, Body: c.redactString(body), ErrCode: v3ErrorCode(raw)}
}

// v3ErrorCode returns error.code from a v3 error body, or "".
func v3ErrorCode(body []byte) string {
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil {
		return ""
	}
	return env.Error.Code
}

// RequestNotDelivered reports whether err means the panel certainly did not
// process the request: it answered with an error status, or the connection
// could not be established. For other failures (for example a timeout after
// the request was sent) the panel may already have applied it. This is the
// v1/v2 rule; v3 traffic does not need it (see Undelivered).
func RequestNotDelivered(err error) bool {
	if err == nil {
		return false
	}
	var se *StatusError
	if errors.As(err, &se) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return true
	}
	var unknownAuth x509.UnknownAuthorityError
	if errors.As(err, &unknownAuth) {
		return true
	}
	var recErr tls.RecordHeaderError
	return errors.As(err, &recErr)
}
