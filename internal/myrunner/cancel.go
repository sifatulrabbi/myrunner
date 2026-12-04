package myrunner

import (
	"context"
	"log/slog"
)

func (p *pool) cancelRunIfKilled(r *ephemeralRunner) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !r.killed {
		return
	}
	if r.job == nil {
		p.dead[r.name] = true
		return
	}
	select {
	case <-r.jobEnded:
	default:
		p.cancelRunOf(*r.job)
	}
}

func (p *pool) noteSessionOpened() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inSession {
		return
	}
	p.inSession = true
	if p.sessions > 0 {
		clear(p.dead)
		clear(p.deadJobs)
	}
	p.sessions++
}

func (p *pool) noteSessionClosed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inSession = false
}

func (p *pool) cancelRunOf(job Job) {
	if _, ok := p.deadJobs[job.RunnerName]; ok {
		return
	}
	done := make(chan struct{})
	p.deadJobs[job.RunnerName] = done
	p.desired = min(max(p.assigned-len(p.deadJobs), 0), maxRunnersPerScaleSet)
	p.wg.Go(func() { p.cancelRun(job, done) })
}

func (p *pool) cancelRun(job Job, done <-chan struct{}) {
	log := p.log.With(append(jobAttrs(job), "runner", job.RunnerName)...)
	if !p.requestCancel(job, false, log) {
		return
	}
	select {
	case <-done:
		return
	case <-p.ctx.Done():
		return
	case <-p.d.deps.Clock.After(forceCancelAfter):
	}
	select {
	case <-done:
		return
	default:
	}
	p.requestCancel(job, true, log)
}

func (p *pool) requestCancel(job Job, force bool, log *slog.Logger) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(p.ctx), deregisterTimeout)
	defer cancel()
	err := p.github.CancelWorkflowRun(ctx, job.Repository, job.WorkflowRunID, force)
	switch {
	case err != nil && force:
		log.Warn("force-cancelling the workflow run of a destroyed VM failed", "err", err)
	case err != nil:
		log.Warn("cancelling the workflow run of a destroyed VM failed", "err", err)
	case force:
		log.Info("workflow run of a destroyed VM force-cancelled")
	default:
		log.Info("workflow run of a destroyed VM cancelled")
	}
	return err == nil
}
