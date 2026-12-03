package myrunner

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	GitHub    GitHubConfig     `yaml:"github"`
	ScaleSets []ScaleSetConfig `yaml:"scale_sets"`
	VM        VMConfig         `yaml:"vm"`
	Egress    EgressConfig     `yaml:"egress"`
	Disk      DiskConfig       `yaml:"disk"`
	StateDir  string           `yaml:"state_dir"`
	LogLevel  string           `yaml:"log_level"`
}

func (c Config) VMStateDir() string {
	return filepath.Join(c.StateDir, "vm")
}

func (c Config) EgressDir() string {
	return filepath.Join(c.StateDir, "egress")
}

func (c Config) SlogLevel() slog.Level {
	var level slog.Level
	level.UnmarshalText([]byte(c.LogLevel))
	return level
}

type GitHubConfig struct {
	AppID           string `yaml:"app_id"`
	KeychainService string `yaml:"keychain_service"`
}

type ScaleSetConfig struct {
	Name             string `yaml:"name"`
	URL              string `yaml:"url"`
	InstallationID   int64  `yaml:"installation_id"`
	RunnerGroup      string `yaml:"runner_group"`
	Docker           bool   `yaml:"docker"`
	PrivateReposOnly bool   `yaml:"private_repos_only"`
}

func (s ScaleSetConfig) isOrg() bool {
	u, err := url.Parse(s.URL)
	return err == nil && len(pathSegments(u)) == 1
}

type VMConfig struct {
	Image     string `yaml:"image"`
	CPUs      int    `yaml:"cpus"`
	Memory    string `yaml:"memory"`
	MemoryMiB int    `yaml:"-"`
}

type DiskConfig struct {
	MinFree      string        `yaml:"min_free"`
	CheckEvery   time.Duration `yaml:"check_every"`
	MinFreeBytes int64         `yaml:"-"`
}

type EgressConfig struct {
	Listen      string   `yaml:"listen"`
	Smokescreen string   `yaml:"smokescreen"`
	Allowlist   []string `yaml:"allowlist"`
}

func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	cfg := Config{
		GitHub:   GitHubConfig{KeychainService: "myrunner-github-app"},
		VM:       VMConfig{Image: "myrunner-base:dev", CPUs: 1, Memory: "2G"},
		Egress:   EgressConfig{Listen: "127.0.0.1:4750"},
		Disk:     DiskConfig{MinFree: "30G", CheckEvery: time.Second},
		LogLevel: "info",
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := validate(&cfg); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

var (
	scaleSetName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	allowedHost  = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}$`)
	memorySize   = regexp.MustCompile(`^([1-9][0-9]*)([MmGg])$`)
	minDiskCheck = 100 * time.Millisecond
)

func validate(cfg *Config) error {
	var errs []error
	fail := func(field, msg string) { errs = append(errs, fmt.Errorf("%s: %s", field, msg)) }

	if cfg.GitHub.AppID == "" {
		fail("github.app_id", "required")
	}
	if cfg.GitHub.KeychainService == "" {
		fail("github.keychain_service", "required")
	}

	if len(cfg.ScaleSets) == 0 {
		fail("scale_sets", "at least one scale set is required")
	}
	names := map[string]bool{}
	for i := range cfg.ScaleSets {
		s := &cfg.ScaleSets[i]
		field := func(name string) string { return fmt.Sprintf("scale_sets[%d].%s", i, name) }
		if !scaleSetName.MatchString(s.Name) {
			fail(field("name"), "must be 1 to 40 lowercase letters, digits and '-', starting with a letter or digit")
		} else if names[s.Name] {
			fail(field("name"), fmt.Sprintf("%q is used by another scale set", s.Name))
		}
		names[s.Name] = true
		if !validScaleSetURL(s.URL) {
			fail(field("url"), "must be https://github.com/<org> or https://github.com/<owner>/<repo>")
		}
		if s.InstallationID <= 0 {
			fail(field("installation_id"), "required")
		}
		if s.RunnerGroup != "" && !s.isOrg() {
			fail(field("runner_group"), "only org scale sets have a runner group")
		}
	}

	if cfg.VM.Image == "" {
		fail("vm.image", "required")
	}
	if cfg.VM.CPUs < 1 {
		fail("vm.cpus", "must be at least 1")
	}
	if mib, ok := parseMiB(cfg.VM.Memory); ok {
		cfg.VM.MemoryMiB = mib
	} else {
		fail("vm.memory", "must be a size like 2G or 2048M")
	}

	if host, port, err := net.SplitHostPort(cfg.Egress.Listen); err != nil || port == "" || !isLoopback(host) {
		fail("egress.listen", "must be a loopback host:port, e.g. 127.0.0.1:4750")
	}
	if !filepath.IsAbs(cfg.Egress.Smokescreen) {
		fail("egress.smokescreen", "must be an absolute path to the smokescreen binary")
	}
	if len(cfg.Egress.Allowlist) == 0 {
		fail("egress.allowlist", "at least one host is required")
	}
	for i, host := range cfg.Egress.Allowlist {
		if !allowedHost.MatchString(host) {
			fail(fmt.Sprintf("egress.allowlist[%d]", i), fmt.Sprintf("%q must be a lowercase host name, optionally starting with *.", host))
		}
	}

	if mib, ok := parseMiB(cfg.Disk.MinFree); ok {
		cfg.Disk.MinFreeBytes = int64(mib) << 20
	} else {
		fail("disk.min_free", "must be a size like 30G or 512M")
	}
	if cfg.Disk.CheckEvery < minDiskCheck {
		fail("disk.check_every", "must be a duration of at least "+minDiskCheck.String()+", e.g. 1s")
	}

	if !filepath.IsAbs(cfg.StateDir) {
		fail("state_dir", "must be an absolute path")
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		fail("log_level", "must be debug, info, warn or error")
	}
	return errors.Join(errs...)
}

func validScaleSetURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	n := len(pathSegments(u))
	return n == 1 || n == 2
}

func pathSegments(u *url.URL) []string {
	var segments []string
	for _, s := range strings.Split(strings.Trim(u.Path, "/"), "/") {
		if s == "" {
			return nil
		}
		segments = append(segments, s)
	}
	return segments
}

func parseMiB(raw string) (int, bool) {
	m := memorySize.FindStringSubmatch(raw)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	if strings.EqualFold(m[2], "G") {
		n *= 1024
	}
	return n, true
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
