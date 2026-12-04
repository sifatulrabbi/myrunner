package myrunner

import (
	"context"
	"log/slog"
	"strings"

	"github.com/sifatulrabbi/myrunner/internal/vmruntime"
)

func (d *Daemon) cleanUpLeftovers(ctx context.Context) (map[string][]string, error) {
	var leftovers []vmruntime.VM
	err := d.retryUntilDone(ctx, func() error {
		var err error
		leftovers, err = d.deps.VMs.Leftovers(ctx)
		return err
	}, "listing leftover VMs failed, retrying before listening for jobs")
	if err != nil {
		return nil, err
	}
	stale := map[string][]string{}
	for _, vm := range leftovers {
		scaleSet, ok := d.scaleSetOf(vm.Name)
		if !ok {
			d.log.Warn("leaving a VM of no configured scale set alone", "vm", vm.Name)
			continue
		}
		err := d.retryUntilDone(ctx, func() error {
			return d.deps.VMs.Destroy(ctx, vm)
		}, "destroying a leftover VM failed, retrying before listening for jobs", "vm", vm.Name)
		if err != nil {
			return nil, err
		}
		d.log.Info("leftover VM destroyed", "vm", vm.Name)
		stale[scaleSet] = append(stale[scaleSet], vm.Name)
	}
	d.prune(ctx)
	return stale, nil
}

func (d *Daemon) retryUntilDone(ctx context.Context, attempt func() error, failure string, attrs ...any) error {
	retryIn := destroyRetryFirst
	for {
		err := attempt()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		d.log.Error(failure, append(attrs, "err", err, "retry_in", retryIn.String())...)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-d.deps.Clock.After(retryIn):
		}
		retryIn = min(2*retryIn, destroyRetryMax)
	}
}

func (d *Daemon) scaleSetOf(runnerName string) (string, bool) {
	for _, s := range d.cfg.ScaleSets {
		suffix, ok := strings.CutPrefix(runnerName, s.Name+"-")
		if ok && len(suffix) == 2*runnerSuffixBytes && strings.Trim(suffix, "0123456789abcdef") == "" {
			return s.Name, true
		}
	}
	return "", false
}

func (d *Daemon) ownsVM(name string) bool {
	_, ok := d.scaleSetOf(name)
	return ok
}

func (d *Daemon) prune(ctx context.Context) {
	if err := d.deps.VMs.Prune(ctx, d.ownsVM); err != nil {
		d.log.Warn("pruning the VM runtime failed", "err", err)
	}
}

func (p *pool) removeStaleRunners() {
	for _, name := range p.stale {
		p.cancelJobOfStaleRunner(name)
		ctx, cancel := context.WithTimeout(p.ctx, deregisterTimeout)
		removed, err := p.github.RemoveRunnerByName(ctx, name)
		cancel()
		if err != nil {
			p.log.Warn("removing a leftover runner registration failed", "runner", name, "err", err)
			continue
		}
		if removed {
			p.log.Info("leftover runner registration removed", "runner", name)
		}
	}
	p.stale = nil
}

func (p *pool) cancelJobOfStaleRunner(name string) {
	ctx, cancel := context.WithTimeout(p.ctx, leftoverJobLookupTimeout)
	job, found, err := p.github.JobOnRunner(ctx, name)
	cancel()
	if err != nil {
		p.log.Warn("looking up the job of a leftover runner failed", "runner", name, "err", err)
		return
	}
	if !found {
		return
	}
	job.RunnerName = name
	p.log.Warn("job ran on a VM myrunner destroyed, cancelling its workflow run", append(jobAttrs(job), "runner", name)...)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cancelRunOf(job)
}

func (p *pool) waitForDiskSpace(ctx context.Context, log *slog.Logger) bool {
	floor := p.d.cfg.Disk.MinFreeBytes
	if floor == 0 {
		return true
	}
	waited := false
	for {
		free, ok := p.hostFree(ctx, log)
		if !ok || free >= floor {
			if waited {
				log.Info("free disk space is back, job starts", "free_bytes", free, "min_free_bytes", floor)
			}
			return true
		}
		if !waited {
			log.Warn("not enough free disk space, job waits", "free_bytes", free, "min_free_bytes", floor)
			waited = true
		}
		select {
		case <-ctx.Done():
			return false
		case <-p.d.deps.Clock.After(p.d.cfg.Disk.CheckEvery):
		}
	}
}

func (p *pool) guardDisk(ctx context.Context, stop context.CancelFunc, r *ephemeralRunner, log *slog.Logger) {
	floor := p.d.cfg.Disk.MinFreeBytes
	if floor == 0 {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.d.deps.Clock.After(p.d.cfg.Disk.CheckEvery):
		}
		free, ok := p.hostFree(ctx, log)
		if !ok || free >= floor {
			continue
		}
		attrs := []any{"free_bytes", free, "min_free_bytes", floor}
		if job := p.jobOf(r); job != nil {
			attrs = append(attrs, jobAttrs(*job)...)
		}
		p.mu.Lock()
		if ctx.Err() != nil {
			p.mu.Unlock()
			return
		}
		r.killed = true
		p.mu.Unlock()
		log.Error("free disk space fell below the floor, destroying the VM", attrs...)
		stop()
		return
	}
}

func (p *pool) hostFree(ctx context.Context, log *slog.Logger) (int64, bool) {
	free, err := p.d.deps.VMs.HostFreeBytes(ctx)
	if err != nil {
		if ctx.Err() == nil && !p.d.diskProbeFailing.Swap(true) {
			log.Warn("checking free disk space failed", "err", err)
		}
		return 0, false
	}
	if p.d.diskProbeFailing.Swap(false) {
		log.Info("checking free disk space works again")
	}
	return free, true
}
