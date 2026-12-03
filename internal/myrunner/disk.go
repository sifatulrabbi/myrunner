package myrunner

import (
	"context"
	"log/slog"
	"strings"
)

func (d *Daemon) cleanUpLeftovers(ctx context.Context) map[string][]string {
	leftovers, err := d.deps.VMs.Leftovers(ctx)
	if err != nil {
		d.log.Error("listing leftover VMs failed", "err", err)
	}
	stale := map[string][]string{}
	for _, vm := range leftovers {
		scaleSet, ok := d.scaleSetOf(vm.Name)
		if !ok {
			d.log.Warn("leaving a VM of no configured scale set alone", "vm", vm.Name)
			continue
		}
		if err := d.deps.VMs.Destroy(ctx, vm); err != nil {
			d.log.Error("destroying a leftover VM failed", "vm", vm.Name, "err", err)
			continue
		}
		d.log.Info("leftover VM destroyed", "vm", vm.Name)
		stale[scaleSet] = append(stale[scaleSet], vm.Name)
	}
	d.prune(ctx)
	return stale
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

func (d *Daemon) prune(ctx context.Context) {
	if err := d.deps.VMs.Prune(ctx); err != nil {
		d.log.Warn("pruning the VM runtime failed", "err", err)
	}
}

func (p *pool) removeStaleRunners() {
	for _, name := range p.stale {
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
		log.Error("free disk space fell below the floor, destroying the VM", attrs...)
		p.mu.Lock()
		r.killed = true
		p.mu.Unlock()
		stop()
		return
	}
}

func (p *pool) hostFree(ctx context.Context, log *slog.Logger) (int64, bool) {
	free, err := p.d.deps.VMs.HostFreeBytes(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("checking free disk space failed", "err", err)
		}
		return 0, false
	}
	return free, true
}
