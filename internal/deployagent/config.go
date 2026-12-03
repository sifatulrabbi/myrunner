package deployagent

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type GitHubConfig struct {
	AppID           string `yaml:"app_id"`
	InstallationID  int64  `yaml:"installation_id"`
	KeychainService string `yaml:"keychain_service"`
	APIURL          string `yaml:"api_url"`
}

type Config struct {
	GitHub   GitHubConfig `yaml:"github"`
	StateDir string       `yaml:"state_dir"`
	Apps     []App        `yaml:"apps"`
}

func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if cfg.GitHub.APIURL == "" {
		cfg.GitHub.APIURL = "https://api.github.com"
	}
	if cfg.GitHub.KeychainService == "" {
		cfg.GitHub.KeychainService = "myrunner-deploy-agent"
	}
	for i := range cfg.Apps {
		app := &cfg.Apps[i]
		if app.Name == "" {
			app.Name = app.Repo[strings.LastIndex(app.Repo, "/")+1:]
		}
		app.PollInterval = orDefault(app.PollInterval, 30*time.Second)
		app.DeployTimeout = orDefault(app.DeployTimeout, 10*time.Minute)
		app.HealthCheck.Timeout = orDefault(app.HealthCheck.Timeout, 60*time.Second)
		app.HealthCheck.Interval = orDefault(app.HealthCheck.Interval, 2*time.Second)
	}
	if err := validate(cfg); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func validate(cfg Config) error {
	var errs []error
	fail := func(field, msg string) { errs = append(errs, fmt.Errorf("%s: %s", field, msg)) }
	if cfg.GitHub.AppID == "" {
		fail("github.app_id", "required")
	}
	if cfg.GitHub.InstallationID <= 0 {
		fail("github.installation_id", "required")
	}
	if !secureAPIURL(cfg.GitHub.APIURL) {
		fail("github.api_url", "must be an https URL (http only for localhost)")
	}
	if !filepath.IsAbs(cfg.StateDir) {
		fail("state_dir", "must be an absolute path")
	}
	if len(cfg.Apps) == 0 {
		fail("apps", "at least one app is required")
	}
	names := map[string]bool{}
	for i, app := range cfg.Apps {
		field := func(name string) string { return fmt.Sprintf("apps[%d].%s", i, name) }
		if owner, name, ok := strings.Cut(app.Repo, "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
			fail(field("repo"), "must be owner/name")
		}
		if !validRepository(app.ImageRepository) {
			fail(field("image_repository"), "must be an image repository without tag or digest, e.g. ghcr.io/owner/app")
		}
		if app.Environment == "" {
			fail(field("environment"), "required")
		}
		if !filepath.IsAbs(app.ComposeDir) {
			fail(field("compose_dir"), "must be an absolute path")
		}
		if !composeName.MatchString(app.Service) {
			fail(field("service"), "must match "+composeName.String())
		}
		if !filepath.IsAbs(app.EnvFile) {
			fail(field("env_file"), "must be an absolute path")
		}
		if u, err := url.Parse(app.HealthCheck.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			fail(field("health_check.url"), "must be an http(s) URL")
		}
		if !composeName.MatchString(app.Name) {
			fail(field("name"), "must match "+composeName.String())
		}
		if names[app.Name] {
			fail(field("name"), fmt.Sprintf("%q is used by another app", app.Name))
		}
		names[app.Name] = true
	}
	return errors.Join(errs...)
}

var composeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func secureAPIURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	if u.Hostname() == "localhost" {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback()
}

func orDefault(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}
	return d
}
