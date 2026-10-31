// Command angelcloud-runner is the agent on each FreeBSD host: it registers with the
// backend, watches its desired state, and runs services' cells as jails.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"angelcloud/runner/internal/agent"
)

func main() {
	configPath := flag.String("c", "/usr/local/etc/angelcloud/runner.json", "bootstrap config file")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	// rc.d starts services with a minimal PATH; git and other packages live in /usr/local.
	os.Setenv("PATH", "/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin")
	cfg, err := agent.LoadConfig(*configPath)
	if err != nil {
		log.Error("loading config", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := agent.New(cfg, log).Run(ctx); err != nil && ctx.Err() == nil {
		log.Error("runner stopped", "error", err)
		os.Exit(1)
	}
}
