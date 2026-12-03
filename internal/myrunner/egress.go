package myrunner

import (
	"errors"
	"net"
	"sync"
	"time"
)

const maxHeldEgressRefusals = 256

var errEgressVMGone = errors.New("the VM was destroyed")

type egressRefusal struct {
	at                          time.Time
	source, destination, reason string
}

type egressVM struct {
	pool    *pool
	runner  *ephemeralRunner
	held    []egressRefusal
	dropped int
	gone    bool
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
	e := p.d.egress
	vm := &egressVM{pool: p, runner: r}
	e.mu.Lock()
	e.byRunner[r] = vm
	e.mu.Unlock()
	return func() (net.Conn, error) {
		conn, err := net.Dial("tcp", p.d.cfg.Egress.Listen)
		if err != nil {
			return nil, err
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if vm.gone {
			conn.Close()
			return nil, errEgressVMGone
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
	if job := vm.pool.jobOf(vm.runner); job != nil {
		d.logRefusal(refusal, vm, job, false)
		return
	}
	if len(vm.held) == maxHeldEgressRefusals {
		vm.dropped++
		return
	}
	vm.held = append(vm.held, refusal)
}

func (d *Daemon) egressJobKnown(r *ephemeralRunner) {
	e := d.egress
	e.mu.Lock()
	defer e.mu.Unlock()
	if vm := e.byRunner[r]; vm != nil {
		if job := vm.pool.jobOf(r); job != nil {
			d.flushHeldRefusals(vm, job)
		}
	}
}

func (d *Daemon) egressVMGone(r *ephemeralRunner) {
	e := d.egress
	e.mu.Lock()
	defer e.mu.Unlock()
	vm := e.byRunner[r]
	if vm == nil {
		return
	}
	d.flushHeldRefusals(vm, vm.pool.jobOf(r))
	vm.gone = true
	for source, owner := range e.bySource {
		if owner == vm {
			delete(e.bySource, source)
		}
	}
	delete(e.byRunner, r)
}

func (d *Daemon) flushHeldRefusals(vm *egressVM, job *Job) {
	for _, refusal := range vm.held {
		d.logRefusal(refusal, vm, job, true)
	}
	vm.held = nil
	if vm.dropped == 0 {
		return
	}
	attrs := append(vmAttrs(vm), "dropped", vm.dropped)
	if job != nil {
		attrs = append(attrs, jobAttrs(*job)...)
	}
	d.log.Warn("egress refusals dropped", attrs...)
	vm.dropped = 0
}

func vmAttrs(vm *egressVM) []any {
	return []any{"scale_set", vm.pool.cfg.Name, "runner", vm.runner.name, "vm", vm.runner.name}
}

func (d *Daemon) logRefusal(refusal egressRefusal, vm *egressVM, job *Job, held bool) {
	attrs := []any{"destination", refusal.destination, "reason", refusal.reason, "source", refusal.source}
	if held {
		attrs = append(attrs, "refused_at", refusal.at)
	}
	if vm != nil {
		attrs = append(attrs, vmAttrs(vm)...)
	}
	if job != nil {
		attrs = append(attrs, jobAttrs(*job)...)
	}
	d.log.Warn("egress refused", attrs...)
}
