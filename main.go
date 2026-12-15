// proxy-router: turns public free-node subscriptions into one internal
// rotating HTTP/SOCKS proxy backed by mihomo.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/mrichlaz/proxy-router/internal/router"
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	log.SetPrefix("proxy-router ")
	cfg, err := router.LoadConfig(os.Getenv)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	logf := func(format string, args ...any) { log.Printf(format, args...) }
	r, err := router.New(cfg, logf)
	if err != nil {
		log.Fatalf("init: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Printf("starting: control=%s mixed=:%d controller=%s data=%s max_nodes=%d refresh=%s probe=%s threshold=%d",
		cfg.ControlAddr, cfg.MixedPort, cfg.ControllerAddr, cfg.DataDir, cfg.MaxNodes, cfg.RefreshInterval, cfg.ProbeInterval, cfg.FailThreshold)
	if err := r.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatalf("run: %v", err)
	}
	log.Printf("stopped")
}
