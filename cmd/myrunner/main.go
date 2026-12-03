package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/egressproxy"
	"github.com/sifatulrabbi/myrunner/internal/githubapp"
	"github.com/sifatulrabbi/myrunner/internal/myrunner"
	"github.com/sifatulrabbi/myrunner/internal/myrunner/githubscaleset"
	"github.com/sifatulrabbi/myrunner/internal/vmruntime/applecontainer"
)

const version = "dev"

func main() {
	configPath := flag.String("config", "myrunner.yaml", "path to the myrunner YAML config")
	flag.Parse()
	if err := run(*configPath); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("myrunner stopped", "err", err)
		os.Exit(1)
	}
}

func run(configPath string) error {
	cfg, err := myrunner.LoadConfig(configPath)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.SlogLevel()}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	key, err := githubapp.PrivateKeyFromKeychain(ctx, cfg.GitHub.KeychainService, cfg.GitHub.AppID)
	if err != nil {
		return err
	}
	owner, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("hostname: %w", err)
	}

	proxy, err := egressproxy.Start(ctx, egressproxy.Config{
		Smokescreen: cfg.Egress.Smokescreen,
		Listen:      cfg.Egress.Listen,
		ACLPath:     cfg.EgressACLPath(),
		Allowlist:   cfg.Egress.Allowlist,
		Logs:        os.Stderr,
	})
	if err != nil {
		return fmt.Errorf("egress proxy: %w", err)
	}
	defer proxy.Stop()
	log.Info("egress proxy started", "listen", cfg.Egress.Listen, "acl", cfg.EgressACLPath(), "allowlist", cfg.Egress.Allowlist)

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		select {
		case <-proxy.Exited():
			cancel(fmt.Errorf("egress proxy exited: %v", proxy.ExitErr()))
		case <-ctx.Done():
		}
	}()

	daemon := myrunner.New(cfg, myrunner.Deps{
		GitHub: githubscaleset.New(githubapp.App{ID: cfg.GitHub.AppID, PrivateKey: key}, owner, version, time.Now, log),
		VMs:    applecontainer.New(applecontainer.Config{Image: cfg.VM.Image, StateDir: cfg.VMStateDir(), Logger: log}),
		Clock:  myrunner.SystemClock{},
		Logger: log,
	})
	log.Info("myrunner started", "config", configPath, "scale_sets", len(cfg.ScaleSets))
	return daemon.Run(ctx)
}
