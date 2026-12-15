package conf

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"

	log "github.com/sirupsen/logrus"

	"github.com/spf13/viper"
)

const DefaultNodeRetryCount = 1
const DefaultNodeTimeout = 15

type Conf struct {
	LogConfig   LogConfig    `mapstructure:"Log"`
	NodeConfigs []NodeConfig `mapstructure:"Nodes"`
	PprofPort   int          `mapstructure:"PprofPort"`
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
	for i := range p.NodeConfigs {
		n := &p.NodeConfigs[i]
		if n.RetryCount == nil {
			n.RetryCount = intPtr(DefaultNodeRetryCount)
		}
		if err := n.validate(); err != nil {
			return fmt.Errorf("Nodes[%d]: %w", i, err)
		}
	}
	return nil
}

func (n *NodeConfig) validate() error {
	n.APIHost = strings.TrimSpace(n.APIHost)
	u, err := url.Parse(n.APIHost)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("ApiHost %q must be an http(s) URL", n.APIHost)
	}
	if u.Scheme == "http" && !isLoopback(u.Hostname()) {
		// The node key travels in the query string of every request.
		log.Warnf("ApiHost %s uses plain HTTP: the node key and user list are sent unencrypted; use https", n.APIHost)
	}
	if n.NodeID <= 0 {
		return fmt.Errorf("NodeID must be a positive number")
	}
	if strings.TrimSpace(n.Key) == "" {
		return fmt.Errorf("ApiKey is empty")
	}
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
