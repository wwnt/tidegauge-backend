package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os/signal"
	"syscall"
	"time"

	"tide/pkg/project"
	"tide/tide_client/controller"
	"tide/tide_client/global"
)

func init() {
	flag.StringVar(&global.Config.LogLevel, "log", "debug", "log level")
	cfgName := flag.String("config", "config.json", "Config file")
	flag.Parse()

	global.Init(*cfgName)
}

func main() {
	lc := project.NewLifecycle(context.Background())
	controller.Init(lc)

	// 这个监听只提供 pprof 调试端点，与采集无关：没配置就不启动（空地址会去绑 :80，
	// 普通用户必然失败），绑定失败也只记日志，不能因此让采集进程退出重启。
	if global.Config.Listen == "" {
		slog.Info("Debug HTTP listener disabled: listen is not configured")
	} else {
		pprofSrv := &http.Server{
			Addr:              global.Config.Listen,
			ReadHeaderTimeout: 10 * time.Second,
		}
		lc.OnStop("pprof-http", pprofSrv.Shutdown)
		lc.Go("pprof-http", func(context.Context) {
			if err := pprofSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("Debug HTTP listener exited", "listen", global.Config.Listen, "error", err)
			}
		})
	}

	sigCtx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	<-sigCtx.Done()
	stopSig()

	slog.Info("Shutdown signal received, stopping client")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := lc.Shutdown(shutdownCtx); err != nil {
		slog.Error("Graceful shutdown finished with errors", "error", err)
	}
	slog.Info("Client stopped")
}
