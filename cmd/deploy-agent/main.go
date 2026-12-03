package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/deployagent"
	"github.com/sifatulrabbi/myrunner/internal/deployagent/dockercompose"
	"github.com/sifatulrabbi/myrunner/internal/deployagent/githubdeployments"
	"github.com/sifatulrabbi/myrunner/internal/githubapp"
)

func main() {
	configPath := flag.String("config", "deploy-agent.yaml", "path to the Deploy agent YAML config")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(*configPath, log); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("deploy agent stopped", "err", err)
		os.Exit(1)
	}
}

func run(configPath string, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := deployagent.LoadConfig(configPath)
	if err != nil {
		return err
	}
	key, err := githubapp.PrivateKeyFromKeychain(ctx, cfg.GitHub.KeychainService, cfg.GitHub.AppID)
	if err != nil {
		return err
	}
	github := githubdeployments.New(cfg.GitHub.APIURL, githubapp.App{ID: cfg.GitHub.AppID, PrivateKey: key}, cfg.GitHub.InstallationID, &http.Client{Timeout: 30 * time.Second}, time.Now)
	agent := deployagent.New(cfg.Apps, github, dockercompose.New(cfg.StateDir), deployagent.SystemClock{}, log)
	log.Info("deploy agent started", "apps", len(cfg.Apps), "config", configPath)
	if err := agent.Run(ctx); err != nil {
		return fmt.Errorf("run: %w", err)
	}
	return nil
}
