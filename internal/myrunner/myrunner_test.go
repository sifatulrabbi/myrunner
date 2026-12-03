package myrunner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/myrunner"
	"github.com/sifatulrabbi/myrunner/internal/vmruntime"
)

const waitTimeout = 5 * time.Second

type harness struct {
	t       *testing.T
	cfg     myrunner.Config
	events  chan string
	github  *fakeGitHub
	runtime *fakeRuntime
	clock   *fakeClock
	logs    *syncBuffer
	cancel  context.CancelFunc
	done    chan struct{}
	runErr  error
}

func canaryConfig() myrunner.Config {
	return myrunner.Config{
		GitHub: myrunner.GitHubConfig{AppID: "6045321", KeychainService: "myrunner-github-app"},
		ScaleSets: []myrunner.ScaleSetConfig{{
			Name:           "myrunner-canary",
			URL:            "https://github.com/sifatulrabbi/myrunner-canary",
			InstallationID: 188713100,
		}},
		VM:       myrunner.VMConfig{Image: "myrunner-base:dev", CPUs: 1, MemoryMiB: 2048},
		Egress:   myrunner.EgressConfig{Listen: "127.0.0.1:4750"},
		StateDir: "/var/myrunner",
	}
}

func start(t *testing.T, cfg myrunner.Config) *harness {
	t.Helper()
	events := make(chan string, 100)
	h := &harness{
		t:       t,
		cfg:     cfg,
		events:  events,
		github:  &fakeGitHub{events: events, scaleSets: map[string]*fakeScaleSet{}},
		runtime: &fakeRuntime{events: events, runs: map[string]chan int{}},
		clock:   &fakeClock{now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)},
		logs:    &syncBuffer{},
		done:    make(chan struct{}),
	}
	for _, s := range cfg.ScaleSets {
		h.github.scaleSets[s.Name] = &fakeScaleSet{name: s.Name, events: events, messages: make(chan myrunner.Message)}
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	d := myrunner.New(cfg, myrunner.Deps{
		GitHub: h.github,
		VMs:    h.runtime,
		Clock:  h.clock,
		Logger: slog.New(slog.NewJSONHandler(h.logs, nil)),
	})
	go func() {
		h.runErr = d.Run(ctx)
		close(h.done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.done:
		case <-time.After(waitTimeout):
			t.Error("Run did not return after cancel")
		}
	})
	for range cfg.ScaleSets {
		h.expect("listen ")
	}
	return h
}

func (h *harness) scaleSet(name string) *fakeScaleSet {
	return h.github.scaleSets[name]
}

func (h *harness) deliver(name string, msg myrunner.Message) {
	h.t.Helper()
	select {
	case h.scaleSet(name).messages <- msg:
	case <-time.After(waitTimeout):
		h.t.Fatalf("scale set %s is not listening", name)
	}
}

func (h *harness) expect(want ...string) []string {
	h.t.Helper()
	var got []string
	for _, prefix := range want {
		select {
		case ev := <-h.events:
			got = append(got, ev)
			if !strings.HasPrefix(ev, prefix) {
				h.t.Fatalf("event %q, want %q (events so far %q)", ev, prefix, got)
			}
		case <-time.After(waitTimeout):
			h.t.Fatalf("timed out waiting for %q (events so far %q)", prefix, got)
		}
	}
	return got
}

func (h *harness) expectQuiet() {
	h.t.Helper()
	select {
	case ev := <-h.events:
		h.t.Fatalf("unexpected event %q", ev)
	case <-time.After(50 * time.Millisecond):
	}
}

func assigned(n int) *myrunner.Statistics {
	return &myrunner.Statistics{TotalAssignedJobs: n}
}

func canaryJob(runner string) myrunner.Job {
	return myrunner.Job{
		ID:            "job-1",
		Repository:    "sifatulrabbi/myrunner-canary",
		WorkflowRef:   "sifatulrabbi/myrunner-canary/.github/workflows/canary.yml@refs/heads/main",
		WorkflowRunID: 42,
		EventName:     "push",
		RunnerName:    runner,
		QueueTime:     time.Date(2026, 12, 3, 11, 59, 50, 0, time.UTC),
		AssignTime:    time.Date(2026, 12, 3, 12, 0, 1, 0, time.UTC),
	}
}

func runnerFrom(ev string) string {
	return ev[strings.LastIndex(ev, " ")+1:]
}

func TestAssignedJobRunsInAFreshVMThatReceivesOnlyTheJITConfig(t *testing.T) {
	h := start(t, canaryConfig())

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Assigned: []myrunner.Job{canaryJob("")}})
	got := h.expect("jit myrunner-canary ", "create ", "run ")
	runner := runnerFrom(got[0])

	if !strings.HasPrefix(runner, "myrunner-canary-") {
		t.Errorf("runner name %q should start with the scale set name", runner)
	}
	spec := h.runtime.spec(runner)
	wantSpec := vmruntime.Spec{Name: runner, CPUs: 1, MemoryMiB: 2048, Docker: false, HostEgressAddr: "127.0.0.1:4750"}
	if spec != wantSpec {
		t.Errorf("VM spec %+v, want %+v", spec, wantSpec)
	}
	wantArgv := []string{"/usr/local/sbin/myrunner-run-job", "encoded-jit-for-" + runner}
	if argv := h.runtime.argv(runner); !slices.Equal(argv, wantArgv) {
		t.Errorf("VM ran %q, want only the JIT config passed in: %q", argv, wantArgv)
	}
}

func TestVMIsDestroyedWhenTheRunnerExitsAfterTheJob(t *testing.T) {
	for _, result := range []string{"succeeded", "failed", "canceled"} {
		t.Run(result, func(t *testing.T) {
			h := start(t, canaryConfig())
			h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Assigned: []myrunner.Job{canaryJob("")}})
			runner := runnerFrom(h.expect("jit ", "create ", "run ")[0])
			job := canaryJob(runner)
			h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{job}})
			h.clock.advance(90 * time.Second)

			job.Result = result
			h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(0), Completed: []myrunner.Job{job}})
			h.runtime.exit(runner, 0)

			h.expect("destroy " + runner)
			h.expectQuiet()
			h.logs.wait(t, "VM destroyed")
			for _, msg := range []string{"job accepted", "VM started", "job started", "job finished", "VM destroyed"} {
				entry := h.logs.find(t, msg)
				if msg != "job accepted" && entry["runner"] != runner {
					t.Errorf("%q logged runner %v, want %s", msg, entry["runner"], runner)
				}
				if msg != "VM started" && entry["job_id"] != "job-1" {
					t.Errorf("%q logged job_id %v", msg, entry["job_id"])
				}
			}
			if r := h.logs.find(t, "job finished")["result"]; r != result {
				t.Errorf("job finished result %v, want %s", r, result)
			}
			if d := h.logs.find(t, "VM destroyed")["duration"]; d != "1m30s" {
				t.Errorf("VM destroyed duration %v, want 1m30s", d)
			}
		})
	}
}

func TestJobStartedLogsHowLongTheJobWasQueuedUsingTheQueueTimeFromItsAssignment(t *testing.T) {
	h := start(t, canaryConfig())
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Assigned: []myrunner.Job{canaryJob("")}})
	runner := runnerFrom(h.expect("jit ", "create ", "run ")[0])
	started := myrunner.Job{ID: "job-1", RunnerName: runner}
	h.clock.advance(5 * time.Second)

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{started}})

	h.logs.wait(t, "job started")
	if q := h.logs.find(t, "job started")["queued_for"]; q != "15s" {
		t.Errorf("job started queued_for %v, want 15s from queue time to the started message", q)
	}
}

func TestJobStartedOmitsTheQueueTimeWhenItIsUnknown(t *testing.T) {
	h := start(t, canaryConfig())
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	runner := runnerFrom(h.expect("jit ", "create ", "run ")[0])

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{{ID: "job-1", RunnerName: runner}}})

	h.logs.wait(t, "job started")
	if q, ok := h.logs.find(t, "job started")["queued_for"]; ok {
		t.Errorf("job started queued_for %v, want it left out", q)
	}
}

func TestJobCancelledBeforeARunnerPicksItUpDestroysTheIdleVM(t *testing.T) {
	h := start(t, canaryConfig())
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Assigned: []myrunner.Job{canaryJob("")}})
	runner := runnerFrom(h.expect("jit ", "create ", "run ")[0])
	cancelled := canaryJob("")
	cancelled.Result = "canceled"

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(0), Completed: []myrunner.Job{cancelled}})

	h.expect("destroy "+runner, "remove-runner ")
	h.expectQuiet()
}

func TestCancelledJobsVMIsDestroyedEvenIfTheRunnerHangs(t *testing.T) {
	h := start(t, canaryConfig())
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	runner := runnerFrom(h.expect("jit ", "create ", "run ")[0])
	job := canaryJob(runner)
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{job}})

	job.Result = "canceled"
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(0), Completed: []myrunner.Job{job}})
	h.expectQuiet()
	h.clock.advance(myrunner.RunnerExitGrace)

	h.expect("destroy " + runner)
}

func TestVMThatFailsToStartIsDestroyedAndItsRunnerUnregistered(t *testing.T) {
	h := start(t, canaryConfig())
	h.runtime.failCreate(errors.New("boot failed"))

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	got := h.expect("jit ", "create ")
	runner := runnerFrom(got[0])

	rest := h.expect("destroy "+runner, "remove-runner ")
	if rest[1] != "remove-runner "+h.scaleSet("myrunner-canary").runnerID(runner) {
		t.Errorf("removed %q, want the runner registered for %s", rest[1], runner)
	}
	h.logs.wait(t, "VM failed to start")
}

func TestRunnerThatExitsWithoutAJobIsUnregistered(t *testing.T) {
	h := start(t, canaryConfig())
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	runner := runnerFrom(h.expect("jit ", "create ", "run ")[0])

	h.runtime.exit(runner, 1)

	h.expect("destroy "+runner, "remove-runner "+h.scaleSet("myrunner-canary").runnerID(runner))
}

func TestAScaleSetRunsOneJobAtATime(t *testing.T) {
	h := start(t, canaryConfig())

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(3)})
	h.expect("jit ", "create ", "run ")
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(3)})

	h.expectQuiet()
	if max := h.scaleSet("myrunner-canary").maxRunners(); max != 1 {
		t.Errorf("listened with max runners %d, want 1", max)
	}
}

func TestQueuedJobGetsARunnerOnTheNextPollAfterThePreviousVMIsGone(t *testing.T) {
	h := start(t, canaryConfig())
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(2)})
	first := runnerFrom(h.expect("jit ", "create ", "run ")[0])

	h.runtime.exit(first, 0)
	h.expect("destroy "+first, "remove-runner ")
	h.deliver("myrunner-canary", myrunner.Message{})

	second := runnerFrom(h.expect("jit ", "create ", "run ")[0])
	if second == first {
		t.Fatal("reused the runner name")
	}
}

func TestShutdownDestroysTheRunningVM(t *testing.T) {
	h := start(t, canaryConfig())
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	runner := runnerFrom(h.expect("jit ", "create ", "run ")[0])

	h.cancel()

	h.expect("destroy " + runner)
	select {
	case <-h.done:
		if !errors.Is(h.runErr, context.Canceled) {
			t.Fatalf("Run returned %v", h.runErr)
		}
	case <-time.After(waitTimeout):
		t.Fatal("Run did not return")
	}
}

func TestEveryConfiguredScaleSetIsRegistered(t *testing.T) {
	cfg := canaryConfig()
	cfg.ScaleSets = append(cfg.ScaleSets, myrunner.ScaleSetConfig{Name: "dahuki-labs", URL: "https://github.com/dahuki-labs", InstallationID: 188713248, RunnerGroup: "Default", Docker: true})
	h := start(t, cfg)

	h.deliver("myrunner-canary", myrunner.Message{})
	h.deliver("dahuki-labs", myrunner.Message{Statistics: assigned(1)})
	runner := runnerFrom(h.expect("jit dahuki-labs ", "create ", "run ")[0])

	if registered := h.github.registeredConfigs(); !slices.Equal(registered, cfg.ScaleSets) && !slices.Equal(registered, []myrunner.ScaleSetConfig{cfg.ScaleSets[1], cfg.ScaleSets[0]}) {
		t.Errorf("registered %+v, want %+v", registered, cfg.ScaleSets)
	}
	if !h.runtime.spec(runner).Docker {
		t.Error("the Docker-enabled scale set's VM was created without Docker")
	}
}

func TestListenerThatFailsIsRestartedAfterABackoff(t *testing.T) {
	h := start(t, canaryConfig())
	ss := h.scaleSet("myrunner-canary")
	ss.failListen(errors.New("session conflict"))
	h.expectQuiet()

	h.clock.advance(myrunner.ListenRetryDelay)

	h.expect("listen myrunner-canary")
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	h.expect("jit ")
}

type fakeGitHub struct {
	events    chan string
	scaleSets map[string]*fakeScaleSet

	mu         sync.Mutex
	registered []myrunner.ScaleSetConfig
}

func (g *fakeGitHub) ScaleSet(_ context.Context, cfg myrunner.ScaleSetConfig) (myrunner.ScaleSet, error) {
	g.mu.Lock()
	g.registered = append(g.registered, cfg)
	g.mu.Unlock()
	return g.scaleSets[cfg.Name], nil
}

func (g *fakeGitHub) registeredConfigs() []myrunner.ScaleSetConfig {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.registered)
}

type fakeScaleSet struct {
	name     string
	events   chan string
	messages chan myrunner.Message

	mu        sync.Mutex
	max       int
	runnerIDs map[string]int64
	listenErr chan error
}

func (s *fakeScaleSet) Listen(ctx context.Context, maxRunners int, handle func(context.Context, myrunner.Message) error) error {
	s.mu.Lock()
	s.max = maxRunners
	if s.listenErr == nil {
		s.listenErr = make(chan error, 1)
	}
	listenErr := s.listenErr
	s.mu.Unlock()
	s.events <- "listen " + s.name
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-listenErr:
			return err
		case msg := <-s.messages:
			if err := handle(ctx, msg); err != nil {
				return err
			}
		}
	}
}

func (s *fakeScaleSet) failListen(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listenErr <- err
}

func (s *fakeScaleSet) JITConfig(_ context.Context, runnerName string) (myrunner.JITConfig, error) {
	s.mu.Lock()
	if s.runnerIDs == nil {
		s.runnerIDs = map[string]int64{}
	}
	id := int64(len(s.runnerIDs) + 100)
	s.runnerIDs[runnerName] = id
	s.mu.Unlock()
	s.events <- "jit " + s.name + " " + runnerName
	return myrunner.JITConfig{RunnerID: id, Encoded: "encoded-jit-for-" + runnerName}, nil
}

func (s *fakeScaleSet) RemoveRunner(_ context.Context, runnerID int64) error {
	s.events <- fmt.Sprintf("remove-runner %d", runnerID)
	return nil
}

func (s *fakeScaleSet) runnerID(runnerName string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprint(s.runnerIDs[runnerName])
}

func (s *fakeScaleSet) maxRunners() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.max
}

type fakeRuntime struct {
	events chan string

	mu        sync.Mutex
	createErr error
	specs     map[string]vmruntime.Spec
	argvs     map[string][]string
	runs      map[string]chan int
}

func (r *fakeRuntime) Create(_ context.Context, spec vmruntime.Spec) (vmruntime.VM, error) {
	r.mu.Lock()
	if r.specs == nil {
		r.specs = map[string]vmruntime.Spec{}
	}
	r.specs[spec.Name] = spec
	r.runs[spec.Name] = make(chan int, 1)
	err := r.createErr
	r.mu.Unlock()
	r.events <- "create " + spec.Name
	if err != nil {
		return vmruntime.VM{}, err
	}
	return vmruntime.VM{Name: spec.Name}, nil
}

func (r *fakeRuntime) Run(ctx context.Context, vm vmruntime.VM, argv ...string) (vmruntime.Result, error) {
	r.mu.Lock()
	if r.argvs == nil {
		r.argvs = map[string][]string{}
	}
	r.argvs[vm.Name] = argv
	exit := r.runs[vm.Name]
	r.mu.Unlock()
	r.events <- "run " + vm.Name
	select {
	case code := <-exit:
		return vmruntime.Result{ExitCode: code}, nil
	case <-ctx.Done():
		return vmruntime.Result{}, ctx.Err()
	}
}

func (r *fakeRuntime) Destroy(_ context.Context, vm vmruntime.VM) error {
	r.events <- "destroy " + vm.Name
	return nil
}

func (r *fakeRuntime) Leftovers(context.Context) ([]vmruntime.VM, error) { return nil, nil }
func (r *fakeRuntime) Prune(context.Context) error                       { return nil }
func (r *fakeRuntime) HostFreeBytes(context.Context) (int64, error)      { return 1 << 40, nil }

func (r *fakeRuntime) failCreate(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.createErr = err
}

func (r *fakeRuntime) exit(name string, code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs[name] <- code
}

func (r *fakeRuntime) spec(name string) vmruntime.Spec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.specs[name]
}

func (r *fakeRuntime) argv(name string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.argvs[name]
}

type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []waiter
}

type waiter struct {
	at time.Time
	ch chan time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.waiters = append(c.waiters, waiter{at: c.now.Add(d), ch: ch})
	return ch
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	var pending []waiter
	for _, w := range c.waiters {
		if w.at.After(c.now) {
			pending = append(pending, w)
			continue
		}
		w.ch <- c.now
	}
	c.waiters = pending
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) entries() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(b.buf.String()), "\n") {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil {
			out = append(out, entry)
		}
	}
	return out
}

func (b *syncBuffer) lookup(msg string) map[string]any {
	for _, entry := range b.entries() {
		if entry["msg"] == msg {
			return entry
		}
	}
	return nil
}

func (b *syncBuffer) wait(t *testing.T, msg string) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for b.lookup(msg) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("no %q log entry in:\n%s", msg, b.buf.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (b *syncBuffer) find(t *testing.T, msg string) map[string]any {
	t.Helper()
	entry := b.lookup(msg)
	if entry == nil {
		t.Fatalf("no %q log entry in:\n%s", msg, b.buf.String())
	}
	return entry
}
