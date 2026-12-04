package myrunner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/vmruntime"
)

const (
	maxRunnersPerScaleSet    = 1
	runnerExitGrace          = 2 * time.Minute
	listenRetryDelay         = 15 * time.Second
	destroyRetryFirst        = 5 * time.Second
	destroyRetryMax          = 2 * time.Minute
	startRetryFirst          = 5 * time.Second
	startRetryMax            = 2 * time.Minute
	deregisterTimeout        = 15 * time.Second
	forceCancelAfter         = time.Minute
	leftoverJobLookupTimeout = time.Minute
	runJobInVM               = "/usr/local/sbin/myrunner-run-job"
	runnerSuffixBytes        = 4
	outputTailLines          = 40
	outputTailBytes          = 4 << 10
)

// https://github.com/actions/runner/blob/v2.338.2/src/Runner.Common/Constants.cs#L162
const runnerVersionDeprecatedExitCode = 7

var (
	ErrRunnerBusy          = errors.New("runner is running a job")
	ErrActionsWriteMissing = errors.New("the Runner App lacks the actions: write permission")
)

type GitHub interface {
	ScaleSet(ctx context.Context, cfg ScaleSetConfig) (ScaleSet, error)
}

type ScaleSet interface {
	Listen(ctx context.Context, maxRunners int, handle func(context.Context, Message) error) error
	JITConfig(ctx context.Context, runnerName string) (JITConfig, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
	RemoveRunnerByName(ctx context.Context, runnerName string) (removed bool, err error)
	CancelWorkflowRun(ctx context.Context, repository string, runID int64, force bool) error
	JobOnRunner(ctx context.Context, runnerName string) (job Job, found bool, err error)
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
	cfg    Config
	deps   Deps
	log    *slog.Logger
	egress *egressSources

	diskProbeFailing atomic.Bool
}

func New(cfg Config, deps Deps) *Daemon {
	return &Daemon{cfg: cfg, deps: deps, log: deps.Logger, egress: newEgressSources()}
}

func LongestRunnerName(scaleSet string) string {
	return scaleSet + "-" + strings.Repeat("f", 2*runnerSuffixBytes)
}

func (d *Daemon) Run(ctx context.Context) error {
	stale, err := d.cleanUpLeftovers(ctx)
	if err != nil {
		return err
	}
	slot := &jobSlot{}
	var listeners, work sync.WaitGroup
	for _, cfg := range d.cfg.ScaleSets {
		p := &pool{
			d:        d,
			cfg:      cfg,
			ctx:      ctx,
			log:      d.log.With("scale_set", cfg.Name),
			slot:     slot,
			mu:       &slot.mu,
			wg:       &work,
			runners:  map[string]*ephemeralRunner{},
			queuedAt: map[string]time.Time{},
			stale:    stale[cfg.Name],
			dead:     map[string]bool{},
			deadJobs: map[string]chan struct{}{},
		}
		for _, name := range stale[cfg.Name] {
			p.dead[name] = true
		}
		listeners.Go(p.listen)
	}
	<-ctx.Done()
	listeners.Wait()
	work.Wait()
	return ctx.Err()
}

type pool struct {
	d      *Daemon
	cfg    ScaleSetConfig
	ctx    context.Context
	github ScaleSet
	log    *slog.Logger
	slot   *jobSlot

	mu        *sync.Mutex
	assigned  int
	desired   int
	runners   map[string]*ephemeralRunner
	queuedAt  map[string]time.Time
	wg        *sync.WaitGroup
	stale     []string
	sessions  int
	inSession bool
	dead      map[string]bool
	deadJobs  map[string]chan struct{}

	failedStarts int
}

type ephemeralRunner struct {
	failedStart  bool
	name         string
	runnerID     int64
	job          *Job
	jobEnded     chan struct{}
	stop         context.CancelFunc
	stopping     bool
	busy         bool
	deregistered bool
	killed       bool
}

func (p *pool) listen() {
	for {
		err := p.listenOnce()
		if p.ctx.Err() != nil {
			return
		}
		p.log.Error("talking to GitHub failed, retrying", "err", err, "retry_in", listenRetryDelay.String())
		select {
		case <-p.ctx.Done():
			return
		case <-p.d.deps.Clock.After(listenRetryDelay):
		}
	}
}

func (p *pool) listenOnce() error {
	if p.github == nil {
		gh, err := p.d.deps.GitHub.ScaleSet(p.ctx, p.cfg)
		if err != nil {
			return err
		}
		p.github = gh
		p.log.Info("scale set ready", "url", p.cfg.URL)
		p.removeStaleRunners()
	}
	defer p.noteSessionClosed()
	return p.github.Listen(p.ctx, maxRunnersPerScaleSet, p.handle)
}

func (p *pool) handle(_ context.Context, msg Message) error {
	p.noteSessionOpened()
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
		p.assigned = msg.Statistics.TotalAssignedJobs
	}
	p.desired = min(max(p.assigned-len(p.deadJobs), 0), maxRunnersPerScaleSet)
	p.stopIdleRunnersAbove(p.desired)
	if p.wantsRunner() {
		p.slot.request(p)
	} else {
		p.slot.withdraw(p)
	}
	return nil
}

func (p *pool) wantsRunner() bool {
	return len(p.runners) < p.desired
}

func (p *pool) startRunner() {
	runCtx, stop := context.WithCancel(p.ctx)
	r := &ephemeralRunner{name: p.cfg.Name + "-" + randomSuffix(), jobEnded: make(chan struct{}), stop: stop}
	p.runners[r.name] = r
	p.wg.Go(func() {
		defer stop()
		p.run(runCtx, r)
	})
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
		if r.job != nil || r.busy {
			continue
		}
		r.stopping = true
		excess--
		if r.runnerID == 0 {
			p.log.Info("stopping idle runner, no job is assigned to it", "runner", r.name)
			r.stop()
			continue
		}
		p.wg.Go(func() { p.deregisterThenStop(r) })
	}
}

func (p *pool) deregisterThenStop(r *ephemeralRunner) {
	p.mu.Lock()
	runnerID := r.runnerID
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(p.ctx), deregisterTimeout)
	defer cancel()
	err := p.github.RemoveRunner(ctx, runnerID)
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case err == nil:
		p.log.Info("stopping idle runner, no job is assigned to it", "runner", r.name)
		r.deregistered = true
		r.stop()
	case errors.Is(err, ErrRunnerBusy):
		p.log.Info("idle runner picked up a job, keeping it", "runner", r.name)
		r.stopping = false
		r.busy = true
	default:
		p.log.Warn("deregistering idle runner failed, keeping it for now", "runner", r.name, "err", err)
		r.stopping = false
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
	dead := p.dead[job.RunnerName] || (r != nil && r.killed)
	if dead {
		delete(p.dead, job.RunnerName)
		p.cancelRunOf(job)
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
	if dead {
		p.log.Warn("job ran on a VM myrunner destroyed, cancelling its workflow run", attrs...)
		return
	}
	if r == nil {
		p.log.Warn("job started on a runner this myrunner is not tracking", attrs...)
		return
	}
	p.log.Info("job started", attrs...)
	p.d.egressJobKnown(r)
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
	delete(p.dead, job.RunnerName)
	if done, ok := p.deadJobs[job.RunnerName]; ok {
		close(done)
		delete(p.deadJobs, job.RunnerName)
	}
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
	clock := p.d.deps.Clock
	vms := p.d.deps.VMs
	log := p.log.With("runner", r.name, "vm", r.name)
	begin := clock.Now()

	if !p.waitForDiskSpace(ctx, log) {
		p.forget(r)
		return
	}
	jit, err := p.github.JITConfig(ctx, r.name)
	if err != nil {
		log.Error("just-in-time runner config failed", "err", err)
		p.waitAfterFailedStart(log)
		p.forget(r)
		return
	}
	p.mu.Lock()
	r.runnerID = jit.RunnerID
	p.mu.Unlock()

	vm, err := vms.Create(ctx, vmruntime.Spec{
		Name:       r.name,
		CPUs:       p.d.cfg.VM.CPUs,
		MemoryMiB:  p.d.cfg.VM.MemoryMiB,
		Docker:     p.cfg.Docker,
		DialEgress: p.dialEgress(r),
	})
	if err != nil {
		log.Error("VM failed to start", "err", err)
		r.failedStart = true
		p.retire(r, vmruntime.VM{Name: r.name}, begin, log)
		return
	}
	p.mu.Lock()
	p.failedStarts = 0
	p.mu.Unlock()
	log.Info("VM started", "startup", clock.Now().Sub(begin).String(), "cpus", p.d.cfg.VM.CPUs, "memory_mib", p.d.cfg.VM.MemoryMiB, "docker", p.cfg.Docker)

	runCtx, stopRunner := context.WithCancel(ctx)
	go p.stopAfterJobEnds(runCtx, stopRunner, r, log)
	go p.guardDisk(runCtx, stopRunner, r, log)
	res, err := vms.Run(runCtx, vm, strings.NewReader(jit.Encoded), p.runJobArgv()...)
	stopRunner()
	switch {
	case err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled):
		log.Error("runner failed", "err", err)
	case err == nil && res.ExitCode == runnerVersionDeprecatedExitCode:
		log.Error("GitHub rejected the runner version in the base image; install a release with a newer runner", "exit_code", res.ExitCode, "output_tail", tail(res.Output))
	case err == nil && res.ExitCode != 0:
		log.Warn("runner exited with an error", "exit_code", res.ExitCode, "output_tail", tail(res.Output))
	case err == nil:
		log.Info("runner exited", "exit_code", res.ExitCode)
	}
	p.retire(r, vm, begin, log)
}

func (p *pool) runJobArgv() []string {
	if p.cfg.PrivateReposOnly {
		return []string{runJobInVM, "--private-repos-only"}
	}
	return []string{runJobInVM}
}

func (p *pool) retire(r *ephemeralRunner, vm vmruntime.VM, begin time.Time, log *slog.Logger) {
	if !p.destroy(vm, begin, r, log) {
		return
	}
	p.deregisterIfUnused(r, log)
	p.cancelRunIfKilled(r)
	if p.ctx.Err() == nil {
		p.d.prune(p.ctx)
	}
	if r.failedStart {
		p.waitAfterFailedStart(log)
	}
	p.forget(r)
}

func (p *pool) waitAfterFailedStart(log *slog.Logger) {
	p.mu.Lock()
	wait := startRetryFirst
	for range p.failedStarts {
		wait = min(2*wait, startRetryMax)
	}
	p.failedStarts++
	p.mu.Unlock()
	log.Warn("waiting before starting another runner", "retry_in", wait.String())
	select {
	case <-p.ctx.Done():
	case <-p.d.deps.Clock.After(wait):
	}
}

func (p *pool) stopAfterJobEnds(ctx context.Context, stop context.CancelFunc, r *ephemeralRunner, log *slog.Logger) {
	select {
	case <-ctx.Done():
		return
	case <-r.jobEnded:
	}
	select {
	case <-ctx.Done():
	case <-p.d.deps.Clock.After(runnerExitGrace):
		log.Warn("runner still running after its job ended, stopping it", "grace", runnerExitGrace.String())
		stop()
	}
}

func (p *pool) destroy(vm vmruntime.VM, begin time.Time, r *ephemeralRunner, log *slog.Logger) bool {
	ctx := context.WithoutCancel(p.ctx)
	retryIn := destroyRetryFirst
	for {
		err := p.d.deps.VMs.Destroy(ctx, vm)
		if err == nil {
			break
		}
		if p.ctx.Err() != nil {
			log.Error("VM destroy failed during shutdown, leaving it for startup cleanup", "err", err)
			return false
		}
		log.Error("VM destroy failed, retrying; its slot stays taken", "err", err, "retry_in", retryIn.String())
		select {
		case <-p.ctx.Done():
		case <-p.d.deps.Clock.After(retryIn):
		}
		retryIn = min(2*retryIn, destroyRetryMax)
	}
	p.d.egressVMGone(r)
	attrs := []any{"duration", p.d.deps.Clock.Now().Sub(begin).String()}
	if job := p.jobOf(r); job != nil {
		attrs = append(attrs, "job_id", job.ID, "repository", job.Repository)
	}
	log.Info("VM destroyed", attrs...)
	return true
}

func (p *pool) deregisterIfUnused(r *ephemeralRunner, log *slog.Logger) {
	p.mu.Lock()
	unused := r.job == nil && !r.busy && !r.deregistered
	runnerID := r.runnerID
	p.mu.Unlock()
	if !unused {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(p.ctx), deregisterTimeout)
	defer cancel()
	if err := p.github.RemoveRunner(ctx, runnerID); err != nil {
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
	if len(p.runners) == 0 {
		p.slot.release(p)
	}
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

func tail(output string) string {
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	out := strings.Join(lines[max(0, len(lines)-outputTailLines):], "\n")
	if len(out) > outputTailBytes {
		out = out[len(out)-outputTailBytes:]
	}
	return out
}

func randomSuffix() string {
	b := make([]byte, runnerSuffixBytes)
	rand.Read(b)
	return hex.EncodeToString(b)
}

type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

func (SystemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }
