package applecontainer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/vmruntime"
)

const (
	labelValue          = "ephemeral-runner"
	egressSocketInVM    = "/run/myrunner/egress.sock"
	readyMarkerInVM     = "/run/myrunner/ready"
	readyPollInterval   = 200 * time.Millisecond
	stopGracePeriodSecs = "2"
	teardownTimeout     = 2 * time.Minute
	maxUnixSocketPath   = 103
)

var safeVMName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

type Config struct {
	Image    string
	StateDir string
	CLI      string
	Logger   *slog.Logger
}

type Runtime struct {
	image    string
	stateDir string
	cli      string
	logger   *slog.Logger

	mu     sync.Mutex
	relays map[string]*egressRelay
}

func New(cfg Config) *Runtime {
	cli := cfg.CLI
	if cli == "" {
		cli = "container"
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Runtime{
		image:    cfg.Image,
		stateDir: cfg.StateDir,
		cli:      cli,
		logger:   logger,
		relays:   map[string]*egressRelay{},
	}
}

var _ vmruntime.Runtime = (*Runtime)(nil)

func (r *Runtime) CheckVMName(name string) error {
	if !safeVMName.MatchString(name) {
		return fmt.Errorf("VM name %q must start with a letter or digit and contain only letters, digits, '.', '_' and '-'", name)
	}
	if socket := r.egressSocketPath(name); len(socket) > maxUnixSocketPath {
		return fmt.Errorf("VM name %q makes the egress socket path %s %d bytes, over the %d-byte unix socket limit", name, socket, len(socket), maxUnixSocketPath)
	}
	return nil
}

func (r *Runtime) Create(ctx context.Context, spec vmruntime.Spec) (vmruntime.VM, error) {
	if err := r.CheckVMName(spec.Name); err != nil {
		return vmruntime.VM{}, err
	}
	socket := r.egressSocketPath(spec.Name)
	if r.hasRelay(spec.Name) {
		return vmruntime.VM{}, fmt.Errorf("VM %s already exists", spec.Name)
	}
	exists, err := r.exists(ctx, spec.Name)
	if err != nil {
		return vmruntime.VM{}, err
	}
	if exists {
		return vmruntime.VM{}, fmt.Errorf("VM %s already exists", spec.Name)
	}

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
	if spec.DialEgress != nil {
		if err := r.startRelay(spec.Name, socket, spec.DialEgress); err != nil {
			return vmruntime.VM{}, err
		}
		args = append(args, "--volume", socket+":"+egressSocketInVM)
	}
	args = append(args, r.image)

	if _, err := r.cliOutput(ctx, args...); err != nil {
		return r.abandon(ctx, vm, err)
	}
	if err := r.waitUntilReady(ctx, vm); err != nil {
		return r.abandon(ctx, vm, err)
	}
	return vm, nil
}

func (r *Runtime) Run(ctx context.Context, vm vmruntime.VM, stdin io.Reader, argv ...string) (vmruntime.Result, error) {
	args := []string{"exec"}
	if stdin != nil {
		args = append(args, "--interactive")
	}
	cmd := exec.CommandContext(ctx, r.cli, append(append(args, vm.Name), argv...)...)
	cmd.Stdin = stdin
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
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownTimeout)
	defer cancel()

	exists, err := r.exists(ctx, vm.Name)
	if err != nil {
		return fmt.Errorf("destroy %s: %w", vm.Name, err)
	}
	if exists {
		_, stopErr := r.cliOutput(ctx, "stop", "--time", stopGracePeriodSecs, vm.Name)
		_, deleteErr := r.cliOutput(ctx, "delete", "--force", vm.Name)
		exists, err = r.exists(ctx, vm.Name)
		if err != nil {
			return fmt.Errorf("destroy %s: %w", vm.Name, errors.Join(stopErr, deleteErr, err))
		}
		if exists {
			return fmt.Errorf("destroy %s: VM still exists: %w", vm.Name, errors.Join(stopErr, deleteErr))
		}
	}
	r.stopRelay(vm.Name)
	return nil
}

func (r *Runtime) Leftovers(ctx context.Context) ([]vmruntime.VM, error) {
	runners, err := r.ephemeralRunners(ctx)
	if err != nil {
		return nil, err
	}
	leftovers := make([]vmruntime.VM, 0, len(runners))
	for _, runner := range runners {
		leftovers = append(leftovers, vmruntime.VM{Name: runner.name})
	}
	return leftovers, nil
}

func (r *Runtime) Prune(ctx context.Context, owns func(vmName string) bool) error {
	runners, err := r.ephemeralRunners(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, runner := range runners {
		if runner.state == "running" || !owns(runner.name) {
			continue
		}
		if _, err := r.cliOutput(ctx, "delete", "--force", runner.name); err != nil {
			errs = append(errs, err)
			continue
		}
		r.stopRelay(runner.name)
	}
	if _, err := r.cliOutput(ctx, "image", "prune"); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (r *Runtime) HostFreeBytes(ctx context.Context) (int64, error) {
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
	var fs syscall.Statfs_t
	if err := syscall.Statfs(appRoot, &fs); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", appRoot, err)
	}
	return int64(fs.Bavail) * int64(fs.Bsize), nil
}

type ephemeralRunner struct {
	name  string
	state string
}

func (r *Runtime) ephemeralRunners(ctx context.Context) ([]ephemeralRunner, error) {
	out, err := r.cliOutput(ctx, "list", "--all", "--format", "json")
	if err != nil {
		return nil, err
	}
	var containers []struct {
		Status struct {
			State string `json:"state"`
		} `json:"status"`
		Configuration struct {
			ID     string            `json:"id"`
			Labels map[string]string `json:"labels"`
		} `json:"configuration"`
	}
	if err := json.Unmarshal(out, &containers); err != nil {
		return nil, fmt.Errorf("parse container list: %w", err)
	}
	var runners []ephemeralRunner
	for _, c := range containers {
		if c.Configuration.Labels[vmruntime.LeftoverLabel] == labelValue {
			runners = append(runners, ephemeralRunner{name: c.Configuration.ID, state: c.Status.State})
		}
	}
	return runners, nil
}

func (r *Runtime) abandon(ctx context.Context, vm vmruntime.VM, cause error) (vmruntime.VM, error) {
	return vmruntime.VM{}, errors.Join(cause, r.Destroy(context.WithoutCancel(ctx), vm))
}

func (r *Runtime) waitUntilReady(ctx context.Context, vm vmruntime.VM) error {
	for {
		res, err := r.Run(ctx, vm, nil, "test", "-e", readyMarkerInVM)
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

func (r *Runtime) exists(ctx context.Context, name string) (bool, error) {
	_, err := r.cliOutput(ctx, "inspect", name)
	var cliErr *cliError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &cliErr) && cliErr.notFound():
		return false, nil
	default:
		return false, err
	}
}

func (r *Runtime) egressSocketPath(name string) string {
	return filepath.Join(r.stateDir, name, "egress.sock")
}

func (r *Runtime) hasRelay(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.relays[name]
	return ok
}

func (r *Runtime) startRelay(name, socket string, dial func() (net.Conn, error)) error {
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		return err
	}
	relay, err := startEgressRelay(socket, dial, r.logger.With("vm", name))
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.relays[name] = relay
	r.mu.Unlock()
	return nil
}

func (r *Runtime) stopRelay(name string) {
	r.mu.Lock()
	relay := r.relays[name]
	delete(r.relays, name)
	r.mu.Unlock()
	if relay != nil {
		relay.Close()
	}
	os.RemoveAll(filepath.Dir(r.egressSocketPath(name)))
}

type cliError struct {
	command string
	err     error
	stderr  string
}

func (e *cliError) Error() string {
	return fmt.Sprintf("%s: %v: %s", e.command, e.err, e.stderr)
}

func (e *cliError) Unwrap() error {
	return e.err
}

func (e *cliError) notFound() bool {
	return strings.Contains(e.stderr, "container not found:") || strings.Contains(e.stderr, "notFound:")
}

func (r *Runtime) cliOutput(ctx context.Context, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, r.cli, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, &cliError{
			command: r.cli + " " + strings.Join(args, " "),
			err:     err,
			stderr:  strings.TrimSpace(stderr.String()),
		}
	}
	return out, nil
}

func dockerSetting(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}
