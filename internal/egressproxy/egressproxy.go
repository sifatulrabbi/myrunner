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

type Config struct {
	Smokescreen string
	Listen      string
	ACLPath     string
	Allowlist   []string
	Logs        io.Writer
}

type Proxy struct {
	cmd     *exec.Cmd
	exited  chan struct{}
	exitErr error
}

const readyTimeout = 10 * time.Second

func Start(ctx context.Context, cfg Config) (*Proxy, error) {
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return nil, err
	}
	if conn, err := net.DialTimeout("tcp", cfg.Listen, time.Second); err == nil {
		conn.Close()
		return nil, fmt.Errorf("%s is already in use; is another smokescreen or myrunner running?", cfg.Listen)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.ACLPath), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(cfg.ACLPath, ACL(cfg.Allowlist), 0o600); err != nil {
		return nil, err
	}
	cmd := exec.Command(cfg.Smokescreen,
		"--listen-ip", host,
		"--listen-port", port,
		"--egress-acl-file", cfg.ACLPath,
	)
	cmd.Stdout = cfg.Logs
	cmd.Stderr = cfg.Logs
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start smokescreen: %w", err)
	}
	p := &Proxy{cmd: cmd, exited: make(chan struct{})}
	go func() {
		p.exitErr = cmd.Wait()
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
