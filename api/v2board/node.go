package panel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"encoding/json"
)

// Security type
const (
	None    = 0
	Tls     = 1
	Reality = 2
)

type NodeInfo struct {
	Id           int
	Type         string
	Security     int
	PushInterval time.Duration
	PullInterval time.Duration
	Tag          string
	Common       *CommonNode
	// Hash identifies the panel's answer this was read from.
	Hash string
}

// ConfigError means the panel answered, but with a config this node cannot
// use: asking again changes nothing until somebody corrects the node's form.
type ConfigError struct {
	Hash string // of the answer, as in NodeInfo.Hash
	Err  error
}

func (e *ConfigError) Error() string { return e.Err.Error() }
func (e *ConfigError) Unwrap() error { return e.Err }

type CommonNode struct {
	Protocol   string      `json:"protocol"`
	ListenIP   string      `json:"listen_ip"`
	ServerPort int         `json:"server_port"`
	Routes     []Route     `json:"routes"`
	BaseConfig *BaseConfig `json:"base_config"`
	//vless vmess trojan
	Tls                  int         `json:"tls"`
	TlsSettings          TlsSettings `json:"tls_settings"`
	CertInfo             *CertInfo
	Network              string          `json:"network"`
	NetworkSettings      json.RawMessage `json:"network_settings"`
	TrustedXForwardedFor []string        `json:"trusted_x_forwarded_for"`
	Encryption           string          `json:"encryption"`
	EncryptionSettings   EncSettings     `json:"encryption_settings"`
	ServerName           string          `json:"server_name"`
	Flow                 string          `json:"flow"`
	//shadowsocks
	Cipher    string `json:"cipher"`
	ServerKey string `json:"server_key"`
	//tuic
	CongestionControl string `json:"congestion_control"`
	ZeroRTTHandshake  bool   `json:"zero_rtt_handshake"`
	//anytls
	PaddingScheme []string `json:"padding_scheme,omitempty"`
	//hysteria hysteria2
	UpMbps                  int    `json:"up_mbps"`
	DownMbps                int    `json:"down_mbps"`
	Obfs                    string `json:"obfs"`
	ObfsPassword            string `json:"obfs_password"`
	Ignore_Client_Bandwidth bool   `json:"ignore_client_bandwidth"`
}

type Route struct {
	Id          int      `json:"id"`
	Match       []string `json:"match"`
	Action      string   `json:"action"`
	ActionValue *string  `json:"action_value"`
}

type BaseConfig struct {
	PushInterval           any `json:"push_interval"`
	PullInterval           any `json:"pull_interval"`
	DeviceOnlineMinTraffic int `json:"device_online_min_traffic"`
	NodeReportMinTraffic   int `json:"node_report_min_traffic"`
}

type TlsSettings struct {
	ServerName       string   `json:"server_name"`
	ServerNames      []string `json:"server_names"`
	Dest             string   `json:"dest"`
	ServerPort       string   `json:"server_port"`
	ShortId          string   `json:"short_id"`
	ShortIds         []string `json:"short_ids"`
	PrivateKey       string   `json:"private_key"`
	Mldsa65Seed      string   `json:"mldsa65Seed"`
	Xver             uint64   `json:"xver,string"`
	CertMode         string   `json:"cert_mode"`
	CertFile         string   `json:"cert_file"`
	KeyFile          string   `json:"key_file"`
	TlsCert          string   `json:"tls_cert"`
	TlsKey           string   `json:"tls_key"`
	Provider         string   `json:"provider"`
	DNSEnv           string   `json:"dns_env"`
	RejectUnknownSni string   `json:"reject_unknown_sni"`
}

type CertInfo struct {
	CertMode         string
	CertFile         string
	KeyFile          string
	TlsCert          string
	TlsKey           string
	Email            string
	CertDomain       string
	DNSEnv           map[string]string
	Provider         string
	RejectUnknownSni bool
}

type EncSettings struct {
	Mode          string `json:"mode"`
	Ticket        string `json:"ticket"`
	ServerPadding string `json:"server_padding"`
	PrivateKey    string `json:"private_key"`
}

const (
	defaultInterval = 60 * time.Second
	minInterval     = 5 * time.Second
)

// GetNodeInfo returns the node's config, or nil, nil when it has not changed.
func (c *Client) GetNodeInfo(ctx context.Context) (*NodeInfo, error) {
	return callAPI(ctx, c, func(v3 bool) (*NodeInfo, error) { return c.getNodeInfo(ctx, v3) })
}

const pathV2Config = "/api/v2/server/config"

func (c *Client) getNodeInfo(ctx context.Context, v3 bool) (node *NodeInfo, err error) {
	path := pathV2Config
	if v3 {
		path = pathV3Config
	}
	r, err := c.request(ctx, v3).
		SetHeader("If-None-Match", c.nodeEtag).
		ForceContentType("application/json").
		Get(path)
	if err != nil {
		return nil, c.redact(err)
	}
	if r == nil {
		return nil, fmt.Errorf("received nil response")
	}
	if r.StatusCode() == 304 {
		return nil, nil
	}
	if err := c.checkStatus(path, r); err != nil {
		return nil, err
	}
	hash := sha256.Sum256(r.Body())
	newBodyHash := hex.EncodeToString(hash[:])
	if c.responseBodyHash == newBodyHash {
		return nil, nil
	}
	node, err = c.parseNodeInfo(r.Body())
	if err != nil {
		// Not remembered below, so a body that failed to parse is read again
		// instead of being treated as "unchanged".
		return nil, &ConfigError{Hash: newBodyHash, Err: c.redact(err)}
	}
	node.Hash = newBodyHash
	c.responseBodyHash = newBodyHash
	c.nodeEtag = r.Header().Get("ETag")
	return node, nil
}

func (c *Client) parseNodeInfo(body []byte) (*NodeInfo, error) {
	node := &NodeInfo{
		Id: c.NodeId,
	}
	// parse protocol params
	cm := &CommonNode{}
	if err := json.Unmarshal(body, cm); err != nil {
		return nil, fmt.Errorf("decode node params error: %s", err)
	}
	if string(bytes.TrimSpace(cm.NetworkSettings)) == "[]" {
		// An empty object in the panel's form: PHP sends it as a list.
		cm.NetworkSettings = json.RawMessage("{}")
	}
	switch cm.Protocol {
	case "vmess", "trojan", "hysteria2", "tuic", "anytls", "vless":
		node.Type = cm.Protocol
		node.Security = cm.Tls
	case "shadowsocks":
		node.Type = cm.Protocol
		node.Security = 0
	default:
		return nil, fmt.Errorf("unsupport protocol: %s", cm.Protocol)
	}
	if cm.ServerPort <= 0 || cm.ServerPort > 65535 {
		return nil, fmt.Errorf("invalid server port: %d", cm.ServerPort)
	}
	node.Tag = fmt.Sprintf("[%s]-%s:%d", c.APIHost, node.Type, node.Id)
	cf := cm.TlsSettings.CertFile
	kf := cm.TlsSettings.KeyFile
	if cf == "" {
		cf = filepath.Join("/etc/v2node/", cm.Protocol+strconv.Itoa(c.NodeId)+".cer")
	}
	if kf == "" {
		kf = filepath.Join("/etc/v2node/", cm.Protocol+strconv.Itoa(c.NodeId)+".key")
	}
	cm.CertInfo = &CertInfo{
		CertMode:         cm.TlsSettings.CertMode,
		CertFile:         cf,
		KeyFile:          kf,
		Email:            "node@v2board.com",
		CertDomain:       cm.TlsSettings.PrimaryServerName(),
		DNSEnv:           make(map[string]string),
		Provider:         cm.TlsSettings.Provider,
		RejectUnknownSni: cm.TlsSettings.RejectUnknownSni == "1",
	}
	if cm.CertInfo.CertMode == "dns" && cm.TlsSettings.DNSEnv != "" {
		envs := strings.Split(cm.TlsSettings.DNSEnv, ",")
		for _, env := range envs {
			kv := strings.SplitN(env, "=", 2)
			if len(kv) == 2 {
				cm.CertInfo.DNSEnv[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
			}
		}
	}
	if cm.CertInfo.CertMode == "remote" {
		cm.CertInfo.TlsCert = cm.TlsSettings.TlsCert
		cm.CertInfo.TlsKey = cm.TlsSettings.TlsKey
	}
	// set interval
	if cm.BaseConfig == nil {
		cm.BaseConfig = &BaseConfig{}
	}
	node.PushInterval = intervalToTime(cm.BaseConfig.PushInterval)
	node.PullInterval = intervalToTime(cm.BaseConfig.PullInterval)

	node.Common = cm
	return node, nil
}

// Scrub takes the node's keys and passwords out of a message: the core names
// the value it does not like, and that may be one of them.
func (n *NodeInfo) Scrub(msg string) string {
	if n == nil || n.Common == nil {
		return msg
	}
	cm := n.Common
	secrets := []string{cm.ServerKey, cm.ObfsPassword, cm.EncryptionSettings.PrivateKey,
		cm.TlsSettings.PrivateKey, cm.TlsSettings.Mldsa65Seed, cm.TlsSettings.TlsKey}
	if cm.CertInfo != nil {
		for _, v := range cm.CertInfo.DNSEnv {
			secrets = append(secrets, v)
		}
	}
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "***")
		}
	}
	return msg
}

// intervalToTime converts the panel's push/pull interval (seconds, as a number
// or a string) to a duration. Missing or invalid values fall back to 60s, and
// very small values are clamped so a misconfigured panel cannot make every
// node poll it in a tight loop.
func intervalToTime(i interface{}) time.Duration {
	var secs float64
	switch v := i.(type) {
	case nil:
		return defaultInterval
	case int:
		secs = float64(v)
	case int64:
		secs = float64(v)
	case float64:
		secs = v
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return defaultInterval
		}
		secs = f
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return defaultInterval
		}
		secs = f
	default:
		return defaultInterval
	}
	if secs <= 0 {
		return defaultInterval
	}
	d := time.Duration(secs * float64(time.Second))
	if d < minInterval {
		return minInterval
	}
	return d
}

func (t TlsSettings) EffectiveServerNames() []string {
	if len(t.ServerNames) > 0 {
		return t.ServerNames
	}
	if t.ServerName == "" {
		return nil
	}
	return []string{t.ServerName}
}

func (t TlsSettings) EffectiveShortIds() []string {
	if len(t.ShortIds) > 0 {
		return t.ShortIds
	}
	if t.ShortId == "" {
		return nil
	}
	return []string{t.ShortId}
}

func (t TlsSettings) PrimaryServerName() string {
	serverNames := t.EffectiveServerNames()
	if len(serverNames) == 0 {
		return ""
	}
	return serverNames[0]
}
