package cmd

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/wyx2685/v2node/common/spool"
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/limiter"
	"github.com/wyx2685/v2node/node"
)

var (
	config string
	watch  bool
)

var serverCommand = cobra.Command{
	Use:   "server",
	Short: "Run v2node server",
	Run:   serverHandle,
	Args:  cobra.NoArgs,
}

func init() {
	serverCommand.PersistentFlags().
		StringVarP(&config, "config", "c",
			"/etc/v2node/config.json", "config file path")
	serverCommand.PersistentFlags().
		BoolVarP(&watch, "watch", "w",
			true, "watch file path change")
	command.AddCommand(&serverCommand)
}

var logFile *os.File

// applyLogConfig sets the log level and output. If the log file cannot be
// opened the current output is kept (the old code then logged to a nil file).
func applyLogConfig(c *conf.Conf) {
	switch c.LogConfig.Level {
	case "debug":
		log.SetLevel(log.DebugLevel)
	case "info":
		log.SetLevel(log.InfoLevel)
	case "warn", "warning":
		log.SetLevel(log.WarnLevel)
	case "error":
		log.SetLevel(log.ErrorLevel)
	}
	if c.LogConfig.Output == "" {
		if logFile != nil {
			log.SetOutput(os.Stdout)
			logFile.Close()
			logFile = nil
		}
		return
	}
	f, err := os.OpenFile(c.LogConfig.Output, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		log.WithField("err", err).Error("Open log file failed, keeping the current log output")
		return
	}
	log.SetOutput(io.Writer(f))
	if logFile != nil {
		logFile.Close()
	}
	logFile = f
}

func startPprof(port int) {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	srv := &http.Server{
		// Loopback only: profiles expose memory contents.
		Addr:              fmt.Sprintf("127.0.0.1:%d", port),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Infof("Starting pprof server on 127.0.0.1:%d", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.WithField("err", err).Error("pprof server failed")
		}
	}()
}

func serverHandle(_ *cobra.Command, _ []string) {
	showVersion()
	log.SetFormatter(&log.TextFormatter{
		DisableTimestamp: true,
		DisableQuote:     true,
		PadLevelText:     false,
	})
	c := conf.New()
	if err := c.LoadFromPath(config); err != nil {
		log.WithField("err", err).Error("Load config file failed")
		os.Exit(1)
	}
	applyLogConfig(c)
	if c.PprofPort != 0 {
		startPprof(c.PprofPort)
	}
	//init limiter
	limiter.Init()
	nodes := node.New()
	if err := nodes.Load(c); err != nil {
		log.WithField("err", err).Error("Start nodes failed")
		os.Exit(1)
	}
	log.Info("Nodes started")
	fileCh := make(chan struct{}, 1)
	if watch {
		// On file change, just signal reload; do not run reload concurrently here
		err := c.Watch(config, func() {
			select {
			case fileCh <- struct{}{}:
			default: // drop if a reload is already queued
			}
		})
		if err != nil {
			log.WithField("err", err).Error("start watch failed")
		}
	}
	// clear memory
	runtime.GC()

	osSignals := make(chan os.Signal, 1)
	signal.Notify(osSignals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	// Nodes that do not run what they should are tried again now and then.
	retry := time.NewTicker(time.Minute)
	defer retry.Stop()

	for {
		select {
		case sig := <-osSignals:
			if sig == syscall.SIGHUP {
				reload(nodes)
				continue
			}
			log.Info("收到退出信号，正在关闭程序...")
			// Stop cleanly so the last traffic counts are reported to the panel.
			done := make(chan struct{})
			go func() {
				nodes.Close()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				log.Warn("Shutdown timed out")
			}
			if n := spool.Unsaved(); n > 0 {
				log.Errorf("TRAFFIC NOT COUNTED: %d traffic batches were neither accepted by the panel nor written to disk and are lost with this process", n)
			}
			os.Exit(0)
		case <-fileCh:
			reload(nodes)
		case <-nodes.Stuck():
			reload(nodes)
		case <-nodes.Changed():
			refresh(nodes)
		case <-retry.C:
			if nodes.Waiting() {
				refresh(nodes)
			}
		}
	}
}

// reload reads the config file and the panel again and rebuilds everything.
// What cannot be read leaves the nodes running as they are.
func reload(nodes *node.Nodes) {
	log.Info("收到重启信号，正在重新加载配置...")
	c := conf.New()
	err := c.LoadFromPath(config)
	if err == nil {
		err = nodes.Load(c)
	}
	if err != nil {
		reloadFailed(nodes, err)
		return
	}
	applyLogConfig(c)
	log.Info("重启成功")
}

// refresh takes over what the panel changed. The nodes log why a new config
// is refused; nothing running is touched then.
func refresh(nodes *node.Nodes) {
	changed, err := nodes.Refresh()
	if err != nil {
		reloadFailed(nodes, err)
		return
	}
	if changed {
		log.Info("重启成功")
	}
}

func reloadFailed(nodes *node.Nodes, err error) {
	if !nodes.Running() {
		// The old core is already gone: exit so the service manager restarts
		// v2node from a clean state.
		log.WithField("err", err).Fatal("重启失败")
	}
	log.WithField("err", err).Error("重启失败，继续使用当前配置运行")
}
