package conf

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	log "github.com/sirupsen/logrus"

	"github.com/spf13/viper"
)

const DefaultNodeRetryCount = 1
const DefaultNodeTimeout = 15

// Node API versions (NodeConfig.APIVersion).
const (
	// APIVersionAuto uses the v3 node API when the panel lists "node-v3" in
	// GET /api/v3/meta, and the v1/v2 API otherwise.
	APIVersionAuto = "auto"
	// APIVersionV1 always uses the v1/v2 node API (/api/v1/server/UniProxy/*
	// and /api/v2/server/config).
	APIVersionV1 = "v1"
	// APIVersionV3 always uses the v3 node API (/api/v3/node/*).
	APIVersionV3 = "v3"
)

const (
	// DefaultSpoolDirName is the spool folder used when SpoolDir is not set,
	// next to the config file.
	DefaultSpoolDirName = "spool"
	// DefaultSpoolDir is the spool folder for a NodeConfig that was not loaded
	// from a file (next to the default config path).
	DefaultSpoolDir = "/etc/v2node/spool"
	// DefaultSpoolMaxMB caps the pending batches of one node.
	DefaultSpoolMaxMB = 256
)

type Conf struct {
	LogConfig   LogConfig    `mapstructure:"Log"`
	NodeConfigs []NodeConfig `mapstructure:"Nodes"`
	PprofPort   int          `mapstructure:"PprofPort"`
	// SpoolDir holds v3 traffic batches until the panel accepts them, one
	// folder per node. Relative paths are relative to the config file.
	// Default: "spool" next to the config file.
	SpoolDir string `mapstructure:"SpoolDir"`
	// SpoolMaxMB caps the pending batches of each node; past it the oldest
	// are moved to the dead-letter folder. Default 256.
	SpoolMaxMB int `mapstructure:"SpoolMaxMB"`
}

type LogConfig struct {
	Level  string `mapstructure:"Level"`
	Output string `mapstructure:"Output"`
	Access string `mapstructure:"Access"`
}

type NodeConfig struct {
	APIHost    string `mapstructure:"ApiHost"`
	NodeID     int    `mapstructure:"NodeID"`
	Key        string `mapstructure:"ApiKey"`
	Timeout    int    `mapstructure:"Timeout"`
	RetryCount *int   `mapstructure:"RetryCount"`
	// APIVersion picks the panel's node API: "auto" (the default), "v1" or
	// "v3". See APIVersionAuto.
	APIVersion string `mapstructure:"ApiVersion"`

	// Set by LoadFromPath from the top-level settings, not read per node:
	// this node's own spool folder (SpoolDir/SpoolName) and its size cap.
	SpoolDir      string `mapstructure:"-"`
	SpoolMaxBytes int64  `mapstructure:"-"`
}

func New() *Conf {
	return &Conf{
		LogConfig: LogConfig{
			Level:  "info",
			Output: "",
			Access: "none",
		},
	}
}

func (p *Conf) LoadFromPath(filePath string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open config file error: %s", err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Mode().Perm()&0o004 != 0 {
		log.Warnf("%s is world-readable but contains node API keys; run: chmod 600 %s", filePath, filePath)
	}
	v := viper.New()
	v.SetConfigFile(filePath)
	if err := v.ReadInConfig(); err != nil {
		return fmt.Errorf("read config file error: %s", err)
	}
	if err := v.Unmarshal(p); err != nil {
		return fmt.Errorf("unmarshal config error: %s", err)
	}
	if len(p.NodeConfigs) == 0 {
		return fmt.Errorf("config has no Nodes")
	}
	spoolBase, err := p.spoolBase(filePath)
	if err != nil {
		return err
	}
	if p.SpoolMaxMB < 0 {
		return fmt.Errorf("SpoolMaxMB must not be negative")
	}
	if p.SpoolMaxMB == 0 {
		p.SpoolMaxMB = DefaultSpoolMaxMB
	}
	seen := make(map[string]int)
	for i := range p.NodeConfigs {
		n := &p.NodeConfigs[i]
		if n.RetryCount == nil {
			n.RetryCount = intPtr(DefaultNodeRetryCount)
		}
		if err := n.validate(); err != nil {
			return fmt.Errorf("Nodes[%d]: %w", i, err)
		}
		key := fmt.Sprintf("%s-%d", n.APIHost, n.NodeID)
		if j, ok := seen[key]; ok {
			return fmt.Errorf("Nodes[%d] is the same node as Nodes[%d]", i, j)
		}
		seen[key] = i
		n.SpoolDir = filepath.Join(spoolBase, SpoolName(n.APIHost, n.NodeID))
		n.SpoolMaxBytes = int64(p.SpoolMaxMB) << 20
	}
	return nil
}

// spoolBase resolves SpoolDir: default "spool" next to the config file, and
// relative paths relative to the config file's folder.
func (p *Conf) spoolBase(configPath string) (string, error) {
	base := strings.TrimSpace(p.SpoolDir)
	if base == "" {
		base = DefaultSpoolDirName
	}
	if !filepath.IsAbs(base) {
		abs, err := filepath.Abs(configPath)
		if err != nil {
			return "", fmt.Errorf("resolve config path error: %s", err)
		}
		base = filepath.Join(filepath.Dir(abs), base)
	}
	p.SpoolDir = filepath.Clean(base)
	return p.SpoolDir, nil
}

// SpoolName is the folder under SpoolDir that holds one node's traffic
// batches: the panel's host (and path, if any) and the node id, for example
// "panel.example.com-12". The scheme is left out, so moving the panel from
// http to https keeps the same folder.
func SpoolName(apiHost string, nodeID int) string {
	host := strings.TrimSpace(apiHost)
	if u, err := url.Parse(host); err == nil && u.Host != "" {
		host = strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/")
	}
	var b strings.Builder
	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	name := strings.Trim(b.String(), "._-")
	if name == "" {
		name = "panel"
	}
	return fmt.Sprintf("%s-%d", name, nodeID)
}

// ParseAPIVersion normalises an ApiVersion setting ("" means auto).
func ParseAPIVersion(s string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(s)); v {
	case "", APIVersionAuto:
		return APIVersionAuto, nil
	case APIVersionV1, APIVersionV3:
		return v, nil
	default:
		return "", fmt.Errorf("ApiVersion %q must be \"auto\", \"v1\" or \"v3\"", s)
	}
}

func (n *NodeConfig) validate() error {
	n.APIHost = strings.TrimSpace(n.APIHost)
	u, err := url.Parse(n.APIHost)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("ApiHost %q must be an http(s) URL", n.APIHost)
	}
	if u.Scheme == "http" && !isLoopback(u.Hostname()) {
		// The node key travels with every request (query string on v1/v2,
		// Authorization header on v3), readable by anyone on the path.
		log.Warnf("ApiHost %s uses plain HTTP: the node key and user list are sent unencrypted; use https", n.APIHost)
	}
	if n.NodeID <= 0 {
		return fmt.Errorf("NodeID must be a positive number")
	}
	if strings.TrimSpace(n.Key) == "" {
		return fmt.Errorf("ApiKey is empty")
	}
	v, err := ParseAPIVersion(n.APIVersion)
	if err != nil {
		return err
	}
	n.APIVersion = v
	return nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func intPtr(v int) *int {
	return &v
}
