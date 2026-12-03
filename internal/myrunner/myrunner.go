package myrunner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/vmruntime"
)

const (
	maxRunnersPerScaleSet = 1
	RunnerExitGrace       = 2 * time.Minute
	ListenRetryDelay      = 15 * time.Second
	RunJobInVM            = "/usr/local/sbin/myrunner-run-job"
)

type GitHub interface {
	ScaleSet(ctx context.Context, cfg ScaleSetConfig) (ScaleSet, error)
}

type ScaleSet interface {
	Listen(ctx context.Context, maxRunners int, handle func(context.Context, Message) error) error
	JITConfig(ctx context.Context, runnerName string) (JITConfig, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
}

type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type JITConfig struct {
	RunnerID int64
	Encoded  string
}

type Message struct {
	Statistics *Statistics
	Assigned   []Job
	Started    []Job
	Completed  []Job
}

type Statistics struct {
	TotalAssignedJobs int
}

type Job struct {
	ID            string
	Repository    string
	WorkflowRef   string
	WorkflowRunID int64
	EventName     string
	RunnerName    string
	Result        string
	QueueTime     time.Time
	AssignTime    time.Time
	FinishTime    time.Time
}

type Deps struct {
	GitHub GitHub
	VMs    vmruntime.Runtime
	Clock  Clock
	Logger *slog.Logger
}

type Daemon struct {
	cfg  Config
	deps Deps
	log  *slog.Logger
}

func New(cfg Config, deps Deps) *Daemon {
	return &Daemon{cfg: cfg, deps: deps, log: deps.Logger}
}

func (d *Daemon) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for _, cfg := range d.cfg.ScaleSets {
		gh, err := d.deps.GitHub.ScaleSet(ctx, cfg)
		if err != nil {
			cancel(err)
			break
		}
		d.log.Info("scale set ready", "scale_set", cfg.Name, "url", cfg.URL)
		pool := &pool{d: d, cfg: cfg, github: gh, log: d.log.With("scale_set", cfg.Name), runners: map[string]*ephemeralRunner{}, queuedAt: map[string]time.Time{}}
		wg.Go(func() { pool.listen(ctx) })
	}
	<-ctx.Done()
	wg.Wait()
	return context.Cause(ctx)
}

type pool struct {
	d      *Daemon
	cfg    ScaleSetConfig
	github ScaleSet
	log    *slog.Logger

	mu       sync.Mutex
	desired  int
	runners  map[string]*ephemeralRunner
	queuedAt map[string]time.Time
	wg       sync.WaitGroup
}

type ephemeralRunner struct {
	name     string
	job      *Job
	jobEnded chan struct{}
	stop     context.CancelFunc
	stopping bool
}

func (p *pool) listen(ctx context.Context) {
	defer p.wg.Wait()
	for {
		err := p.github.Listen(ctx, maxRunnersPerScaleSet, p.handle)
		if ctx.Err() != nil {
			return
		}
		p.log.Error("message session ended, retrying", "err", err, "retry_in", ListenRetryDelay.String())
		select {
		case <-ctx.Done():
			return
		case <-p.d.deps.Clock.After(ListenRetryDelay):
		}
	}
}

func (p *pool) handle(ctx context.Context, msg Message) error {
	for _, job := range msg.Assigned {
		p.jobAccepted(job)
	}
	for _, job := range msg.Started {
		p.jobStarted(job)
	}
	for _, job := range msg.Completed {
		p.jobCompleted(job)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if msg.Statistics != nil {
		p.desired = min(msg.Statistics.TotalAssignedJobs, maxRunnersPerScaleSet)
	}
	p.stopIdleRunnersAbove(p.desired)
	for len(p.runners) < p.desired {
		runCtx, stop := context.WithCancel(ctx)
		r := &ephemeralRunner{name: p.cfg.Name + "-" + randomSuffix(), jobEnded: make(chan struct{}), stop: stop}
		p.runners[r.name] = r
		p.wg.Go(func() {
			defer stop()
			p.run(runCtx, r)
		})
	}
	return nil
}

func (p *pool) stopIdleRunnersAbove(desired int) {
	excess := len(p.runners) - desired
	for _, r := range p.runners {
		if excess <= 0 {
			return
		}
		if r.stopping {
			excess--
			continue
		}
		if r.job == nil {
			p.log.Info("stopping idle runner, no job is assigned to it", "runner", r.name)
			r.stopping = true
			r.stop()
			excess--
		}
	}
}

func (p *pool) jobAccepted(job Job) {
	if !job.QueueTime.IsZero() {
		p.mu.Lock()
		p.queuedAt[job.ID] = job.QueueTime
		p.mu.Unlock()
	}
	p.log.Info("job accepted", jobAttrs(job)...)
}

func (p *pool) jobStarted(job Job) {
	p.mu.Lock()
	r := p.runners[job.RunnerName]
	if r != nil {
		r.job = &job
	}
	queuedAt, known := p.queuedAt[job.ID]
	delete(p.queuedAt, job.ID)
	p.mu.Unlock()
	if !known && !job.QueueTime.IsZero() {
		queuedAt, known = job.QueueTime, true
	}
	attrs := append(jobAttrs(job), "runner", job.RunnerName)
	if known {
		attrs = append(attrs, "queued_for", p.d.deps.Clock.Now().Sub(queuedAt).String())
	}
	if r == nil {
		p.log.Warn("job started on a runner this myrunner did not start", attrs...)
		return
	}
	p.log.Info("job started", attrs...)
}

func (p *pool) jobCompleted(job Job) {
	attrs := append(jobAttrs(job), "runner", job.RunnerName, "result", job.Result)
	if !job.AssignTime.IsZero() && !job.FinishTime.IsZero() {
		attrs = append(attrs, "duration", job.FinishTime.Sub(job.AssignTime).String())
	}
	p.log.Info("job finished", attrs...)
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.queuedAt, job.ID)
	if r := p.runners[job.RunnerName]; r != nil {
		if r.job == nil {
			r.job = &job
		}
		select {
		case <-r.jobEnded:
		default:
			close(r.jobEnded)
		}
	}
}

func (p *pool) run(ctx context.Context, r *ephemeralRunner) {
	defer p.forget(r)
	clock := p.d.deps.Clock
	vms := p.d.deps.VMs
	log := p.log.With("runner", r.name, "vm", r.name)
	begin := clock.Now()

	jit, err := p.github.JITConfig(ctx, r.name)
	if err != nil {
		log.Error("just-in-time runner config failed", "err", err)
		return
	}
	defer p.unregisterIfIdle(ctx, r, jit.RunnerID, log)

	vm, err := vms.Create(ctx, vmruntime.Spec{
		Name:           r.name,
		CPUs:           p.d.cfg.VM.CPUs,
		MemoryMiB:      p.d.cfg.VM.MemoryMiB,
		Docker:         p.cfg.Docker,
		HostEgressAddr: p.d.cfg.Egress.Listen,
	})
	if err != nil {
		log.Error("VM failed to start", "err", err)
		p.destroy(ctx, vmruntime.VM{Name: r.name}, begin, r, log)
		return
	}
	log.Info("VM started", "startup", clock.Now().Sub(begin).String(), "cpus", p.d.cfg.VM.CPUs, "memory_mib", p.d.cfg.VM.MemoryMiB, "docker", p.cfg.Docker)

	runCtx, stopRunner := context.WithCancel(ctx)
	go p.stopAfterJobEnds(runCtx, stopRunner, r, log)
	res, err := vms.Run(runCtx, vm, RunJobInVM, jit.Encoded)
	stopRunner()
	switch {
	case err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled):
		log.Error("runner failed", "err", err)
	case err == nil:
		log.Info("runner exited", "exit_code", res.ExitCode)
	}
	p.destroy(ctx, vm, begin, r, log)
}

func (p *pool) stopAfterJobEnds(ctx context.Context, stop context.CancelFunc, r *ephemeralRunner, log *slog.Logger) {
	select {
	case <-ctx.Done():
		return
	case <-r.jobEnded:
	}
	select {
	case <-ctx.Done():
	case <-p.d.deps.Clock.After(RunnerExitGrace):
		log.Warn("runner still running after its job ended, stopping it", "grace", RunnerExitGrace.String())
		stop()
	}
}

func (p *pool) destroy(ctx context.Context, vm vmruntime.VM, begin time.Time, r *ephemeralRunner, log *slog.Logger) {
	ctx = context.WithoutCancel(ctx)
	if err := p.d.deps.VMs.Destroy(ctx, vm); err != nil {
		log.Error("VM destroy failed", "err", err)
		return
	}
	attrs := []any{"duration", p.d.deps.Clock.Now().Sub(begin).String()}
	if job := p.jobOf(r); job != nil {
		attrs = append(attrs, "job_id", job.ID, "repository", job.Repository)
	}
	log.Info("VM destroyed", attrs...)
}

func (p *pool) unregisterIfIdle(ctx context.Context, r *ephemeralRunner, runnerID int64, log *slog.Logger) {
	if p.jobOf(r) != nil {
		return
	}
	if err := p.github.RemoveRunner(context.WithoutCancel(ctx), runnerID); err != nil {
		log.Warn("removing the unused runner registration failed", "runner_id", runnerID, "err", err)
	}
}

func (p *pool) jobOf(r *ephemeralRunner) *Job {
	p.mu.Lock()
	defer p.mu.Unlock()
	return r.job
}

func (p *pool) forget(r *ephemeralRunner) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.runners, r.name)
}

func jobAttrs(job Job) []any {
	return []any{
		"job_id", job.ID,
		"repository", job.Repository,
		"workflow_ref", job.WorkflowRef,
		"workflow_run_id", job.WorkflowRunID,
		"event", job.EventName,
	}
}

func randomSuffix() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

func (SystemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }
