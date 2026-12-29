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
	"github.com/wyx2685/v2node/conf"
	"github.com/wyx2685/v2node/core"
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
	node.Version = version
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
	//get node info
	nodes, err := node.New(c.NodeConfigs)
	if err != nil {
		log.WithField("err", err).Error("Get node info failed")
		os.Exit(1)
	}
	log.Info("Got nodes info from server")
	//core
	var reloadCh = make(chan struct{}, 1)
	v2core := core.New(c)
	v2core.ReloadCh = reloadCh
	if err = v2core.Start(nodes.NodeInfos); err != nil {
		log.WithField("err", err).Error("Start core failed")
		os.Exit(1)
	}
	//node
	if err = nodes.Start(c.NodeConfigs, v2core); err != nil {
		log.WithField("err", err).Error("Run nodes failed")
		shutdown(nodes, v2core)
		os.Exit(1)
	}
	log.Info("Nodes started")
	if watch {
		// On file change, just signal reload; do not run reload concurrently here
		err = c.Watch(config, func() {
			select {
			case reloadCh <- struct{}{}:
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

	for {
		select {
		case sig := <-osSignals:
			if sig == syscall.SIGHUP {
				select {
				case reloadCh <- struct{}{}:
				default:
				}
				continue
			}
			log.Info("收到退出信号，正在关闭程序...")
			// Stop cleanly so the last traffic counts are reported to the panel.
			done := make(chan struct{})
			go func() {
				shutdown(nodes, v2core)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				log.Warn("Shutdown timed out")
			}
			os.Exit(0)
		case <-reloadCh:
			log.Info("收到重启信号，正在重新加载配置...")
			if err := reload(config, &nodes, &v2core); err != nil {
				var fatal *fatalReloadError
				if errors.As(err, &fatal) {
					// The old core is already gone: exit so the service
					// manager restarts v2node from a clean state.
					log.WithField("err", err).Fatal("重启失败")
				}
				node.ReloadFailed()
				log.WithField("err", err).Error("重启失败，继续使用当前配置运行")
				continue
			}
			log.Info("重启成功")
		}
	}
}

func shutdown(nodes *node.Node, v2core *core.V2Core) {
	node.Stopping()
	if nodes != nil {
		if err := nodes.Close(); err != nil {
			log.WithField("err", err).Warn("Close nodes failed")
		}
	}
	if v2core != nil {
		if err := v2core.Close(); err != nil {
			log.WithField("err", err).Warn("Close core failed")
		}
	}
}

type fatalReloadError struct{ err error }

func (e *fatalReloadError) Error() string { return e.err.Error() }
func (e *fatalReloadError) Unwrap() error { return e.err }

// reload rebuilds the core and nodes from the config file. Everything that
// can fail without side effects (parsing the config, fetching node info and
// users from the panel, building the core from them) happens before the
// running instance is stopped, so a typo in the config or in the panel, or a
// panel outage, no longer takes a working node down.
func reload(config string, nodes **node.Node, v2core **core.V2Core) error {
	// Preserve old reload channel so new core continues to receive signals
	var oldReloadCh chan struct{}
	if *v2core != nil {
		oldReloadCh = (*v2core).ReloadCh
	}

	newConf := conf.New()
	if err := newConf.LoadFromPath(config); err != nil {
		return err
	}
	newNodes, err := node.New(newConf.NodeConfigs)
	if err != nil {
		return fmt.Errorf("fetch node info: %w", err)
	}

	newCore := core.New(newConf)
	if err := newCore.Prepare(newNodes.NodeInfos); err != nil {
		return err
	}
	newCore.Continue(*v2core)
	if err := (*nodes).Handover(newNodes); err != nil {
		log.WithField("err", err).Warn("Close nodes failed")
	}
	if err := (*v2core).Close(); err != nil {
		log.WithField("err", err).Warn("Close core failed")
	}
	applyLogConfig(newConf)

	// Reattach reload channel
	newCore.ReloadCh = oldReloadCh
	if err := newCore.Start(newNodes.NodeInfos); err != nil {
		return &fatalReloadError{err}
	}
	if err := newNodes.Start(newConf.NodeConfigs, newCore); err != nil {
		return &fatalReloadError{err}
	}

	*nodes = newNodes
	*v2core = newCore

	runtime.GC()
	return nil
}
