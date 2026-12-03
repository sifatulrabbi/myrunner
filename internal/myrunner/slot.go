package myrunner

import (
	"slices"
	"sync"
)

type jobSlot struct {
	mu      sync.Mutex
	work    sync.WaitGroup
	closed  bool
	holder  *pool
	waiting []*pool
}

func (s *jobSlot) request(p *pool) {
	if s.holder == p {
		return
	}
	if s.holder == nil {
		s.holder = p
		p.startRunner()
		return
	}
	if slices.Contains(s.waiting, p) {
		return
	}
	s.waiting = append(s.waiting, p)
	p.log.Info("job waiting for the job slot", "held_by", s.holder.cfg.Name, "position", len(s.waiting))
}

func (s *jobSlot) withdraw(p *pool) {
	if !slices.Contains(s.waiting, p) {
		return
	}
	s.waiting = slices.DeleteFunc(s.waiting, func(q *pool) bool { return q == p })
	p.log.Info("stopped waiting for the job slot, no job is assigned any more")
}

func (s *jobSlot) release(p *pool) {
	if s.holder != p {
		return
	}
	s.holder = nil
	for len(s.waiting) > 0 && !s.closed && p.ctx.Err() == nil {
		next := s.waiting[0]
		s.waiting = s.waiting[1:]
		if next.wantsRunner() {
			s.holder = next
			next.log.Info("job slot handed over", "from", p.cfg.Name)
			next.startRunner()
			return
		}
	}
}

func (s *jobSlot) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.work.Wait()
}
