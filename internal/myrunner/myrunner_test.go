package myrunner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/myrunner"
	"github.com/sifatulrabbi/myrunner/internal/vmruntime"
)

const (
	waitTimeout = 5 * time.Second
	longEnough  = time.Hour
)

type harness struct {
	t       *testing.T
	cfg     myrunner.Config
	events  chan string
	github  *fakeGitHub
	runtime *fakeRuntime
	clock   *fakeClock
	logs    *syncBuffer
	daemon  *myrunner.Daemon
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

func start(t *testing.T, cfg myrunner.Config, arrange ...func(*harness)) *harness {
	t.Helper()
	events := make(chan string, 100)
	h := &harness{
		t:       t,
		cfg:     cfg,
		events:  events,
		github:  &fakeGitHub{events: events, scaleSets: map[string]*fakeScaleSet{}},
		runtime: &fakeRuntime{events: events, runs: map[string]chan vmruntime.Result{}, free: 1 << 40},
		clock:   &fakeClock{now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)},
		logs:    &syncBuffer{},
		done:    make(chan struct{}),
	}
	for _, s := range cfg.ScaleSets {
		h.github.scaleSets[s.Name] = &fakeScaleSet{name: s.Name, events: events, messages: make(chan delivery)}
	}
	for _, a := range arrange {
		a(h)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.daemon = myrunner.New(cfg, myrunner.Deps{
		GitHub: h.github,
		VMs:    h.runtime,
		Clock:  h.clock,
		Logger: slog.New(slog.NewJSONHandler(h.logs, nil)),
	})
	go func() {
		h.runErr = h.daemon.Run(ctx)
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
	return h
}

func startListening(t *testing.T, cfg myrunner.Config, arrange ...func(*harness)) *harness {
	t.Helper()
	h := start(t, cfg, arrange...)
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
	h.waitHandled(name, h.send(name, delivery{msg: msg, handled: make(chan struct{})}))
}

func (h *harness) deliverDuringShutdown(name string, msg myrunner.Message) {
	h.t.Helper()
	d := h.send(name, delivery{msg: msg, handled: make(chan struct{}), afterShutdown: true})
	h.cancel()
	h.waitHandled(name, d)
}

func (h *harness) send(name string, d delivery) delivery {
	h.t.Helper()
	select {
	case h.scaleSet(name).messages <- d:
	case <-time.After(waitTimeout):
		h.t.Fatalf("scale set %s is not listening", name)
	}
	return d
}

func (h *harness) waitHandled(name string, d delivery) {
	h.t.Helper()
	select {
	case <-d.handled:
	case <-time.After(waitTimeout):
		h.t.Fatalf("scale set %s did not finish handling the message", name)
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

func (h *harness) advancePastNextWait() {
	h.t.Helper()
	h.clock.waitForWaiter(h.t)
	h.clock.advance(longEnough)
}

func (h *harness) runnerAssigned() string {
	h.t.Helper()
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Assigned: []myrunner.Job{canaryJob("")}})
	return runnerFrom(h.expect("jit ", "create ", "run ")[0])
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

func TestAssignedJobRunsInAFreshVMThatReceivesOnlyTheJITConfigOnStdin(t *testing.T) {
	h := startListening(t, canaryConfig())

	runner := h.runnerAssigned()

	if !strings.HasPrefix(runner, "myrunner-canary-") {
		t.Errorf("runner name %q should start with the scale set name", runner)
	}
	if longest := myrunner.LongestRunnerName("myrunner-canary"); len(runner) != len(longest) {
		t.Errorf("runner name %q is not as long as %q, the name checked against the VM runtime at startup", runner, longest)
	}
	spec := h.runtime.spec(runner)
	if spec.Name != runner || spec.CPUs != 1 || spec.MemoryMiB != 2048 || spec.Docker || spec.DialEgress == nil {
		t.Errorf("VM spec %+v, want %s with 1 CPU, 2048 MiB, no Docker and a way to the egress proxy", spec, runner)
	}
	if argv := h.runtime.argv(runner); !slices.Equal(argv, []string{"/usr/local/sbin/myrunner-run-job"}) {
		t.Errorf("VM ran %q, want run-job with no arguments so the JIT config stays out of host process listings", argv)
	}
	if stdin := h.runtime.stdin(runner); stdin != "encoded-jit-for-"+runner {
		t.Errorf("VM got stdin %q, want only the JIT config", stdin)
	}
}

func TestPrivateReposOnlyScaleSetHooksTheGateThatRefusesPublicRepos(t *testing.T) {
	cfg := canaryConfig()
	cfg.ScaleSets[0].PrivateReposOnly = true
	h := startListening(t, cfg)

	runner := h.runnerAssigned()

	if argv := h.runtime.argv(runner); !slices.Equal(argv, []string{"/usr/local/sbin/myrunner-run-job", "--private-repos-only"}) {
		t.Errorf("VM ran %q, want run-job with --private-repos-only", argv)
	}
}

func TestVMIsDestroyedWhenTheRunnerExitsAfterTheJob(t *testing.T) {
	for _, result := range []string{"succeeded", "failed", "canceled"} {
		t.Run(result, func(t *testing.T) {
			h := startListening(t, canaryConfig())
			runner := h.runnerAssigned()
			job := canaryJob(runner)
			h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{job}})
			h.clock.advance(90 * time.Second)

			job.Result = result
			h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(0), Completed: []myrunner.Job{job}})
			h.runtime.exit(runner, 0, "")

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

func TestRunnerThatExitsNonZeroLogsTheTailOfItsOutput(t *testing.T) {
	h := startListening(t, canaryConfig())
	runner := h.runnerAssigned()
	var output strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&output, "runner line %d\n", i)
	}

	h.runtime.exit(runner, 3, output.String())

	h.expect("destroy " + runner)
	h.logs.wait(t, "runner exited with an error")
	entry := h.logs.find(t, "runner exited with an error")
	tail, _ := entry["output_tail"].(string)
	if entry["exit_code"] != float64(3) || !strings.Contains(tail, "runner line 200") || strings.Contains(tail, "runner line 1\n") {
		t.Errorf("logged %v, want exit code 3 and only the tail of the output", entry)
	}
}

func TestRunnerRejectedForADeprecatedVersionLogsThatTheBaseImageNeedsUpgrading(t *testing.T) {
	h := startListening(t, canaryConfig())
	runner := h.runnerAssigned()

	h.runtime.exit(runner, 7, "An error occurred: Runner version v2.300.0 is deprecated and cannot receive messages.\n")

	h.expect("destroy " + runner)
	h.logs.wait(t, "GitHub rejected the runner version in the base image; install a release with a newer runner")
	entry := h.logs.find(t, "GitHub rejected the runner version in the base image; install a release with a newer runner")
	if entry["level"] != "ERROR" || !strings.Contains(entry["output_tail"].(string), "deprecated") {
		t.Errorf("logged %v, want an error carrying the runner's own message", entry)
	}
}

func TestJobStartedLogsHowLongTheJobWasQueuedUsingTheQueueTimeFromItsAssignment(t *testing.T) {
	h := startListening(t, canaryConfig())
	runner := h.runnerAssigned()
	started := myrunner.Job{ID: "job-1", RunnerName: runner}
	h.clock.advance(5 * time.Second)

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{started}})

	h.logs.wait(t, "job started")
	if q := h.logs.find(t, "job started")["queued_for"]; q != "15s" {
		t.Errorf("job started queued_for %v, want 15s from queue time to the started message", q)
	}
}

func TestJobStartedOmitsTheQueueTimeWhenItIsUnknown(t *testing.T) {
	h := startListening(t, canaryConfig())
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	runner := runnerFrom(h.expect("jit ", "create ", "run ")[0])

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{{ID: "job-1", RunnerName: runner}}})

	h.logs.wait(t, "job started")
	if q, ok := h.logs.find(t, "job started")["queued_for"]; ok {
		t.Errorf("job started queued_for %v, want it left out", q)
	}
}

func cancelledBeforePickup() myrunner.Message {
	cancelled := canaryJob("")
	cancelled.Result = "canceled"
	return myrunner.Message{Statistics: assigned(0), Completed: []myrunner.Job{cancelled}}
}

func TestJobCancelledBeforeARunnerPicksItUpDeregistersTheIdleRunnerThenDestroysItsVM(t *testing.T) {
	h := startListening(t, canaryConfig())
	runner := h.runnerAssigned()

	h.deliver("myrunner-canary", cancelledBeforePickup())

	h.expect("remove-runner "+h.scaleSet("myrunner-canary").runnerID(runner), "destroy "+runner)
	h.expectQuiet()
}

func TestIdleRunnerThatGitHubSaysIsBusyKeepsRunning(t *testing.T) {
	h := startListening(t, canaryConfig())
	runner := h.runnerAssigned()
	h.scaleSet("myrunner-canary").failRemove(fmt.Errorf("remove runner: %w", myrunner.ErrRunnerBusy))

	h.deliver("myrunner-canary", cancelledBeforePickup())
	h.expect("remove-runner ")
	h.logs.wait(t, "idle runner picked up a job, keeping it")
	h.expectQuiet()

	job := canaryJob(runner)
	job.Result = "succeeded"
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(0), Started: []myrunner.Job{job}, Completed: []myrunner.Job{job}})
	h.runtime.exit(runner, 0, "")
	h.expect("destroy " + runner)
	h.expectQuiet()
}

func TestRunnerThatGitHubSaysIsBusyIsNotUnregisteredWhenItExitsBeforeItsJobIsReported(t *testing.T) {
	h := startListening(t, canaryConfig())
	runner := h.runnerAssigned()
	h.scaleSet("myrunner-canary").failRemove(fmt.Errorf("remove runner: %w", myrunner.ErrRunnerBusy))
	h.deliver("myrunner-canary", cancelledBeforePickup())
	h.expect("remove-runner ")
	h.logs.wait(t, "idle runner picked up a job, keeping it")

	h.runtime.exit(runner, 0, "")

	h.expect("destroy " + runner)
	h.expectQuiet()
}

func TestIdleRunnerIsLeftRunningWhenDeregistrationFails(t *testing.T) {
	h := startListening(t, canaryConfig())
	h.runnerAssigned()
	h.scaleSet("myrunner-canary").failRemove(errors.New("GitHub is down"))

	h.deliver("myrunner-canary", cancelledBeforePickup())

	h.expect("remove-runner ")
	h.expectQuiet()
}

func TestCancelledJobsVMIsDestroyedEvenIfTheRunnerHangs(t *testing.T) {
	h := startListening(t, canaryConfig())
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	runner := runnerFrom(h.expect("jit ", "create ", "run ")[0])
	job := canaryJob(runner)
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{job}})

	job.Result = "canceled"
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(0), Completed: []myrunner.Job{job}})
	h.expectQuiet()
	h.advancePastNextWait()

	h.expect("destroy " + runner)
}

func TestVMThatFailsToStartIsDestroyedAndItsRunnerUnregistered(t *testing.T) {
	h := startListening(t, canaryConfig())
	h.runtime.failNextCreate(errors.New("boot failed"))

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	got := h.expect("jit ", "create ")
	runner := runnerFrom(got[0])

	rest := h.expect("destroy "+runner, "remove-runner ")
	if rest[1] != "remove-runner "+h.scaleSet("myrunner-canary").runnerID(runner) {
		t.Errorf("removed %q, want the runner registered for %s", rest[1], runner)
	}
	h.logs.wait(t, "VM failed to start")
}

func TestAVMThatFailsToStartIsRetriedAfterABackoffNotAtOnce(t *testing.T) {
	h := startListening(t, canaryConfig())
	h.runtime.failNextCreate(errors.New("container system not started"))

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	runner := runnerFrom(h.expect("jit ", "create ")[0])
	h.expect("destroy "+runner, "remove-runner ")
	h.expectQuiet()

	h.advancePastNextWait()
	h.expect("jit ", "create ", "run ")
}

func TestAFailedJustInTimeConfigIsRetriedAfterABackoffNotAtOnce(t *testing.T) {
	h := startListening(t, canaryConfig())
	h.scaleSet("myrunner-canary").failNextJIT(errors.New("503 from GitHub"))

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	h.expect("jit ")
	h.expectQuiet()

	h.advancePastNextWait()
	h.expect("jit ", "create ", "run ")
}

func TestVMThatFailsToBeDestroyedIsRetriedAndKeepsItsSlotUntilItIsGone(t *testing.T) {
	h := startListening(t, canaryConfig())
	h.runtime.failDestroy(2)
	runner := h.runnerAssigned()

	h.runtime.exit(runner, 0, "")
	h.expect("destroy " + runner)
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	h.expectQuiet()

	h.advancePastNextWait()
	h.expect("destroy " + runner)
	h.advancePastNextWait()
	h.expect("destroy "+runner, "remove-runner ")
	h.logs.wait(t, "VM destroyed")

	h.deliver("myrunner-canary", myrunner.Message{})
	h.expect("jit ", "create ", "run ")
}

func TestRunnerThatExitsWithoutAJobIsUnregistered(t *testing.T) {
	h := startListening(t, canaryConfig())
	runner := h.runnerAssigned()

	h.runtime.exit(runner, 1, "")

	h.expect("destroy "+runner, "remove-runner "+h.scaleSet("myrunner-canary").runnerID(runner))
}

func TestAScaleSetRunsOneJobAtATime(t *testing.T) {
	h := startListening(t, canaryConfig())

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(3)})
	h.expect("jit ", "create ", "run ")
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(3)})

	h.expectQuiet()
	if max := h.scaleSet("myrunner-canary").maxRunners(); max != 1 {
		t.Errorf("listened with max runners %d, want 1", max)
	}
}

func TestShutdownDestroysTheRunningVMAndBoundsItsDeregistration(t *testing.T) {
	h := startListening(t, canaryConfig())
	runner := h.runnerAssigned()

	h.cancel()

	h.expect("destroy "+runner, "remove-runner ")
	select {
	case <-h.done:
		if !errors.Is(h.runErr, context.Canceled) {
			t.Fatalf("Run returned %v", h.runErr)
		}
	case <-time.After(waitTimeout):
		t.Fatal("Run did not return")
	}
	if d := h.scaleSet("myrunner-canary").lastRemoveDeadline(); d <= 0 || d > 30*time.Second {
		t.Errorf("deregistration on shutdown had %v left, want a short deadline so a service stop does not stall", d)
	}
}

func TestEveryConfiguredScaleSetIsRegistered(t *testing.T) {
	cfg := canaryConfig()
	cfg.ScaleSets = append(cfg.ScaleSets, myrunner.ScaleSetConfig{Name: "dahuki-labs", URL: "https://github.com/dahuki-labs", InstallationID: 188713248, RunnerGroup: "Default", Docker: true})
	h := startListening(t, cfg)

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

func TestScaleSetThatGitHubCannotRegisterAtStartupIsRetriedAfterABackoff(t *testing.T) {
	h := start(t, canaryConfig(), func(h *harness) { h.github.failLookups(1) })
	h.expect("lookup-failed myrunner-canary")
	h.expectQuiet()

	h.advancePastNextWait()

	h.expect("listen myrunner-canary")
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	h.expect("jit ")
}

func TestListenerThatFailsIsRestartedAfterABackoff(t *testing.T) {
	h := startListening(t, canaryConfig())
	ss := h.scaleSet("myrunner-canary")
	ss.failListen(errors.New("session conflict"))
	h.expectQuiet()

	h.advancePastNextWait()

	h.expect("listen myrunner-canary")
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	h.expect("jit ")
}

func threeScaleSets() myrunner.Config {
	cfg := canaryConfig()
	cfg.ScaleSets = nil
	for _, name := range []string{"set-a", "set-b", "set-c"} {
		cfg.ScaleSets = append(cfg.ScaleSets, myrunner.ScaleSetConfig{Name: name, URL: "https://github.com/sifatulrabbi/" + name, InstallationID: 188713100})
	}
	return cfg
}

func (h *harness) demand(scaleSet string, jobs int) {
	h.t.Helper()
	h.deliver(scaleSet, myrunner.Message{Statistics: assigned(jobs)})
}

func (h *harness) expectRunnerFor(scaleSet string) string {
	h.t.Helper()
	return runnerFrom(h.expect("jit "+scaleSet+" ", "create ", "run ")[0])
}

func (h *harness) finishJob(scaleSet, runner string, stillAssigned int) {
	h.t.Helper()
	job := myrunner.Job{ID: runner + "-job", Repository: "sifatulrabbi/" + scaleSet, RunnerName: runner, Result: "succeeded"}
	h.deliver(scaleSet, myrunner.Message{Statistics: assigned(stillAssigned), Started: []myrunner.Job{job}, Completed: []myrunner.Job{job}})
	h.runtime.exit(runner, 0, "")
	h.expect("destroy " + runner)
}

func TestOnlyOneJobRunsAtATimeAcrossScaleSets(t *testing.T) {
	h := startListening(t, threeScaleSets())
	h.demand("set-a", 1)
	a := h.expectRunnerFor("set-a")

	h.demand("set-b", 1)
	h.expectQuiet()

	h.finishJob("set-a", a, 0)
	h.expectRunnerFor("set-b")
}

func TestScaleSetsGetTheSlotInTheOrderTheirJobsWereAssigned(t *testing.T) {
	h := startListening(t, threeScaleSets())
	h.demand("set-a", 1)
	a := h.expectRunnerFor("set-a")
	h.demand("set-c", 1)
	h.demand("set-b", 1)
	h.expectQuiet()

	h.finishJob("set-a", a, 0)
	c := h.expectRunnerFor("set-c")
	h.finishJob("set-c", c, 0)
	h.expectRunnerFor("set-b")
}

func TestAScaleSetWithMoreQueuedJobsTakesTurnsWithAWaitingScaleSet(t *testing.T) {
	h := startListening(t, threeScaleSets())
	h.demand("set-a", 3)
	a := h.expectRunnerFor("set-a")
	h.demand("set-b", 1)

	h.finishJob("set-a", a, 2)
	b := h.expectRunnerFor("set-b")
	h.expectQuiet()

	h.finishJob("set-b", b, 0)
	h.expectRunnerFor("set-a")
}

func TestJobCancelledWhileWaitingForTheSlotGivesUpItsTurn(t *testing.T) {
	h := startListening(t, threeScaleSets())
	h.demand("set-a", 1)
	a := h.expectRunnerFor("set-a")
	h.demand("set-b", 1)

	h.demand("set-b", 0)
	h.finishJob("set-a", a, 0)
	h.expectQuiet()

	h.demand("set-b", 1)
	h.expectRunnerFor("set-b")
}

func TestNextJobOnTheSameScaleSetStartsAsSoonAsThePreviousVMIsGone(t *testing.T) {
	h := startListening(t, threeScaleSets())
	h.demand("set-a", 2)
	first := h.expectRunnerFor("set-a")

	h.finishJob("set-a", first, 1)

	if second := h.expectRunnerFor("set-a"); second == first {
		t.Fatal("reused the runner name")
	}
}

func TestScaleSetThatStopsWaitingAndAsksAgainGoesToTheBackOfTheQueue(t *testing.T) {
	h := startListening(t, threeScaleSets())
	h.demand("set-a", 1)
	a := h.expectRunnerFor("set-a")
	h.demand("set-b", 1)
	h.demand("set-c", 1)
	h.demand("set-b", 0)
	h.demand("set-b", 1)

	h.finishJob("set-a", a, 0)
	c := h.expectRunnerFor("set-c")
	h.finishJob("set-c", c, 0)
	h.expectRunnerFor("set-b")
}

func TestMessageHandledDuringShutdownStartsNoRunner(t *testing.T) {
	h := startListening(t, canaryConfig())

	h.deliverDuringShutdown("myrunner-canary", myrunner.Message{Statistics: assigned(1)})

	h.expectQuiet()
}

func TestShutdownDoesNotHandTheSlotToAWaitingScaleSet(t *testing.T) {
	h := startListening(t, threeScaleSets())
	h.demand("set-a", 1)
	a := h.expectRunnerFor("set-a")
	h.demand("set-b", 1)

	h.cancel()

	h.expect("destroy "+a, "remove-runner ")
	h.expectQuiet()
}

func TestStartupDestroysLeftoverVMsRemovesTheirRunnersAndPrunesBeforeListening(t *testing.T) {
	h := start(t, canaryConfig(), func(h *harness) {
		h.runtime.leaveOver("myrunner-canary-0a1b2c3d")
	})

	h.expect(
		"destroy myrunner-canary-0a1b2c3d",
		"remove-runner-named myrunner-canary-0a1b2c3d",
		"listen myrunner-canary",
	)
	h.expectQuiet()
	if n := h.runtime.prunes(); n != 1 {
		t.Errorf("pruned %d times before listening, want once", n)
	}
	h.logs.wait(t, "leftover VM destroyed")
}

func TestStartupLeavesVMsOfOtherScaleSetsAlone(t *testing.T) {
	h := start(t, canaryConfig(), func(h *harness) {
		h.runtime.leaveOver("myrunner-canary-docker-0a1b2c3d", "myrunner-canary-nodock", "retired-set-deadbeef")
	})

	h.expect("listen myrunner-canary")
	h.expectQuiet()
	if entry := h.logs.find(t, "leaving a VM of no configured scale set alone"); entry["vm"] != "myrunner-canary-docker-0a1b2c3d" {
		t.Errorf("logged %v first, want the first unknown VM", entry)
	}
}

func TestLeftoverVMThatCannotBeDestroyedIsRetriedBeforeListening(t *testing.T) {
	h := start(t, canaryConfig(), func(h *harness) {
		h.runtime.leaveOver("myrunner-canary-0a1b2c3d")
		h.runtime.failDestroy(1)
	})
	h.expect("destroy myrunner-canary-0a1b2c3d")
	h.logs.wait(t, "destroying a leftover VM failed, retrying before listening for jobs")
	h.expectQuiet()

	h.advancePastNextWait()

	h.expect("destroy myrunner-canary-0a1b2c3d", "remove-runner-named myrunner-canary-0a1b2c3d", "listen myrunner-canary")
}

func TestLeftoverVMsThatCannotBeListedAreRetriedBeforeListening(t *testing.T) {
	h := start(t, canaryConfig(), func(h *harness) {
		h.runtime.leaveOver("myrunner-canary-0a1b2c3d")
		h.runtime.failLeftovers(1)
	})
	h.logs.wait(t, "listing leftover VMs failed, retrying before listening for jobs")
	h.expectQuiet()

	h.advancePastNextWait()

	h.expect("destroy myrunner-canary-0a1b2c3d", "remove-runner-named myrunner-canary-0a1b2c3d", "listen myrunner-canary")
}

func TestStopDuringStartupCleanupRetriesStopsMyrunnerWithoutListening(t *testing.T) {
	h := start(t, canaryConfig(), func(h *harness) {
		h.runtime.leaveOver("myrunner-canary-0a1b2c3d")
		h.runtime.failDestroy(1)
	})
	h.expect("destroy myrunner-canary-0a1b2c3d")
	h.clock.waitForWaiter(t)

	h.cancel()

	select {
	case <-h.done:
	case <-time.After(waitTimeout):
		t.Fatal("Run did not return after cancel")
	}
	h.expectQuiet()
}

func TestPruneLeavesVMsOfOtherScaleSetsAlone(t *testing.T) {
	h := startListening(t, canaryConfig(), func(h *harness) {
		h.runtime.stoppedVMs("myrunner-canary-0a1b2c3d", "another-set-0a1b2c3d", "myrunner-canary-notours")
	})

	if got := h.runtime.prunedNames(); !slices.Equal(got, []string{"myrunner-canary-0a1b2c3d"}) {
		t.Errorf("pruned %q, want only the VM of a configured scale set", got)
	}
}

func TestRuntimeIsPrunedAfterEveryJobBeforeTheNextOneStarts(t *testing.T) {
	h := startListening(t, threeScaleSets())
	h.demand("set-a", 1)
	a := h.expectRunnerFor("set-a")
	h.demand("set-b", 1)

	h.finishJob("set-a", a, 0)
	h.expectRunnerFor("set-b")

	if n := h.runtime.prunes(); n != 2 {
		t.Errorf("pruned %d times, want once at startup and once after the first job", n)
	}
}

const diskFloor = 30 << 30

func diskGuarded(cfg myrunner.Config) myrunner.Config {
	cfg.Disk = myrunner.DiskConfig{MinFreeBytes: diskFloor, CheckEvery: time.Second}
	return cfg
}

func TestJobWaitsWithoutARunnerWhileFreeDiskSpaceIsBelowTheFloorAndStartsOnceItIsBack(t *testing.T) {
	h := startListening(t, diskGuarded(canaryConfig()))
	h.runtime.setFree(diskFloor-1, nil)

	h.demand("myrunner-canary", 1)
	h.logs.wait(t, "not enough free disk space, job waits")
	h.expectQuiet()
	h.advancePastNextWait()
	h.clock.waitForWaiter(t)
	h.expectQuiet()

	h.runtime.setFree(diskFloor, nil)
	h.advancePastNextWait()
	h.expectRunnerFor("myrunner-canary")
	entry := h.logs.find(t, "not enough free disk space, job waits")
	if entry["free_bytes"] != float64(diskFloor-1) || entry["min_free_bytes"] != float64(diskFloor) {
		t.Errorf("logged %v, want the free space and the floor", entry)
	}
}

func TestJobCancelledWhileWaitingForDiskSpaceGivesUpTheSlot(t *testing.T) {
	h := startListening(t, diskGuarded(threeScaleSets()))
	h.runtime.setFree(diskFloor-1, nil)
	h.demand("set-a", 1)
	h.logs.wait(t, "not enough free disk space, job waits")

	h.demand("set-a", 0)
	h.runtime.setFree(diskFloor, nil)
	h.demand("set-b", 1)

	h.expectRunnerFor("set-b")
}

func TestVMIsDestroyedWhenFreeDiskSpaceFallsBelowTheFloorDuringItsJob(t *testing.T) {
	h := startListening(t, diskGuarded(canaryConfig()))
	runner := h.runnerAssigned()
	job := canaryJob(runner)
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{job}})
	h.advancePastNextWait()
	h.clock.waitForWaiter(t)
	h.expectQuiet()

	h.runtime.setFree(diskFloor-1, nil)
	h.advancePastNextWait()

	h.expect("destroy "+runner, "cancel-run ")
	h.expectQuiet()
	entry := h.logs.find(t, "free disk space fell below the floor, destroying the VM")
	if entry["job_id"] != "job-1" || entry["runner"] != runner || entry["free_bytes"] != float64(diskFloor-1) {
		t.Errorf("logged %v, want the job, its runner and the free space", entry)
	}
}

func TestDiskProbeThatFailsDoesNotHoldOrKillJobs(t *testing.T) {
	h := startListening(t, diskGuarded(canaryConfig()))
	h.runtime.setFree(0, errors.New("container system status failed"))

	runner := h.runnerAssigned()
	h.advancePastNextWait()

	h.expectQuiet()
	h.logs.wait(t, "checking free disk space failed")
	h.runtime.exit(runner, 0, "")
	h.expect("destroy " + runner)
}

func (h *harness) guardDestroys(runner string) {
	h.t.Helper()
	h.advancePastNextWait()
	h.clock.waitForWaiter(h.t)
	h.runtime.dipBelowFloorOnce()
	h.advancePastNextWait()
	h.expect("destroy " + runner)
}

func TestGuardDestroyedVMWithAKnownJobGetsItsWorkflowRunCancelled(t *testing.T) {
	h := startListening(t, diskGuarded(canaryConfig()))
	runner := h.runnerAssigned()
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{canaryJob(runner)}})

	h.guardDestroys(runner)

	h.expect("cancel-run sifatulrabbi/myrunner-canary 42")
	h.logs.wait(t, "workflow run of a destroyed VM cancelled")
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(0), Completed: []myrunner.Job{canaryJob(runner)}})
	h.clock.advance(longEnough)
	h.expectQuiet()
}

func TestJobReportedStartedWhileItsGuardDestroyedVMIsStillBeingCleanedUpGetsItsRunCancelled(t *testing.T) {
	h := startListening(t, diskGuarded(canaryConfig()))
	runner := h.runnerAssigned()
	hold := h.runtime.holdNextPrune()
	h.guardDestroys(runner)
	h.expect("remove-runner ")
	select {
	case <-hold.entered:
	case <-time.After(waitTimeout):
		t.Fatal("the destroyed VM was never pruned")
	}

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{canaryJob(runner)}})

	h.expect("cancel-run sifatulrabbi/myrunner-canary 42")
	close(hold.release)
	h.expectQuiet()
}

func TestDeadJobStopsHoldingBackRunnersOnceANewMessageSessionStarts(t *testing.T) {
	h := startListening(t, diskGuarded(canaryConfig()))
	ss := h.scaleSet("myrunner-canary")
	ss.failCancel(myrunner.ErrActionsWriteMissing)
	runner := h.runnerAssigned()
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{canaryJob(runner)}})
	h.guardDestroys(runner)
	h.expect("cancel-run ")
	h.logs.wait(t, "cancelling the workflow run of a destroyed VM failed")
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})
	h.expectQuiet()

	ss.failListen(errors.New("message session expired"))
	h.advancePastNextWait()
	h.expect("listen myrunner-canary")
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})

	h.expect("jit ")
}

func TestDiskProbeThatKeepsFailingIsReportedOnceAndSoIsItsRecovery(t *testing.T) {
	h := startListening(t, diskGuarded(canaryConfig()))
	h.runtime.setFree(0, errors.New("container system status failed"))
	h.runnerAssigned()
	h.advancePastNextWait()
	h.advancePastNextWait()

	h.runtime.setFree(1<<40, nil)
	h.advancePastNextWait()

	h.logs.wait(t, "checking free disk space works again")
	if n := h.logs.count("checking free disk space failed"); n != 1 {
		t.Errorf("warned %d times about the failing disk probe, want once", n)
	}
}

func TestLeftoverVMWhoseJobGitHubReportsAfterStartupGetsItsWorkflowRunCancelled(t *testing.T) {
	h := start(t, canaryConfig(), func(h *harness) {
		h.runtime.leaveOver("myrunner-canary-0a1b2c3d")
	})
	h.expect("destroy myrunner-canary-0a1b2c3d", "remove-runner-named myrunner-canary-0a1b2c3d", "listen myrunner-canary")

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{canaryJob("myrunner-canary-0a1b2c3d")}})

	h.expect("cancel-run sifatulrabbi/myrunner-canary 42")
	h.expectQuiet()
}

func TestWorkflowRunStillInProgressAfterItsCancelIsForceCancelled(t *testing.T) {
	h := startListening(t, diskGuarded(canaryConfig()))
	runner := h.runnerAssigned()
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{canaryJob(runner)}})
	h.guardDestroys(runner)
	h.expect("cancel-run sifatulrabbi/myrunner-canary 42")

	h.advancePastNextWait()

	h.expect("force-cancel-run sifatulrabbi/myrunner-canary 42")
}

func TestRunnerAppWithoutActionsWriteIsToldSoAndMyrunnerCarriesOn(t *testing.T) {
	h := startListening(t, diskGuarded(canaryConfig()))
	h.scaleSet("myrunner-canary").failCancel(myrunner.ErrActionsWriteMissing)
	runner := h.runnerAssigned()
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{canaryJob(runner)}})
	h.guardDestroys(runner)

	h.expect("cancel-run sifatulrabbi/myrunner-canary 42")
	h.logs.wait(t, "cancelling the workflow run of a destroyed VM failed")
	if entry := h.logs.find(t, "cancelling the workflow run of a destroyed VM failed"); !strings.Contains(fmt.Sprint(entry["err"]), "actions: write") {
		t.Errorf("logged %v, want the missing permission named", entry)
	}
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(2)})
	h.expectRunnerFor("myrunner-canary")
}

func TestJobOfADestroyedVMDoesNotStartAReplacementRunner(t *testing.T) {
	h := startListening(t, diskGuarded(canaryConfig()))
	runner := h.runnerAssigned()
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{canaryJob(runner)}})
	h.guardDestroys(runner)
	h.expect("cancel-run ")

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})

	h.expectQuiet()
}

func TestJobOfAGuardDestroyedVMReportedLaterGetsItsRunCancelledAndStopsTheReplacementRunner(t *testing.T) {
	h := startListening(t, diskGuarded(canaryConfig()))
	runner := h.runnerAssigned()
	h.guardDestroys(runner)
	h.expect("remove-runner ")
	replacement := h.expectRunnerFor("myrunner-canary")

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{canaryJob(runner)}})

	got := h.expect("", "", "")
	slices.Sort(got)
	want := []string{"cancel-run sifatulrabbi/myrunner-canary 42", "destroy " + replacement, "remove-runner " + h.scaleSet("myrunner-canary").runnerID(replacement)}
	if !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	entry := h.logs.find(t, "job ran on a VM myrunner destroyed, cancelling its workflow run")
	if entry["job_id"] != "job-1" || entry["workflow_run_id"] != float64(42) || entry["runner"] != runner {
		t.Errorf("logged %v, want the job, its workflow run and the runner", entry)
	}
}

func TestLeftoverWithoutARunnerRegistrationIsNotReportedAsRemoved(t *testing.T) {
	h := start(t, canaryConfig(), func(h *harness) {
		h.runtime.leaveOver("myrunner-canary-0a1b2c3d")
		h.scaleSet("myrunner-canary").neverRegistered("myrunner-canary-0a1b2c3d")
	})
	h.expect("destroy myrunner-canary-0a1b2c3d", "remove-runner-named myrunner-canary-0a1b2c3d", "listen myrunner-canary")

	if h.logs.lookup("leftover runner registration removed") != nil {
		t.Error("logged a removal of a registration that did not exist")
	}
}

func leftoverStillRunning(job myrunner.Job) func(*harness) {
	return func(h *harness) {
		h.runtime.leaveOver(job.RunnerName)
		h.scaleSet("myrunner-canary").running(job)
	}
}

func jobFoundOnGitHub(runner string) myrunner.Job {
	return myrunner.Job{ID: "144845958794", Repository: "sifatulrabbi/myrunner-canary", WorkflowRunID: 42, RunnerName: runner}
}

func (h *harness) expectInAnyOrder(want ...string) {
	h.t.Helper()
	got := h.expect(slices.Repeat([]string{""}, len(want))...)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		h.t.Errorf("events %q, want %q", got, want)
	}
}

func TestLeftoverVMWhoseJobIsStillRunningOnGitHubGetsItsRunCancelledAndNoRunnerStartsForIt(t *testing.T) {
	leftover := "myrunner-canary-0a1b2c3d"
	h := start(t, canaryConfig(), leftoverStillRunning(jobFoundOnGitHub(leftover)))
	h.expect("destroy " + leftover)
	h.expectInAnyOrder("cancel-run sifatulrabbi/myrunner-canary 42", "remove-runner-named "+leftover, "listen myrunner-canary")

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1)})

	h.expectQuiet()
	entry := h.logs.find(t, "job ran on a VM myrunner destroyed, cancelling its workflow run")
	if entry["workflow_run_id"] != float64(42) || entry["runner"] != leftover {
		t.Errorf("logged %v, want the workflow run and the leftover runner", entry)
	}
}

func TestLeftoverJobStillInProgressAfterItsCancelIsForceCancelled(t *testing.T) {
	leftover := "myrunner-canary-0a1b2c3d"
	h := start(t, canaryConfig(), leftoverStillRunning(jobFoundOnGitHub(leftover)))
	h.expect("destroy " + leftover)
	h.expectInAnyOrder("cancel-run sifatulrabbi/myrunner-canary 42", "remove-runner-named "+leftover, "listen myrunner-canary")

	h.advancePastNextWait()

	h.expect("force-cancel-run sifatulrabbi/myrunner-canary 42")
}

func TestNextJobGetsARunnerOnceTheLeftoverJobCompletes(t *testing.T) {
	leftover := "myrunner-canary-0a1b2c3d"
	h := start(t, canaryConfig(), leftoverStillRunning(jobFoundOnGitHub(leftover)))
	h.expect("destroy " + leftover)
	h.expectInAnyOrder("cancel-run sifatulrabbi/myrunner-canary 42", "remove-runner-named "+leftover, "listen myrunner-canary")

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Completed: []myrunner.Job{canaryJob(leftover)}})

	h.expectRunnerFor("myrunner-canary")
}

func TestLeftoverJobFoundAtStartupAndReportedStartedLaterIsCancelledOnce(t *testing.T) {
	leftover := "myrunner-canary-0a1b2c3d"
	h := start(t, canaryConfig(), leftoverStillRunning(jobFoundOnGitHub(leftover)))
	h.expect("destroy " + leftover)
	h.expectInAnyOrder("cancel-run sifatulrabbi/myrunner-canary 42", "remove-runner-named "+leftover, "listen myrunner-canary")

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{canaryJob(leftover)}})

	h.expectQuiet()
}

func TestLeftoverJobStillHoldsBackRunnersWhenTheFirstMessageSessionTakesRetriesToOpen(t *testing.T) {
	leftover := "myrunner-canary-0a1b2c3d"
	h := start(t, canaryConfig(), leftoverStillRunning(jobFoundOnGitHub(leftover)))
	h.expect("destroy " + leftover)
	h.expectInAnyOrder("cancel-run sifatulrabbi/myrunner-canary 42", "remove-runner-named "+leftover, "listen myrunner-canary")
	h.advancePastNextWait()
	h.expect("force-cancel-run sifatulrabbi/myrunner-canary 42")
	h.scaleSet("myrunner-canary").failListen(errors.New("conflict: the killed myrunner's session is still open"))
	h.advancePastNextWait()
	h.expect("listen myrunner-canary")

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{canaryJob(leftover)}})

	h.expectQuiet()
	if h.logs.lookup("job started on a runner this myrunner is not tracking") != nil {
		t.Error("forgot the leftover runner after a session that never opened")
	}
}

func TestLeftoverWhoseJobCannotBeLookedUpIsStillCleanedUp(t *testing.T) {
	leftover := "myrunner-canary-0a1b2c3d"
	h := start(t, canaryConfig(), func(h *harness) {
		h.runtime.leaveOver(leftover)
		h.scaleSet("myrunner-canary").failJobLookup(errors.New("GitHub is unreachable"))
	})

	h.expect("destroy "+leftover, "remove-runner-named "+leftover, "listen myrunner-canary")
	if entry := h.logs.find(t, "looking up the job of a leftover runner failed"); entry["runner"] != leftover {
		t.Errorf("logged %v, want the leftover runner", entry)
	}
}

func TestJobOnARunnerMyrunnerIsNotTrackingSaysSo(t *testing.T) {
	h := startListening(t, canaryConfig())

	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(0), Started: []myrunner.Job{canaryJob("someone-elses-runner")}})

	h.logs.wait(t, "job started on a runner this myrunner is not tracking")
}

type fakeGitHub struct {
	events    chan string
	scaleSets map[string]*fakeScaleSet

	mu             sync.Mutex
	registered     []myrunner.ScaleSetConfig
	lookupFailures int
}

func (g *fakeGitHub) ScaleSet(_ context.Context, cfg myrunner.ScaleSetConfig) (myrunner.ScaleSet, error) {
	g.mu.Lock()
	if g.lookupFailures > 0 {
		g.lookupFailures--
		g.mu.Unlock()
		g.events <- "lookup-failed " + cfg.Name
		return nil, errors.New("GitHub is unreachable")
	}
	g.registered = append(g.registered, cfg)
	g.mu.Unlock()
	return g.scaleSets[cfg.Name], nil
}

func (g *fakeGitHub) failLookups(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lookupFailures = n
}

func (g *fakeGitHub) registeredConfigs() []myrunner.ScaleSetConfig {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.registered)
}

type delivery struct {
	msg           myrunner.Message
	handled       chan struct{}
	afterShutdown bool
}

type fakeScaleSet struct {
	name     string
	events   chan string
	messages chan delivery

	mu             sync.Mutex
	max            int
	runnerIDs      map[string]int64
	listenErr      chan error
	removeErr      error
	removeDeadline time.Duration
	cancelErr      error
	unregistered   map[string]bool
	runningJobs    map[string]myrunner.Job
	jobLookupErr   error
	jitErr         error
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
		case d := <-s.messages:
			if d.afterShutdown {
				<-ctx.Done()
			}
			err := handle(ctx, d.msg)
			close(d.handled)
			if err != nil {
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
	err := s.jitErr
	s.jitErr = nil
	s.mu.Unlock()
	s.events <- "jit " + s.name + " " + runnerName
	if err != nil {
		return myrunner.JITConfig{}, err
	}
	return myrunner.JITConfig{RunnerID: id, Encoded: "encoded-jit-for-" + runnerName}, nil
}

func (s *fakeScaleSet) RemoveRunner(ctx context.Context, runnerID int64) error {
	s.mu.Lock()
	err := s.removeErr
	s.removeErr = nil
	s.removeDeadline = 0
	if deadline, ok := ctx.Deadline(); ok {
		s.removeDeadline = time.Until(deadline)
	}
	s.mu.Unlock()
	s.events <- fmt.Sprintf("remove-runner %d", runnerID)
	return err
}

func (s *fakeScaleSet) RemoveRunnerByName(_ context.Context, name string) (bool, error) {
	s.mu.Lock()
	removed := !s.unregistered[name]
	s.mu.Unlock()
	s.events <- "remove-runner-named " + name
	return removed, nil
}

func (s *fakeScaleSet) JobOnRunner(_ context.Context, runnerName string) (myrunner.Job, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.runningJobs[runnerName]
	return job, ok, s.jobLookupErr
}

func (s *fakeScaleSet) running(job myrunner.Job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runningJobs == nil {
		s.runningJobs = map[string]myrunner.Job{}
	}
	s.runningJobs[job.RunnerName] = job
}

func (s *fakeScaleSet) failJobLookup(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobLookupErr = err
}

func (s *fakeScaleSet) neverRegistered(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unregistered == nil {
		s.unregistered = map[string]bool{}
	}
	s.unregistered[name] = true
}

func (s *fakeScaleSet) CancelWorkflowRun(_ context.Context, repository string, runID int64, force bool) error {
	s.mu.Lock()
	err := s.cancelErr
	s.mu.Unlock()
	ev := "cancel-run"
	if force {
		ev = "force-cancel-run"
	}
	s.events <- fmt.Sprintf("%s %s %d", ev, repository, runID)
	return err
}

func (s *fakeScaleSet) failCancel(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelErr = err
}

func (s *fakeScaleSet) failNextJIT(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jitErr = err
}

func (s *fakeScaleSet) failRemove(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeErr = err
}

func (s *fakeScaleSet) lastRemoveDeadline() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removeDeadline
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

	mu              sync.Mutex
	createErr       error
	destroyFailures int
	specs           map[string]vmruntime.Spec
	argvs           map[string][]string
	stdins          map[string]string
	runs            map[string]chan vmruntime.Result
	leftovers       []vmruntime.VM
	listFailures    int
	pruned          int
	pruneHold       *pruneHold
	stopped         []string
	prunedVMs       []string
	free            int64
	freeErr         error
	dipped          bool
}

func (r *fakeRuntime) Create(_ context.Context, spec vmruntime.Spec) (vmruntime.VM, error) {
	r.mu.Lock()
	if r.specs == nil {
		r.specs = map[string]vmruntime.Spec{}
	}
	r.specs[spec.Name] = spec
	r.runs[spec.Name] = make(chan vmruntime.Result, 1)
	err := r.createErr
	r.createErr = nil
	r.mu.Unlock()
	r.events <- "create " + spec.Name
	if err != nil {
		return vmruntime.VM{}, err
	}
	return vmruntime.VM{Name: spec.Name}, nil
}

func (r *fakeRuntime) Run(ctx context.Context, vm vmruntime.VM, stdin io.Reader, argv ...string) (vmruntime.Result, error) {
	var in []byte
	if stdin != nil {
		in, _ = io.ReadAll(stdin)
	}
	r.mu.Lock()
	if r.argvs == nil {
		r.argvs = map[string][]string{}
		r.stdins = map[string]string{}
	}
	r.argvs[vm.Name] = argv
	r.stdins[vm.Name] = string(in)
	exit := r.runs[vm.Name]
	r.mu.Unlock()
	r.events <- "run " + vm.Name
	select {
	case res := <-exit:
		return res, nil
	case <-ctx.Done():
		return vmruntime.Result{}, ctx.Err()
	}
}

func (r *fakeRuntime) Destroy(_ context.Context, vm vmruntime.VM) error {
	r.mu.Lock()
	fail := r.destroyFailures > 0
	if fail {
		r.destroyFailures--
	}
	r.mu.Unlock()
	r.events <- "destroy " + vm.Name
	if fail {
		return errors.New("container delete failed")
	}
	return nil
}

func (r *fakeRuntime) Leftovers(context.Context) ([]vmruntime.VM, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.listFailures > 0 {
		r.listFailures--
		return nil, errors.New("container list failed")
	}
	return slices.Clone(r.leftovers), nil
}

func (r *fakeRuntime) Prune(_ context.Context, owns func(vmName string) bool) error {
	r.mu.Lock()
	r.pruned++
	for _, name := range r.stopped {
		if owns(name) {
			r.prunedVMs = append(r.prunedVMs, name)
		}
	}
	hold := r.pruneHold
	r.pruneHold = nil
	r.mu.Unlock()
	if hold != nil {
		close(hold.entered)
		<-hold.release
	}
	return nil
}

type pruneHold struct {
	entered chan struct{}
	release chan struct{}
}

func (r *fakeRuntime) holdNextPrune() *pruneHold {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneHold = &pruneHold{entered: make(chan struct{}), release: make(chan struct{})}
	return r.pruneHold
}

func (r *fakeRuntime) failLeftovers(times int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listFailures = times
}

func (r *fakeRuntime) stoppedVMs(names ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = append(r.stopped, names...)
}

func (r *fakeRuntime) prunedNames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.prunedVMs)
}

func (r *fakeRuntime) HostFreeBytes(context.Context) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dipped {
		r.dipped = false
		return diskFloor - 1, nil
	}
	return r.free, r.freeErr
}

func (r *fakeRuntime) dipBelowFloorOnce() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dipped = true
}

func (r *fakeRuntime) leaveOver(names ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range names {
		r.leftovers = append(r.leftovers, vmruntime.VM{Name: name})
	}
}

func (r *fakeRuntime) prunes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pruned
}

func (r *fakeRuntime) setFree(bytes int64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.free, r.freeErr = bytes, err
}

func (r *fakeRuntime) failNextCreate(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.createErr = err
}

func (r *fakeRuntime) failDestroy(times int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.destroyFailures = times
}

func (r *fakeRuntime) exit(name string, code int, output string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs[name] <- vmruntime.Result{ExitCode: code, Output: output}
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

func (r *fakeRuntime) stdin(name string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stdins[name]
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

func (c *fakeClock) waitForWaiter(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for {
		c.mu.Lock()
		n := len(c.waiters)
		c.mu.Unlock()
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("nothing is waiting on the clock")
		}
		time.Sleep(time.Millisecond)
	}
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

func (b *syncBuffer) count(msg string) int {
	n := 0
	for _, entry := range b.entries() {
		if entry["msg"] == msg {
			n++
		}
	}
	return n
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
