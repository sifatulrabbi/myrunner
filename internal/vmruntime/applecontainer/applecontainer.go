package applecontainer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/vmruntime"
)

const (
	labelValue          = "ephemeral-runner"
	egressSocketInVM    = "/run/myrunner/egress.sock"
	readyMarkerInVM     = "/run/myrunner/ready"
	readyPollInterval   = 200 * time.Millisecond
	stopGracePeriodSecs = "2"
)

type Config struct {
	Image    string
	StateDir string
	CLI      string
}

type Runtime struct {
	image    string
	stateDir string
	cli      string

	mu     sync.Mutex
	relays map[string]*egressRelay
}

func New(cfg Config) *Runtime {
	cli := cfg.CLI
	if cli == "" {
		cli = "container"
	}
	return &Runtime{
		image:    cfg.Image,
		stateDir: cfg.StateDir,
		cli:      cli,
		relays:   map[string]*egressRelay{},
	}
}

var _ vmruntime.Runtime = (*Runtime)(nil)

func (r *Runtime) Create(ctx context.Context, spec vmruntime.Spec) (vmruntime.VM, error) {
	vm := vmruntime.VM{Name: spec.Name}
	args := []string{
		"run", "--detach",
		"--name", spec.Name,
		"--label", vmruntime.LeftoverLabel + "=" + labelValue,
		"--network", "none",
		"--cpus", strconv.Itoa(spec.CPUs),
		"--kernel-arg", "nr_cpus=" + strconv.Itoa(spec.CPUs),
		"--memory", strconv.Itoa(spec.MemoryMiB) + "M",
		"--env", "MYRUNNER_DOCKER=" + dockerSetting(spec.Docker),
	}
	if spec.Docker {
		args = append(args, "--cap-add", "ALL")
	}
	if spec.HostEgressAddr != "" {
		socket, err := r.startRelay(spec.Name, spec.HostEgressAddr)
		if err != nil {
			return vm, err
		}
		args = append(args, "--volume", socket+":"+egressSocketInVM)
	}
	args = append(args, r.image)

	if _, err := r.cliOutput(ctx, args...); err != nil {
		r.stopRelay(spec.Name)
		return vm, err
	}
	if err := r.waitUntilReady(ctx, vm); err != nil {
		return vm, err
	}
	return vm, nil
}

func (r *Runtime) Run(ctx context.Context, vm vmruntime.VM, argv ...string) (vmruntime.Result, error) {
	cmd := exec.CommandContext(ctx, r.cli, append([]string{"exec", vm.Name}, argv...)...)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return vmruntime.Result{ExitCode: exitErr.ExitCode(), Output: string(out)}, nil
	}
	if err != nil {
		return vmruntime.Result{}, fmt.Errorf("exec in %s: %w", vm.Name, err)
	}
	return vmruntime.Result{Output: string(out)}, nil
}

func (r *Runtime) Destroy(ctx context.Context, vm vmruntime.VM) error {
	defer r.stopRelay(vm.Name)
	if !r.exists(ctx, vm) {
		return nil
	}
	_, stopErr := r.cliOutput(ctx, "stop", "--time", stopGracePeriodSecs, vm.Name)
	_, deleteErr := r.cliOutput(ctx, "delete", "--force", vm.Name)
	if r.exists(ctx, vm) {
		return errors.Join(stopErr, deleteErr)
	}
	return nil
}

func (r *Runtime) Leftovers(ctx context.Context) ([]vmruntime.VM, error) {
	out, err := r.cliOutput(ctx, "list", "--all", "--format", "json")
	if err != nil {
		return nil, err
	}
	return parseLeftovers(out)
}

func (r *Runtime) Prune(ctx context.Context) error {
	if _, err := r.cliOutput(ctx, "prune"); err != nil {
		return err
	}
	_, err := r.cliOutput(ctx, "image", "prune")
	return err
}

func (r *Runtime) DiskUsageBytes(ctx context.Context) (int64, error) {
	out, err := r.cliOutput(ctx, "system", "status", "--format", "json")
	if err != nil {
		return 0, err
	}
	var status struct {
		Paths struct {
			AppRoot string `json:"appRoot"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(out, &status); err != nil {
		return 0, fmt.Errorf("parse container system status: %w", err)
	}
	appRoot := status.Paths.AppRoot
	if appRoot == "" {
		return 0, errors.New("container system status reported no appRoot")
	}
	du, err := exec.CommandContext(ctx, "du", "-sk", appRoot).Output()
	if err != nil {
		return 0, fmt.Errorf("du %s: %w", appRoot, err)
	}
	kib, err := strconv.ParseInt(strings.Fields(string(du))[0], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse du output %q: %w", du, err)
	}
	return kib * 1024, nil
}

func parseLeftovers(listJSON []byte) ([]vmruntime.VM, error) {
	var containers []struct {
		Configuration struct {
			ID     string            `json:"id"`
			Labels map[string]string `json:"labels"`
		} `json:"configuration"`
	}
	if err := json.Unmarshal(listJSON, &containers); err != nil {
		return nil, fmt.Errorf("parse container list: %w", err)
	}
	var leftovers []vmruntime.VM
	for _, c := range containers {
		if _, ok := c.Configuration.Labels[vmruntime.LeftoverLabel]; ok {
			leftovers = append(leftovers, vmruntime.VM{Name: c.Configuration.ID})
		}
	}
	return leftovers, nil
}

func (r *Runtime) waitUntilReady(ctx context.Context, vm vmruntime.VM) error {
	for {
		res, err := r.Run(ctx, vm, "test", "-e", readyMarkerInVM)
		if err == nil && res.ExitCode == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s never became ready: %w", vm.Name, ctx.Err())
		case <-time.After(readyPollInterval):
		}
	}
}

func (r *Runtime) exists(ctx context.Context, vm vmruntime.VM) bool {
	_, err := r.cliOutput(ctx, "inspect", vm.Name)
	return err == nil
}

func (r *Runtime) startRelay(name, hostAddr string) (string, error) {
	dir := filepath.Join(r.stateDir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	socket := filepath.Join(dir, "egress.sock")
	relay, err := startEgressRelay(socket, hostAddr)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	r.relays[name] = relay
	r.mu.Unlock()
	return socket, nil
}

func (r *Runtime) stopRelay(name string) {
	r.mu.Lock()
	relay := r.relays[name]
	delete(r.relays, name)
	r.mu.Unlock()
	if relay != nil {
		relay.Close()
	}
	os.RemoveAll(filepath.Join(r.stateDir, name))
}

func (r *Runtime) cliOutput(ctx context.Context, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, r.cli, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", r.cli, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func dockerSetting(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}
