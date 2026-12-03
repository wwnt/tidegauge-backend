package controller

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"tide/internal/lifecycle"
	"tide/tide_server/global"
)

func startHTTPServer(lc *lifecycle.Lifecycle, r http.Handler) {
	ln, err := net.Listen("tcp", global.Config.Listen)
	if err != nil {
		slog.Error("Failed to listen for HTTP server", "listen", global.Config.Listen, "error", err)
		os.Exit(1)
	}

	serverCtx, cancelServer := context.WithCancel(lc.Context())
	server := &http.Server{
		Addr:    global.Config.Listen,
		Handler: r,
		// 只限制读请求头的时间：不设的话，连接后迟迟不发完请求头的客户端可以无限期占着连接。
		// 不能设 ReadTimeout/WriteTimeout——/sync、/sync/station、/relay/feed 和 WebSocket 都是长连接。
		ReadHeaderTimeout: 15 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return serverCtx },
	}

	lc.OnStop("http-server", func(ctx context.Context) error {
		// 先取消 BaseContext，让 /relay/feed 长轮询立刻退出，不再阻塞 Shutdown。
		cancelServer()
		return server.Shutdown(ctx)
	})

	lc.Go("http-server", func(context.Context) {
		if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("HTTP server failed", "error", err)
			os.Exit(1)
		}
	})
}
