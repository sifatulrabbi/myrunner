package deployagent_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/deployagent"
)

func TestExampleConfigLoads(t *testing.T) {
	cfg, err := deployagent.LoadConfig("../../deploy-agent.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GitHub.AppID == "" || cfg.GitHub.InstallationID == 0 || cfg.GitHub.KeychainService != "myrunner-deploy-agent" {
		t.Fatalf("github %+v", cfg.GitHub)
	}
	app := cfg.Apps[0]
	if app.Repo == "" || app.ImageRepository == "" || app.Environment == "" || app.ComposeDir == "" || app.Service == "" || app.EnvFile == "" || app.HealthCheck.URL == "" {
		t.Fatalf("app %+v", app)
	}
}

func TestConfigDefaults(t *testing.T) {
	cfg := loadYAML(t, validConfig)
	if cfg.GitHub.APIURL != "https://api.github.com" {
		t.Errorf("api_url %q", cfg.GitHub.APIURL)
	}
	app := cfg.Apps[0]
	if app.PollInterval != 30*time.Second || app.HealthCheck.Timeout != 60*time.Second || app.HealthCheck.Interval != 2*time.Second || app.DeployTimeout != 10*time.Minute {
		t.Errorf("defaults %+v", app)
	}
	if app.Name != "hello" {
		t.Errorf("name %q", app.Name)
	}
}

func TestConfigErrorsNameTheBadField(t *testing.T) {
	cases := map[string]struct{ from, to, field string }{
		"missing app id":       {"app_id: \"123\"", "", "github.app_id"},
		"missing installation": {"installation_id: 456", "", "github.installation_id"},
		"repo not owner/name":  {"repo: sifatulrabbi/hello", "repo: hello", "apps[0].repo"},
		"relative compose dir": {"compose_dir: /srv/hello", "compose_dir: srv/hello", "apps[0].compose_dir"},
		"missing service":      {"service: web", "", "apps[0].service"},
		"relative env file":    {"env_file: /srv/hello/.env", "env_file: .env", "apps[0].env_file"},
		"bad health url":       {"url: http://127.0.0.1:8080/healthz", "url: 127.0.0.1", "apps[0].health_check.url"},
		"missing environment":  {"environment: production", "", "apps[0].environment"},
		"relative state dir":   {"state_dir: /var/lib/deploy-agent", "state_dir: state", "state_dir"},
		"missing image repo":   {"image_repository: ghcr.io/sifatulrabbi/hello", "", "apps[0].image_repository"},
		"image repo with tag":  {"image_repository: ghcr.io/sifatulrabbi/hello", "image_repository: ghcr.io/sifatulrabbi/hello:1", "apps[0].image_repository"},
		"plain http api":       {"keychain_service: myrunner-deploy-agent", "keychain_service: myrunner-deploy-agent\n  api_url: http://github.example.com/api/v3", "github.api_url"},
		"name with a path":     {"  - repo: sifatulrabbi/hello", "  - name: ../hello\n    repo: sifatulrabbi/hello", "apps[0].name"},
		"service with a flag":  {"service: web", "service: --web", "apps[0].service"},
		"unknown field":        {"service: web", "service: web\n    servce: web", "servce"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := load(t, strings.Replace(validConfig, c.from, c.to, 1))
			if err == nil || !strings.Contains(err.Error(), c.field) {
				t.Fatalf("err %v, want it to name %s", err, c.field)
			}
		})
	}
}

func TestConfigAllowsPlainHTTPAPIOnlyOnLoopback(t *testing.T) {
	for _, api := range []string{"http://127.0.0.1:8080", "http://localhost:8080/api/v3", "http://[::1]:8080"} {
		t.Run(api, func(t *testing.T) {
			loadYAML(t, strings.Replace(validConfig, "keychain_service: myrunner-deploy-agent", "keychain_service: myrunner-deploy-agent\n  api_url: "+api, 1))
		})
	}
}

func TestConfigRejectsNoApps(t *testing.T) {
	_, err := load(t, validConfig[:strings.Index(validConfig, "apps:")]+"apps: []\n")
	if err == nil || !strings.Contains(err.Error(), "apps") {
		t.Fatalf("err %v", err)
	}
}

const validConfig = `github:
  app_id: "123"
  installation_id: 456
  keychain_service: myrunner-deploy-agent
state_dir: /var/lib/deploy-agent
apps:
  - repo: sifatulrabbi/hello
    image_repository: ghcr.io/sifatulrabbi/hello
    environment: production
    compose_dir: /srv/hello
    service: web
    env_file: /srv/hello/.env
    health_check:
      url: http://127.0.0.1:8080/healthz
`

func load(t *testing.T, yaml string) (deployagent.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "deploy-agent.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return deployagent.LoadConfig(path)
}

func loadYAML(t *testing.T, yaml string) deployagent.Config {
	t.Helper()
	cfg, err := load(t, yaml)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
