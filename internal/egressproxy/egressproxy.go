package egressproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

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
	return yaml.Marshal(smokescreenConfig{IP: host, Port: uint16(port), ACLFile: aclPath, AllowMissingRole: true, DenyRanges: nonPublicRanges})
}

type Config struct {
	Smokescreen string
	Listen      string
	Dir         string
	Allowlist   []string
	Logs        io.Writer
	Refused     func(source, destination, reason string)
}

type Proxy struct {
	cmd     *exec.Cmd
	exited  chan struct{}
	exitErr error
}

const readyTimeout = 10 * time.Second

func Start(ctx context.Context, cfg Config) (*Proxy, error) {
	if conn, err := net.DialTimeout("tcp", cfg.Listen, time.Second); err == nil {
		conn.Close()
		return nil, fmt.Errorf("%s is already in use; is another smokescreen or myrunner running?", cfg.Listen)
	}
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
	cmd := exec.Command(cfg.Smokescreen, "--config-file", configPath)
	decisions := &decisionLog{logs: cfg.Logs, refused: cfg.Refused}
	cmd.Stdout = decisions
	cmd.Stderr = decisions
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start smokescreen: %w", err)
	}
	p := &Proxy{cmd: cmd, exited: make(chan struct{})}
	go func() {
		p.exitErr = cmd.Wait()
		decisions.flush()
		close(p.exited)
	}()
	if err := p.waitUntilListening(ctx, cfg.Listen); err != nil {
		p.Stop()
		return nil, err
	}
	return p, nil
}

func (p *Proxy) waitUntilListening(ctx context.Context, addr string) error {
	deadline := time.After(readyTimeout)
	for {
		if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			conn.Close()
			return nil
		}
		select {
		case <-p.exited:
			return fmt.Errorf("smokescreen exited before listening on %s: %v", addr, p.exitErr)
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("smokescreen did not listen on %s within %s", addr, readyTimeout)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (p *Proxy) Exited() <-chan struct{} {
	return p.exited
}

func (p *Proxy) ExitErr() error {
	<-p.exited
	return p.exitErr
}

func (p *Proxy) Stop() error {
	if err := p.cmd.Process.Signal(os.Interrupt); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	select {
	case <-p.exited:
	case <-time.After(5 * time.Second):
		p.cmd.Process.Kill()
		<-p.exited
	}
	return nil
}
