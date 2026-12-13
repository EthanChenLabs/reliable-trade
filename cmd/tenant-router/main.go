// Command tenant-router validates tenant identity before proxying to stable or canary.
package main

import (
	"cmp"
	"context"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/auth"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/httpserver"
)

func main() {
	if err := run(); err != nil {
		slog.Error("tenant-router stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	verifier, err := auth.NewHS256(os.Getenv("RT_AUTH_JWT_SECRET"))
	if err != nil {
		return err
	}
	policy, err := parsePolicy(os.Getenv("RT_TENANT_ROUTING_MODE"), os.Getenv("RT_TENANT_ROUTING_VALUE"))
	if err != nil {
		return err
	}
	stable := &url.URL{Scheme: "http", Host: cmp.Or(os.Getenv("RT_TENANT_STABLE_ADDR"), "server-stable:8080")}
	canary := &url.URL{Scheme: "http", Host: "server-canary:8080"}
	httpConfig := config.Default().HTTP
	httpConfig.Addr = ":8080"
	server := httpserver.New(httpConfig, newRouter(verifier, policy, stable, canary), slog.Default())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return server.Run(ctx, 25*time.Second)
}
