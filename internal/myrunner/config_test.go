package myrunner_test

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/myrunner"
)

const validConfig = `
github:
  app_id: "6045321"
scale_sets:
  - name: myrunner-canary
    url: https://github.com/sifatulrabbi/myrunner-canary
    installation_id: 188713100
  - name: dahuki-labs
    url: https://github.com/dahuki-labs
    installation_id: 188713248
    runner_group: Default
egress:
  smokescreen: /opt/bin/smokescreen
  allowlist: [github.com, "*.actions.githubusercontent.com"]
state_dir: /var/myrunner
`

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "myrunner.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfigFillsDefaults(t *testing.T) {
	cfg, err := myrunner.LoadConfig(writeConfig(t, validConfig))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GitHub.KeychainService != "myrunner-github-app" {
		t.Errorf("keychain_service %q", cfg.GitHub.KeychainService)
	}
	if cfg.VM.CPUs != 1 || cfg.VM.MemoryMiB != 2048 || cfg.VM.Image != "myrunner-base:dev" {
		t.Errorf("vm %+v", cfg.VM)
	}
	if cfg.Egress.Listen != "127.0.0.1:4750" {
		t.Errorf("egress.listen %q", cfg.Egress.Listen)
	}
	if cfg.ScaleSets[0].Docker {
		t.Error("docker must default to off")
	}
	if cfg.ScaleSets[0].PrivateReposOnly {
		t.Error("private_repos_only must default to off")
	}
	if cfg.SlogLevel() != slog.LevelInfo {
		t.Errorf("log_level %v", cfg.LogLevel)
	}
	if cfg.Disk.MinFreeBytes != 30<<30 || cfg.Disk.CheckEvery != time.Second {
		t.Errorf("disk %+v, want a 30 GiB floor checked every second", cfg.Disk)
	}
}

func TestLoadConfigParsesTheDiskFloor(t *testing.T) {
	cfg, err := myrunner.LoadConfig(writeConfig(t, validConfig+"disk:\n  min_free: 512M\n  check_every: 5s\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Disk.MinFreeBytes != 512<<20 || cfg.Disk.CheckEvery != 5*time.Second {
		t.Errorf("disk %+v, want 512 MiB checked every 5s", cfg.Disk)
	}
}

func TestLoadConfigParsesMemoryUnits(t *testing.T) {
	for memory, mib := range map[string]int{"2G": 2048, "1536M": 1536, "4g": 4096} {
		cfg, err := myrunner.LoadConfig(writeConfig(t, validConfig+"vm:\n  memory: "+memory+"\n"))
		if err != nil {
			t.Fatalf("%s: %v", memory, err)
		}
		if cfg.VM.MemoryMiB != mib {
			t.Errorf("%s parsed as %d MiB, want %d", memory, cfg.VM.MemoryMiB, mib)
		}
	}
}

func TestLoadConfigReadsPrivateReposOnlyPerScaleSet(t *testing.T) {
	body := strings.Replace(validConfig, "installation_id: 188713248", "installation_id: 188713248\n    private_repos_only: true", 1)
	cfg, err := myrunner.LoadConfig(writeConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ScaleSets[0].PrivateReposOnly || !cfg.ScaleSets[1].PrivateReposOnly {
		t.Errorf("private_repos_only %v, %v; want only the second scale set", cfg.ScaleSets[0].PrivateReposOnly, cfg.ScaleSets[1].PrivateReposOnly)
	}
}

func TestLoadConfigNamesTheBadField(t *testing.T) {
	for _, tc := range []struct {
		name, edit, field string
	}{
		{"missing app id", `app_id: "6045321"=>app_id: ""`, "github.app_id"},
		{"scale set name with spaces", "name: myrunner-canary=>name: my canary", "scale_sets[0].name"},
		{"duplicate names", "name: dahuki-labs=>name: myrunner-canary", "scale_sets[1].name"},
		{"url outside github.com", "url: https://github.com/sifatulrabbi/myrunner-canary=>url: https://example.com/a/b", "scale_sets[0].url"},
		{"url too deep", "url: https://github.com/sifatulrabbi/myrunner-canary=>url: https://github.com/a/b/c", "scale_sets[0].url"},
		{"missing installation", "installation_id: 188713100=>installation_id: 0", "scale_sets[0].installation_id"},
		{"runner group on a repo", "installation_id: 188713100=>installation_id: 188713100\n    runner_group: Default", "scale_sets[0].runner_group"},
		{"zero cpus", "state_dir:=>vm:\n  cpus: 0\nstate_dir:", "vm.cpus"},
		{"bad memory", "state_dir:=>vm:\n  memory: lots\nstate_dir:", "vm.memory"},
		{"proxy on all interfaces", "egress:=>egress:\n  listen: 0.0.0.0:4750", "egress.listen"},
		{"relative smokescreen", "smokescreen: /opt/bin/smokescreen=>smokescreen: smokescreen", "egress.smokescreen"},
		{"empty allowlist", `allowlist: [github.com, "*.actions.githubusercontent.com"]=>allowlist: []`, "egress.allowlist"},
		{"allowlist url", `allowlist: [github.com, "*.actions.githubusercontent.com"]=>allowlist: ["https://github.com"]`, "egress.allowlist[0]"},
		{"relative state dir", "state_dir: /var/myrunner=>state_dir: state", "state_dir"},
		{"bad disk floor", "state_dir:=>disk:\n  min_free: 0G\nstate_dir:", "disk.min_free"},
		{"disk checked too often", "state_dir:=>disk:\n  check_every: 10ms\nstate_dir:", "disk.check_every"},
		{"bad log level", "state_dir:=>log_level: loud\nstate_dir:", "log_level"},
		{"unknown field", "state_dir:=>max_runners: 3\nstate_dir:", "max_runners"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			from, to, _ := strings.Cut(tc.edit, "=>")
			if !strings.Contains(validConfig, from) {
				t.Fatalf("edit %q does not apply", from)
			}
			_, err := myrunner.LoadConfig(writeConfig(t, strings.Replace(validConfig, from, to, 1)))
			if err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("err %v, want it to name %s", err, tc.field)
			}
		})
	}
}

func TestLoadConfigRequiresAScaleSet(t *testing.T) {
	_, err := myrunner.LoadConfig(writeConfig(t, `
github:
  app_id: "6045321"
egress:
  smokescreen: /opt/bin/smokescreen
  allowlist: [github.com]
state_dir: /var/myrunner
`))
	if err == nil || !strings.Contains(err.Error(), "scale_sets") {
		t.Fatalf("err %v", err)
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	if _, err := myrunner.LoadConfig("../../myrunner.example.yaml"); err != nil {
		t.Fatal(err)
	}
}
