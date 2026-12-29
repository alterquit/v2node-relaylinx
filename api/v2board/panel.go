package panel

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/go-resty/resty/v2"
	"github.com/wyx2685/v2node/conf"
)

// Panel is the interface for different panel's api.

type Client struct {
	client           *resty.Client
	APIHost          string
	Token            string
	NodeId           int
	nodeEtag         string
	userEtag         string
	responseBodyHash string
	UserList         *UserListBody
	AliveMap         *AliveMap

	header     *resty.Client // for /api/v3 (audit.go)
	headerOnce sync.Once
}

func New(c *conf.NodeConfig) (*Client, error) {
	if strings.TrimSpace(c.APIHost) == "" {
		return nil, errors.New("ApiHost is empty")
	}
	client := resty.New()
	retryCount := conf.DefaultNodeRetryCount
	if c.RetryCount != nil {
		retryCount = *c.RetryCount
	}
	client.SetRetryCount(retryCount)
	// Only GET requests are retried automatically. Retrying a POST (traffic or
	// online-user report) after a timeout can make the panel count it twice;
	// failed reports are kept and resent on the next cycle instead.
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
	p := &Client{
		client:   client,
		Token:    c.Key,
		APIHost:  c.APIHost,
		NodeId:   c.NodeID,
		UserList: &UserListBody{},
		AliveMap: &AliveMap{},
	}
	// resty's built-in logger prints the full request URL (including the node
	// token) on every retry; route it through logrus with the token removed.
	client.SetLogger(&redactingLogger{token: c.Key})
	checkConns(client)
	client.OnError(func(req *resty.Request, err error) {
		var v *resty.ResponseError
		if errors.As(err, &v) {
			// v.Response contains the last response from the server
			// v.Err contains the original error
			logrus.Error(p.redact(v.Err))
		}
	})
	client.SetBaseURL(c.APIHost)
	// set params
	client.SetQueryParams(map[string]string{
		"node_type": "v2node",
		"node_id":   strconv.Itoa(c.NodeID),
		"token":     c.Key,
	})
	return p, nil
}

// connCheck is how long an HTTP/2 connection to the panel may be silent before
// it is tried with a ping, and how long the answer may take.
var connCheck = 15 * time.Second

// checkConns finds connections to a panel that went away without a word. They
// stay in use otherwise: every request waits on them for its whole timeout,
// for minutes after the panel is back.
func checkConns(client *resty.Client) {
	if t, err := client.Transport(); err == nil {
		t.HTTP2 = &http.HTTP2Config{SendPingTimeout: connCheck, PingTimeout: connCheck}
	}
}

// redactingLogger adapts resty's logger to logrus and strips the node token.
// Retry warnings are demoted to debug: the final error is logged by callers.
type redactingLogger struct{ token string }

func (l *redactingLogger) clean(format string, v ...interface{}) string {
	msg := strings.TrimSpace(fmt.Sprintf(format, v...))
	if l.token != "" {
		msg = strings.ReplaceAll(msg, l.token, "***")
	}
	return msg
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
	if !strings.Contains(msg, c.Token) {
		return err
	}
	return &redactedError{msg: strings.ReplaceAll(msg, c.Token, "***"), err: err}
}

// StatusError is returned when the panel answers with a non-2xx status.
type StatusError struct {
	Path string
	Code int
	Body string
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
	body := strings.TrimSpace(string(r.Body()))
	if len(body) > 200 {
		body = body[:200] + "..."
	}
	if c.Token != "" {
		body = strings.ReplaceAll(body, c.Token, "***")
	}
	return &StatusError{Path: path, Code: code, Body: body}
}

// notDeliveredError is a request that did not reach the panel, whatever its
// text says: a host that does not react at all gives "deadline exceeded", like
// a panel that is slow to answer.
type notDeliveredError struct{ error }

func (e *notDeliveredError) Unwrap() error { return e.error }

// RequestNotDelivered reports whether err means the panel certainly did not
// process the request: it answered with an error status, something else
// answered, or the connection could not be established. For other failures (for example a timeout after
// the request was sent) the panel may already have applied it.
func RequestNotDelivered(err error) bool {
	if err == nil {
		return false
	}
	var se *StatusError
	if errors.As(err, &se) {
		return true
	}
	var nd *notDeliveredError
	if errors.As(err, &nd) {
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
