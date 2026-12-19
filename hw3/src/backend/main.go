// The control plane runs as a single process for one administrator.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"simple-ops/internal/api"
	"simple-ops/internal/infra"
	"simple-ops/internal/memory"
	"simple-ops/internal/platform"
	"simple-ops/internal/recon"
	"simple-ops/internal/security"
)

func main() {
	if err := run(); err != nil {
		slog.Error("启动或运行失败", "error", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("listen", "127.0.0.1:8989", "HTTP listen address")
	data := flag.String("data", "", "SQLite and master key directory (default: data next to the executable)")
	flag.Parse()
	if *data == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("定位可执行文件失败: %w", err)
		}
		*data = filepath.Join(filepath.Dir(exe), "data")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	store, err := platform.Open(ctx, *data, os.Getenv("SIMPLE_OPS_MASTER_KEY"))
	if err != nil {
		return err
	}
	defer store.Close()
	base := infra.New(store)
	_, generated, err := base.Bootstrap(ctx, os.Getenv("SIMPLE_OPS_ADMIN_PASSWORD"))
	if err != nil {
		return err
	}
	if generated != "" {
		fmt.Printf("首次启动，用户名 admin，随机密码 %s（仅显示一次，请妥善保存）\n", generated)
	}
	sec := &security.Service{Service: base}
	mem := &memory.Service{Service: sec}
	core := &recon.Service{Service: sec, Memory: mem}
	if err = core.Recover(ctx); err != nil {
		return err
	}
	server := http.Server{Handler: api.New(core, mem), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 16}
	done := make(chan struct{})
	go func() { defer close(done); core.Run(ctx) }()
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	slog.Info("控制面已启动", "url", "http://"+listener.Addr().String(), "data", *data)
	select {
	case <-ctx.Done():
	case err = <-serveErr:
		stop()
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if e := server.Shutdown(shutdown); e != nil {
		_ = server.Close()
	}
	select {
	case <-done:
	case <-shutdown.Done():
		slog.Warn("等待在途任务超时，重启时将核查未完成的下发记录")
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
