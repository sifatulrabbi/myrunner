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

var version = "dev"

func main() {
	configPath := flag.String("config", "myrunner.yaml", "path to the myrunner YAML config")
	printVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *printVersion {
		fmt.Println("myrunner", version)
		return
	}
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

	// The embedded smokescreen stops serving on these signals: https://github.com/stripe/smokescreen/blob/ba23929ad7c9/pkg/smokescreen/smokescreen.go#L1317
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGUSR2)
	defer stop()

	vms := applecontainer.New(applecontainer.Config{Image: cfg.VM.Image, StateDir: cfg.VMStateDir(), Logger: log})
	for _, s := range cfg.ScaleSets {
		if err := vms.CheckVMName(myrunner.LongestRunnerName(s.Name)); err != nil {
			return fmt.Errorf("%s: state_dir: %w", configPath, err)
		}
	}

	key, err := githubapp.PrivateKeyFromKeychain(ctx, cfg.GitHub.KeychainService, cfg.GitHub.AppID)
	if err != nil {
		return err
	}
	owner, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("hostname: %w", err)
	}

	daemon := myrunner.New(cfg, myrunner.Deps{
		GitHub: githubscaleset.New(githubapp.App{ID: cfg.GitHub.AppID, PrivateKey: key}, owner, version, time.Now, log),
		VMs:    vms,
		Clock:  myrunner.SystemClock{},
		Logger: log,
	})

	proxy, err := egressproxy.Start(ctx, egressproxy.Config{
		Listen:    cfg.Egress.Listen,
		Dir:       cfg.EgressDir(),
		Allowlist: cfg.Egress.Allowlist,
		Logs:      os.Stderr,
		Refused:   daemon.EgressRefused,
	})
	if err != nil {
		return fmt.Errorf("egress proxy: %w", err)
	}
	defer proxy.Stop()
	log.Info("egress proxy started", "listen", cfg.Egress.Listen, "dir", cfg.EgressDir(), "allowlist", cfg.Egress.Allowlist)

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		select {
		case <-proxy.Exited():
			cancel(errors.New("egress proxy exited"))
		case <-ctx.Done():
		}
	}()

	log.Info("myrunner started", "version", version, "config", configPath, "scale_sets", len(cfg.ScaleSets))
	return daemon.Run(ctx)
}
