package myrunner

import (
	"net"
	"sync"
	"time"
)

type egressRefusal struct {
	at                          time.Time
	source, destination, reason string
}

type egressVM struct {
	pool    *pool
	runner  *ephemeralRunner
	pending []egressRefusal
}

type egressSources struct {
	mu       sync.Mutex
	bySource map[string]*egressVM
	byRunner map[*ephemeralRunner]*egressVM
}

func newEgressSources() *egressSources {
	return &egressSources{bySource: map[string]*egressVM{}, byRunner: map[*ephemeralRunner]*egressVM{}}
}

func (p *pool) dialEgress(r *ephemeralRunner) func() (net.Conn, error) {
	return func() (net.Conn, error) {
		conn, err := net.Dial("tcp", p.d.cfg.Egress.Listen)
		if err != nil {
			return nil, err
		}
		e := p.d.egress
		e.mu.Lock()
		defer e.mu.Unlock()
		vm := e.byRunner[r]
		if vm == nil {
			vm = &egressVM{pool: p, runner: r}
			e.byRunner[r] = vm
		}
		e.bySource[conn.LocalAddr().String()] = vm
		return conn, nil
	}
}

func (d *Daemon) EgressRefused(source, destination, reason string) {
	refusal := egressRefusal{at: d.deps.Clock.Now(), source: source, destination: destination, reason: reason}
	e := d.egress
	e.mu.Lock()
	defer e.mu.Unlock()
	vm := e.bySource[source]
	if vm == nil {
		d.logRefusal(refusal, nil, nil, false)
		return
	}
	job := vm.pool.jobOf(vm.runner)
	if job == nil {
		vm.pending = append(vm.pending, refusal)
		return
	}
	d.logRefusal(refusal, vm, job, false)
}

func (d *Daemon) egressJobKnown(r *ephemeralRunner) {
	d.flushEgressRefusals(r, false)
}

func (d *Daemon) egressVMGone(r *ephemeralRunner) {
	d.flushEgressRefusals(r, true)
	e := d.egress
	e.mu.Lock()
	defer e.mu.Unlock()
	for source, vm := range e.bySource {
		if vm.runner == r {
			delete(e.bySource, source)
		}
	}
	delete(e.byRunner, r)
}

func (d *Daemon) flushEgressRefusals(r *ephemeralRunner, gone bool) {
	e := d.egress
	e.mu.Lock()
	defer e.mu.Unlock()
	vm := e.byRunner[r]
	if vm == nil {
		return
	}
	job := vm.pool.jobOf(r)
	if job == nil && !gone {
		return
	}
	for _, refusal := range vm.pending {
		d.logRefusal(refusal, vm, job, true)
	}
	vm.pending = nil
}

func (d *Daemon) logRefusal(refusal egressRefusal, vm *egressVM, job *Job, deferred bool) {
	attrs := []any{"destination", refusal.destination, "reason", refusal.reason, "source", refusal.source}
	if deferred {
		attrs = append(attrs, "refused_at", refusal.at)
	}
	if vm != nil {
		attrs = append(attrs, "scale_set", vm.pool.cfg.Name, "runner", vm.runner.name, "vm", vm.runner.name)
	}
	if job != nil {
		attrs = append(attrs, jobAttrs(*job)...)
	}
	d.log.Warn("egress refused", attrs...)
}
