package deployagent

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"time"
)

type State string

const (
	InProgress State = "in_progress"
	Success    State = "success"
	Failure    State = "failure"
	Inactive   State = "inactive"
	queued     State = "queued"
	pending    State = "pending"
)

type Deployment struct {
	ID          int64
	Environment string
	Image       string
	Ref         string
	Creator     string
}

type Status struct {
	State       State
	Description string
}

type HealthCheck struct {
	URL      string        `yaml:"url"`
	Timeout  time.Duration `yaml:"timeout"`
	Interval time.Duration `yaml:"interval"`
}

type App struct {
	Name            string        `yaml:"name"`
	Repo            string        `yaml:"repo"`
	ImageRepository string        `yaml:"image_repository"`
	RequireDigest   bool          `yaml:"require_digest"`
	AllowedCreators []string      `yaml:"allowed_creators"`
	AllowedRefs     []string      `yaml:"allowed_refs"`
	Environment     string        `yaml:"environment"`
	ComposeDir      string        `yaml:"compose_dir"`
	Service         string        `yaml:"service"`
	EnvFile         string        `yaml:"env_file"`
	PollInterval    time.Duration `yaml:"poll_interval"`
	DeployTimeout   time.Duration `yaml:"deploy_timeout"`
	HealthCheck     HealthCheck   `yaml:"health_check"`
}

type Deployments interface {
	ListDeployments(ctx context.Context, repo, environment string) iter.Seq2[Deployment, error]
	LatestState(ctx context.Context, repo string, deploymentID int64) (State, error)
	CreateStatus(ctx context.Context, repo string, deploymentID int64, status Status) error
}

type AppRuntime interface {
	Pull(ctx context.Context, image string) error
	Apply(ctx context.Context, app App, image string) error
	Probe(ctx context.Context, url string) error
}

type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

type Agent struct {
	apps        []App
	deployments Deployments
	runtime     AppRuntime
	clock       Clock
	log         *slog.Logger
	handled     map[string]int64
}

func New(apps []App, deployments Deployments, runtime AppRuntime, clock Clock, log *slog.Logger) *Agent {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Agent{apps: apps, deployments: deployments, runtime: runtime, clock: clock, log: log, handled: map[string]int64{}}
}

func (a *Agent) Run(ctx context.Context) error {
	due := make([]time.Time, len(a.apps))
	for ctx.Err() == nil {
		now := a.clock.Now()
		next := time.Time{}
		for i, app := range a.apps {
			if !now.Before(due[i]) {
				a.poll(ctx, app)
				due[i] = a.clock.Now().Add(app.PollInterval)
			}
			if next.IsZero() || due[i].Before(next) {
				next = due[i]
			}
		}
		if err := a.clock.Sleep(ctx, next.Sub(a.clock.Now())); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (a *Agent) Poll(ctx context.Context) {
	for _, app := range a.apps {
		a.poll(ctx, app)
	}
}

func (a *Agent) poll(ctx context.Context, app App) {
	log := a.log.With("app", app.Name, "repo", app.Repo, "environment", app.Environment)
	next, stop := iter.Pull2(a.deployments.ListDeployments(ctx, app.Repo, app.Environment))
	defer stop()
	newest, err, ok := next()
	if err != nil {
		log.Error("list deployments", "err", err)
		return
	}
	if !ok || a.handled[app.Name] == newest.ID {
		return
	}
	outcome, settled := a.settle(ctx, app, newest, log.With("deployment", newest.ID, "image", newest.Image))
	if !settled {
		return
	}
	for older, err, ok := next(); ok; older, err, ok = next() {
		if err != nil {
			log.Error("list deployments", "err", err)
			return
		}
		if !a.retire(ctx, app, older.ID, newest.ID, outcome == Success, log.With("deployment", older.ID)) {
			return
		}
	}
}

func (a *Agent) settle(ctx context.Context, app App, newest Deployment, log *slog.Logger) (outcome State, settled bool) {
	state, err := a.deployments.LatestState(ctx, app.Repo, newest.ID)
	if err != nil {
		log.Error("read deployment status", "err", err)
		return "", false
	}
	a.handled[app.Name] = newest.ID
	if finished(state) {
		return state, true
	}
	status, stopped := a.apply(ctx, app, newest, log)
	if stopped {
		return "", false
	}
	a.report(ctx, app, newest.ID, status, log)
	return status.State, true
}

func (a *Agent) retire(ctx context.Context, app App, id, supersededBy int64, newestSucceeded bool, log *slog.Logger) (keepGoing bool) {
	state, err := a.deployments.LatestState(ctx, app.Repo, id)
	if err != nil {
		log.Error("read deployment status", "err", err)
		return false
	}
	inactive := Status{State: Inactive, Description: fmt.Sprintf("Superseded by Deployment %d", supersededBy)}
	switch {
	case state == Inactive:
		return false
	case state == Success:
		if newestSucceeded {
			a.report(ctx, app, id, inactive, log)
		}
		return false
	case finished(state):
		return true
	default:
		a.report(ctx, app, id, inactive, log)
		return true
	}
}

func (a *Agent) apply(ctx context.Context, app App, d Deployment, log *slog.Logger) (status Status, stopped bool) {
	if !allowed(app.AllowedCreators, d.Creator) {
		return failed(log, "creator not allowed", fmt.Errorf("creator %q is not in allowed_creators", d.Creator)), false
	}
	if !allowed(app.AllowedRefs, d.Ref) {
		return failed(log, "ref not allowed", fmt.Errorf("ref %q is not in allowed_refs", d.Ref)), false
	}
	if !validImage(d.Image) {
		return failed(log, "invalid payload.image", fmt.Errorf("payload.image %q is not a valid image reference", d.Image)), false
	}
	if err := imageAllowed(app, d.Image); err != nil {
		return failed(log, "image not allowed", err), false
	}
	log.Info("applying deployment")
	a.report(ctx, app, d.ID, Status{State: InProgress, Description: "Deploy agent is applying " + d.Image}, log)
	deployCtx, cancel := context.WithTimeout(ctx, app.DeployTimeout)
	defer cancel()
	if phrase, err := a.rollOut(deployCtx, app, d.Image); err != nil {
		if ctx.Err() != nil {
			log.Info("stopped mid-deploy, leaving it in_progress for the next start", "err", err)
			return Status{}, true
		}
		if deployCtx.Err() != nil {
			phrase = "deploy timed out"
		}
		return failed(log, phrase, err), false
	}
	return Status{State: Success, Description: "Running " + d.Image}, false
}

func (a *Agent) rollOut(ctx context.Context, app App, image string) (string, error) {
	if err := a.runtime.Pull(ctx, image); err != nil {
		return "pull failed", err
	}
	if err := a.runtime.Apply(ctx, app, image); err != nil {
		return "compose apply failed", err
	}
	if err := a.waitHealthy(ctx, app.HealthCheck); err != nil {
		return "health check failed", err
	}
	return "", nil
}

func allowed(allowlist []string, value string) bool {
	return len(allowlist) == 0 || slices.Contains(allowlist, value)
}

func failed(log *slog.Logger, phrase string, err error) Status {
	log.Error(phrase, "err", err)
	return Status{State: Failure, Description: phrase + ", see Deploy agent log"}
}

func (a *Agent) waitHealthy(ctx context.Context, hc HealthCheck) error {
	deadline := a.clock.Now().Add(hc.Timeout)
	for {
		err := a.runtime.Probe(ctx, hc.URL)
		if err == nil {
			return nil
		}
		if !a.clock.Now().Add(hc.Interval).Before(deadline) {
			return fmt.Errorf("%s not healthy after %s: %w", hc.URL, hc.Timeout, err)
		}
		if sleepErr := a.clock.Sleep(ctx, hc.Interval); sleepErr != nil {
			return sleepErr
		}
	}
}

const reportTimeout = 15 * time.Second

func (a *Agent) report(ctx context.Context, app App, id int64, status Status, log *slog.Logger) {
	status.Description = truncate(status.Description, 140)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportTimeout)
	defer cancel()
	if err := a.deployments.CreateStatus(ctx, app.Repo, id, status); err != nil {
		log.Error("create deployment status", "state", status.State, "err", err)
		return
	}
	log.Info("reported deployment status", "state", status.State, "description", status.Description)
}

func finished(s State) bool {
	return s != "" && s != queued && s != pending && s != InProgress
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

func (SystemClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
