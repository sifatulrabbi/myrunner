package egressproxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/stripe/smokescreen/v2/pkg/smokescreen"
	"gopkg.in/yaml.v3"
)

type acl struct {
	Version  string     `yaml:"version"`
	Services []struct{} `yaml:"services"`
	Default  policy     `yaml:"default"`
}

type policy struct {
	Project string      `yaml:"project"`
	Action  string      `yaml:"action"`
	Allow   []allowRule `yaml:"allow"`
}

type allowRule struct {
	Domains []string `yaml:"domains"`
}

func ACL(allowlist []string) []byte {
	out, _ := yaml.Marshal(acl{
		Version:  "v2",
		Services: []struct{}{},
		Default:  policy{Project: "myrunner", Action: "enforce", Allow: []allowRule{{Domains: allowlist}}},
	})
	return out
}

type smokescreenConfig struct {
	IP               string   `yaml:"ip"`
	Port             uint16   `yaml:"port"`
	ACLFile          string   `yaml:"acl_file"`
	AllowMissingRole bool     `yaml:"allow_missing_role"`
	DenyRanges       []string `yaml:"deny_ranges"`
	ExitTimeout      string   `yaml:"exit_timeout"`
}

var nonPublicRanges = []string{
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"::/128",
	"::1/128",
	"64:ff9b::/96",
	"64:ff9b:1::/48",
	"2001::/32",
	"2002::/16",
	"fc00::/7",
	"fec0::/10",
	"fe80::/10",
	"ff00::/8",
}

func SmokescreenConfig(listen, aclPath string) ([]byte, error) {
	host, rawPort, err := net.SplitHostPort(listen)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(rawPort, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("port %q: %w", rawPort, err)
	}
	return yaml.Marshal(smokescreenConfig{IP: host, Port: uint16(port), ACLFile: aclPath, AllowMissingRole: true, DenyRanges: nonPublicRanges, ExitTimeout: exitTimeout})
}

type Config struct {
	Listen    string
	Dir       string
	Allowlist []string
	Logs      io.Writer
	Refused   func(source, destination, reason string)
}

type Proxy struct {
	quit   chan interface{}
	exited chan struct{}
	once   sync.Once
}

const (
	stopTimeout = 15 * time.Second
	exitTimeout = "5s"
)

func Start(ctx context.Context, cfg Config) (*Proxy, error) {
	aclPath := filepath.Join(cfg.Dir, "acl.yaml")
	configPath := filepath.Join(cfg.Dir, "smokescreen.yaml")
	config, err := SmokescreenConfig(cfg.Listen, aclPath)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(aclPath, ACL(cfg.Allowlist), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(configPath, config, 0o600); err != nil {
		return nil, err
	}
	logger := slog.New(decisionHandler{next: slog.NewJSONHandler(cfg.Logs, nil), refused: cfg.Refused})
	sc, err := smokescreen.LoadConfigWithLogger(configPath, logger)
	if err != nil {
		return nil, fmt.Errorf("smokescreen config: %w", err)
	}
	if err := sc.Validate(); err != nil {
		return nil, fmt.Errorf("smokescreen config: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("%s is already in use; is another myrunner running? %w", cfg.Listen, err)
	}
	sc.Listener = listener
	p := &Proxy{quit: make(chan interface{}), exited: make(chan struct{})}
	go func() {
		defer close(p.exited)
		smokescreen.StartWithConfig(sc, p.quit)
	}()
	return p, nil
}

func (p *Proxy) Exited() <-chan struct{} {
	return p.exited
}

func (p *Proxy) Stop() error {
	p.once.Do(func() { close(p.quit) })
	select {
	case <-p.exited:
		return nil
	case <-time.After(stopTimeout):
		return fmt.Errorf("egress proxy did not stop within %s", stopTimeout)
	}
}
