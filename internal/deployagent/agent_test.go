package deployagent_test

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/deployagent"
)

type fakeGitHub struct {
	deployments map[string][]deployagent.Deployment
	statuses    map[int64][]deployagent.Status
}

func newFakeGitHub() *fakeGitHub {
	return &fakeGitHub{deployments: map[string][]deployagent.Deployment{}, statuses: map[int64][]deployagent.Status{}}
}

func (f *fakeGitHub) create(repo string, d deployagent.Deployment) {
	f.deployments[repo] = append(f.deployments[repo], d)
}

func (f *fakeGitHub) ListDeployments(_ context.Context, repo, environment string) iter.Seq2[deployagent.Deployment, error] {
	return func(yield func(deployagent.Deployment, error) bool) {
		for _, d := range slices.Backward(f.deployments[repo]) {
			if d.Environment == environment && !yield(d, nil) {
				return
			}
		}
	}
}

func (f *fakeGitHub) LatestState(_ context.Context, _ string, id int64) (deployagent.State, error) {
	s := f.statuses[id]
	if len(s) == 0 {
		return "", nil
	}
	return s[len(s)-1].State, nil
}

func (f *fakeGitHub) CreateStatus(ctx context.Context, _ string, id int64, status deployagent.Status) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.statuses[id] = append(f.statuses[id], status)
	return nil
}

func (f *fakeGitHub) states(id int64) []deployagent.State {
	var out []deployagent.State
	for _, s := range f.statuses[id] {
		out = append(out, s.State)
	}
	return out
}

type fakeRuntime struct {
	pulled     []string
	applied    []string
	probes     int
	pullErr    error
	applyErr   error
	healthyAt  int
	appliedFor []deployagent.App
	pull       func(ctx context.Context) error
}

func (f *fakeRuntime) Pull(ctx context.Context, image string) error {
	if f.pull != nil {
		return f.pull(ctx)
	}
	if f.pullErr != nil {
		return f.pullErr
	}
	f.pulled = append(f.pulled, image)
	return nil
}

func (f *fakeRuntime) Apply(_ context.Context, app deployagent.App, image string) error {
	if f.applyErr != nil {
		return f.applyErr
	}
	f.applied = append(f.applied, image)
	f.appliedFor = append(f.appliedFor, app)
	return nil
}

func (f *fakeRuntime) Probe(_ context.Context, _ string) error {
	f.probes++
	if f.healthyAt > 0 && f.probes >= f.healthyAt {
		return nil
	}
	return errors.New("connection refused")
}

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.now = c.now.Add(d)
	return ctx.Err()
}

const repo = "sifatulrabbi/hello"

func helloApp() deployagent.App {
	return deployagent.App{
		Name:            "hello",
		Repo:            repo,
		ImageRepository: "docker.io/sifatulrabbi/hello",
		Environment:     "production",
		ComposeDir:      "/srv/hello",
		Service:         "web",
		EnvFile:         "/srv/hello/.env",
		PollInterval:    30 * time.Second,
		DeployTimeout:   time.Minute,
		HealthCheck:     deployagent.HealthCheck{URL: "http://127.0.0.1:8080/healthz", Timeout: 10 * time.Second, Interval: time.Second},
	}
}

func newAgent(gh *fakeGitHub, rt *fakeRuntime, apps ...deployagent.App) *deployagent.Agent {
	return deployagent.New(apps, gh, rt, &fakeClock{now: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)}, nil)
}

func TestAppliesNewDeploymentAndReportsSuccess(t *testing.T) {
	gh := newFakeGitHub()
	rt := &fakeRuntime{healthyAt: 1}
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "ghcr.io/sifatulrabbi/hello@sha256:" + sha})
	app := helloApp()
	app.ImageRepository = "ghcr.io/sifatulrabbi/hello"

	newAgent(gh, rt, app).Poll(context.Background())

	want := "ghcr.io/sifatulrabbi/hello@sha256:" + sha
	if !slices.Equal(rt.pulled, []string{want}) || !slices.Equal(rt.applied, []string{want}) {
		t.Fatalf("pulled %v applied %v, want %s", rt.pulled, rt.applied, want)
	}
	if rt.appliedFor[0].ComposeDir != "/srv/hello" || rt.appliedFor[0].Service != "web" {
		t.Fatalf("applied to %+v", rt.appliedFor[0])
	}
	if got := gh.states(7); !slices.Equal(got, []deployagent.State{deployagent.InProgress, deployagent.Success}) {
		t.Fatalf("statuses %v", got)
	}
}

const sha = "4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"

func TestReportsFailure(t *testing.T) {
	cases := map[string]*fakeRuntime{
		"pull fails":          {pullErr: errors.New("manifest unknown"), healthyAt: 1},
		"compose apply fails": {applyErr: errors.New("service web not found"), healthyAt: 1},
		"health check fails":  {},
	}
	for name, rt := range cases {
		t.Run(name, func(t *testing.T) {
			gh := newFakeGitHub()
			gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})

			newAgent(gh, rt, helloApp()).Poll(context.Background())

			if got := gh.states(7); !slices.Equal(got, []deployagent.State{deployagent.InProgress, deployagent.Failure}) {
				t.Fatalf("statuses %v", got)
			}
		})
	}
}

func TestHealthCheckRetriesUntilHealthyWithinTimeout(t *testing.T) {
	gh := newFakeGitHub()
	rt := &fakeRuntime{healthyAt: 5}
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})

	newAgent(gh, rt, helloApp()).Poll(context.Background())

	if got := gh.states(7); !slices.Equal(got, []deployagent.State{deployagent.InProgress, deployagent.Success}) {
		t.Fatalf("statuses %v", got)
	}
}

func TestHealthCheckGivesUpAtTimeout(t *testing.T) {
	gh := newFakeGitHub()
	rt := &fakeRuntime{}
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})

	newAgent(gh, rt, helloApp()).Poll(context.Background())

	if rt.probes > 11 {
		t.Fatalf("probed %d times within a 10s timeout at 1s interval", rt.probes)
	}
	if got := gh.states(7); got[len(got)-1] != deployagent.Failure {
		t.Fatalf("statuses %v", got)
	}
}

func TestIgnoresDeploymentsForOtherEnvironments(t *testing.T) {
	gh := newFakeGitHub()
	rt := &fakeRuntime{healthyAt: 1}
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "staging", Image: "sifatulrabbi/hello:1.0.0"})

	newAgent(gh, rt, helloApp()).Poll(context.Background())

	if len(rt.pulled) != 0 || len(gh.statuses[7]) != 0 {
		t.Fatalf("pulled %v, statuses %v", rt.pulled, gh.statuses[7])
	}
}

func TestImageReferenceIsRegistryAgnostic(t *testing.T) {
	for _, c := range []struct{ repository, image string }{
		{"docker.io/sifatulrabbi/hello", "sifatulrabbi/hello:1.0.0"},
		{"sifatulrabbi/hello", "docker.io/sifatulrabbi/hello:1.0.0"},
		{"docker.io/library/nginx", "nginx:1.27"},
		{"nginx", "docker.io/library/nginx:1.27"},
		{"ghcr.io/sifatulrabbi/hello", "ghcr.io/sifatulrabbi/hello:main"},
		{"ghcr.io/dahuki-labs/sifatul-api", "GHCR.io/dahuki-labs/sifatul-api@sha256:" + sha},
		{"registry.example.com:5000/team/app", "registry.example.com:5000/team/app:v2@sha256:" + sha},
	} {
		t.Run(c.image, func(t *testing.T) {
			gh := newFakeGitHub()
			rt := &fakeRuntime{healthyAt: 1}
			gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: c.image})
			app := helloApp()
			app.ImageRepository = c.repository

			newAgent(gh, rt, app).Poll(context.Background())

			if !slices.Equal(rt.applied, []string{c.image}) {
				t.Fatalf("applied %v", rt.applied)
			}
		})
	}
}

func TestRejectsImagesOutsideTheAppsRepository(t *testing.T) {
	for name, image := range map[string]string{
		"other owner":          "docker.io/evil/x:1.0.0",
		"same name elsewhere":  "ghcr.io/sifatulrabbi/hello:1.0.0",
		"name with the prefix": "sifatulrabbi/hello-evil:1.0.0",
		"no tag or digest":     "sifatulrabbi/hello",
	} {
		t.Run(name, func(t *testing.T) {
			gh := newFakeGitHub()
			rt := &fakeRuntime{healthyAt: 1}
			gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: image})

			newAgent(gh, rt, helloApp()).Poll(context.Background())

			if len(rt.pulled) != 0 {
				t.Fatalf("pulled %v", rt.pulled)
			}
			if got := gh.statuses[7]; len(got) != 1 || got[0].State != deployagent.Failure || !strings.HasPrefix(got[0].Description, "image not allowed") {
				t.Fatalf("statuses %+v", got)
			}
		})
	}
}

func TestRequireDigestRejectsTagOnlyImages(t *testing.T) {
	app := helloApp()
	app.RequireDigest = true
	gh := newFakeGitHub()
	rt := &fakeRuntime{healthyAt: 1}
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})
	gh.create(repo, deployagent.Deployment{ID: 8, Environment: "staging", Image: "sifatulrabbi/hello:1.0.0@sha256:" + sha})
	staging := app
	staging.Name, staging.Environment = "hello-staging", "staging"

	newAgent(gh, rt, app, staging).Poll(context.Background())

	if !slices.Equal(rt.pulled, []string{"sifatulrabbi/hello:1.0.0@sha256:" + sha}) {
		t.Fatalf("pulled %v", rt.pulled)
	}
	if got := gh.states(7); !slices.Equal(got, []deployagent.State{deployagent.Failure}) {
		t.Fatalf("statuses %v", got)
	}
}

func TestRejectsDeploymentWithoutAUsableImage(t *testing.T) {
	for _, image := range []string{"", "--privileged", "hello world", "Hello:1"} {
		t.Run(image, func(t *testing.T) {
			gh := newFakeGitHub()
			rt := &fakeRuntime{healthyAt: 1}
			gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: image})

			newAgent(gh, rt, helloApp()).Poll(context.Background())

			if len(rt.pulled) != 0 {
				t.Fatalf("pulled %v", rt.pulled)
			}
			if got := gh.states(7); !slices.Equal(got, []deployagent.State{deployagent.Failure}) {
				t.Fatalf("statuses %v", got)
			}
		})
	}
}

func TestDoesNotReapplyAnAppliedDeployment(t *testing.T) {
	gh := newFakeGitHub()
	rt := &fakeRuntime{healthyAt: 1}
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})
	agent := newAgent(gh, rt, helloApp())

	agent.Poll(context.Background())
	agent.Poll(context.Background())

	if len(rt.applied) != 1 || len(gh.statuses[7]) != 2 {
		t.Fatalf("applied %v, statuses %v", rt.applied, gh.states(7))
	}
}

func TestDoesNotReapplyADeploymentAPreviousAgentRunAlreadyReported(t *testing.T) {
	gh := newFakeGitHub()
	rt := &fakeRuntime{healthyAt: 1}
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})
	newAgent(gh, &fakeRuntime{healthyAt: 1}, helloApp()).Poll(context.Background())

	newAgent(gh, rt, helloApp()).Poll(context.Background())

	if len(rt.applied) != 0 {
		t.Fatalf("restarted agent re-applied %v", rt.applied)
	}
}

func TestAppliesTheNextDeploymentAfterAnAppliedOne(t *testing.T) {
	gh := newFakeGitHub()
	rt := &fakeRuntime{healthyAt: 1}
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})
	agent := newAgent(gh, rt, helloApp())
	agent.Poll(context.Background())

	gh.create(repo, deployagent.Deployment{ID: 9, Environment: "production", Image: "sifatulrabbi/hello:1.1.0"})
	agent.Poll(context.Background())

	if !slices.Equal(rt.applied, []string{"sifatulrabbi/hello:1.0.0", "sifatulrabbi/hello:1.1.0"}) {
		t.Fatalf("applied %v", rt.applied)
	}
}

func TestRunPollsOnEachAppsInterval(t *testing.T) {
	start := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: start}
	ctx, cancel := context.WithCancel(context.Background())
	fast, slow := helloApp(), helloApp()
	fast.PollInterval = 10 * time.Second
	slow.Name, slow.Repo, slow.PollInterval = "api", "sifatulrabbi/api", 25*time.Second
	polled := map[string][]time.Duration{}
	gh := &countingGitHub{fakeGitHub: newFakeGitHub(), onList: func(repo string) {
		polled[repo] = append(polled[repo], clock.now.Sub(start))
		if clock.now.Sub(start) >= time.Minute {
			cancel()
		}
	}}

	deployagent.New([]deployagent.App{fast, slow}, gh, &fakeRuntime{}, clock, nil).Run(ctx)

	s := time.Second
	if want := []time.Duration{0, 10 * s, 20 * s, 30 * s, 40 * s, 50 * s, 60 * s}; !slices.Equal(polled[fast.Repo], want) {
		t.Errorf("%s polled at %v, want %v", fast.Repo, polled[fast.Repo], want)
	}
	if want := []time.Duration{0, 25 * s, 50 * s}; !slices.Equal(polled[slow.Repo], want) {
		t.Errorf("%s polled at %v, want %v", slow.Repo, polled[slow.Repo], want)
	}
}

type countingGitHub struct {
	*fakeGitHub
	onList func(repo string)
}

func (c *countingGitHub) ListDeployments(ctx context.Context, repo, environment string) iter.Seq2[deployagent.Deployment, error] {
	c.onList(repo)
	return c.fakeGitHub.ListDeployments(ctx, repo, environment)
}

func TestLeavesADeploymentInProgressWhenStoppedMidDeployAndResumesOnRestart(t *testing.T) {
	gh := newFakeGitHub()
	ctx, stop := context.WithCancel(context.Background())
	stopping := &fakeRuntime{pull: func(ctx context.Context) error {
		stop()
		return ctx.Err()
	}}
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})

	newAgent(gh, stopping, helloApp()).Poll(ctx)

	if got := gh.states(7); !slices.Equal(got, []deployagent.State{deployagent.InProgress}) {
		t.Fatalf("statuses after stop %v", got)
	}

	rt := &fakeRuntime{healthyAt: 1}
	newAgent(gh, rt, helloApp()).Poll(context.Background())

	if !slices.Equal(rt.applied, []string{"sifatulrabbi/hello:1.0.0"}) {
		t.Fatalf("applied after restart %v", rt.applied)
	}
	if got := gh.states(7); !slices.Equal(got, []deployagent.State{deployagent.InProgress, deployagent.InProgress, deployagent.Success}) {
		t.Fatalf("statuses after restart %v", got)
	}
}

func TestReportsTheOutcomeEvenIfStoppedRightAfterIt(t *testing.T) {
	gh := newFakeGitHub()
	ctx, stop := context.WithCancel(context.Background())
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})
	rt := &stoppingProbe{fakeRuntime: &fakeRuntime{healthyAt: 1}, stop: stop}

	deployagent.New([]deployagent.App{helloApp()}, gh, rt, &fakeClock{}, nil).Poll(ctx)

	if got := gh.states(7); !slices.Equal(got, []deployagent.State{deployagent.InProgress, deployagent.Success}) {
		t.Fatalf("statuses %v", got)
	}
}

type stoppingProbe struct {
	*fakeRuntime
	stop func()
}

func (s *stoppingProbe) Probe(ctx context.Context, url string) error {
	defer s.stop()
	return s.fakeRuntime.Probe(ctx, url)
}

func TestReappliesADeploymentAPreviousAgentRunLeftInProgress(t *testing.T) {
	gh := newFakeGitHub()
	rt := &fakeRuntime{healthyAt: 1}
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})
	gh.statuses[7] = []deployagent.Status{{State: deployagent.InProgress}}

	newAgent(gh, rt, helloApp()).Poll(context.Background())

	if !slices.Equal(rt.applied, []string{"sifatulrabbi/hello:1.0.0"}) {
		t.Fatalf("applied %v", rt.applied)
	}
	if got := gh.states(7); got[len(got)-1] != deployagent.Success {
		t.Fatalf("statuses %v", got)
	}
}

func TestFailureDescriptionsNeverCarryRuntimeOutput(t *testing.T) {
	leak := errors.New("DB_PASSWORD=SECRET in env_file is invalid")
	cases := map[string]*fakeRuntime{
		"pull fails":          {pullErr: leak},
		"compose apply fails": {applyErr: leak},
	}
	for name, rt := range cases {
		t.Run(name, func(t *testing.T) {
			gh := newFakeGitHub()
			gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})

			newAgent(gh, rt, helloApp()).Poll(context.Background())

			for _, s := range gh.statuses[7] {
				if strings.Contains(s.Description, "SECRET") {
					t.Fatalf("description %q leaks runtime output", s.Description)
				}
			}
		})
	}
}

func TestAppliesOnlyDeploymentsFromAllowedCreatorsAndRefs(t *testing.T) {
	app := helloApp()
	app.AllowedCreators = []string{"github-actions[bot]"}
	app.AllowedRefs = []string{"main"}
	cases := map[string]struct {
		creator, ref string
		applied      bool
	}{
		"trusted":         {"github-actions[bot]", "main", true},
		"other creator":   {"mallory", "main", false},
		"other ref":       {"github-actions[bot]", "feature", false},
		"neither trusted": {"mallory", "feature", false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			gh := newFakeGitHub()
			rt := &fakeRuntime{healthyAt: 1}
			gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0", Creator: c.creator, Ref: c.ref})

			newAgent(gh, rt, app).Poll(context.Background())

			if applied := len(rt.pulled) == 1; applied != c.applied {
				t.Fatalf("pulled %v", rt.pulled)
			}
			if got := gh.states(7); !c.applied && !slices.Equal(got, []deployagent.State{deployagent.Failure}) {
				t.Fatalf("statuses %v", got)
			}
		})
	}
}

func TestReportsFailureWhenTheDeployTimesOut(t *testing.T) {
	gh := newFakeGitHub()
	rt := &fakeRuntime{healthyAt: 1, pull: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	app := helloApp()
	app.DeployTimeout = 10 * time.Millisecond
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})

	newAgent(gh, rt, app).Poll(context.Background())

	got := gh.statuses[7]
	if len(got) != 2 || got[1].State != deployagent.Failure || !strings.HasPrefix(got[1].Description, "deploy timed out") {
		t.Fatalf("statuses %+v", got)
	}
}

func TestCatchesUpOnTheNewestDeploymentAndRetiresTheOnesItSuperseded(t *testing.T) {
	gh := newFakeGitHub()
	rt := &fakeRuntime{healthyAt: 1}
	gh.create(repo, deployagent.Deployment{ID: 5, Environment: "production", Image: "sifatulrabbi/hello:0.8.0"})
	gh.create(repo, deployagent.Deployment{ID: 6, Environment: "production", Image: "sifatulrabbi/hello:0.9.0"})
	gh.statuses[6] = []deployagent.Status{{State: deployagent.Success}, {State: deployagent.Inactive}}
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})
	gh.create(repo, deployagent.Deployment{ID: 8, Environment: "production", Image: "sifatulrabbi/hello:1.1.0"})
	gh.statuses[8] = []deployagent.Status{{State: deployagent.InProgress}}
	gh.create(repo, deployagent.Deployment{ID: 9, Environment: "production", Image: "sifatulrabbi/hello:1.2.0"})

	newAgent(gh, rt, helloApp()).Poll(context.Background())

	if !slices.Equal(rt.applied, []string{"sifatulrabbi/hello:1.2.0"}) {
		t.Fatalf("applied %v", rt.applied)
	}
	if got := gh.states(9); !slices.Equal(got, []deployagent.State{deployagent.InProgress, deployagent.Success}) {
		t.Fatalf("newest statuses %v", got)
	}
	for _, id := range []int64{7, 8} {
		if got := gh.statuses[id]; len(got) == 0 || got[len(got)-1] != (deployagent.Status{State: deployagent.Inactive, Description: "Superseded by Deployment 9"}) {
			t.Fatalf("deployment %d statuses %+v", id, got)
		}
	}
	if len(gh.statuses[5]) != 0 || len(gh.statuses[6]) != 2 {
		t.Fatalf("touched Deployments from the last inactive one back: 5 %v, 6 %v", gh.states(5), gh.states(6))
	}
}

func TestRetiresThePreviousSuccessOnlyWhenTheNewestSucceeds(t *testing.T) {
	for name, c := range map[string]struct {
		healthyAt int
		want      []deployagent.State
	}{
		"newest succeeds": {1, []deployagent.State{deployagent.Success, deployagent.Inactive}},
		"newest fails":    {0, []deployagent.State{deployagent.Success}},
	} {
		t.Run(name, func(t *testing.T) {
			gh := newFakeGitHub()
			gh.create(repo, deployagent.Deployment{ID: 3, Environment: "production", Image: "sifatulrabbi/hello:0.9.0"})
			gh.create(repo, deployagent.Deployment{ID: 4, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})
			gh.statuses[4] = []deployagent.Status{{State: deployagent.Success}}
			gh.create(repo, deployagent.Deployment{ID: 5, Environment: "production", Image: "sifatulrabbi/hello:1.1.0"})
			gh.statuses[5] = []deployagent.Status{{State: deployagent.Failure}}
			gh.create(repo, deployagent.Deployment{ID: 9, Environment: "production", Image: "sifatulrabbi/hello:1.2.0"})

			newAgent(gh, &fakeRuntime{healthyAt: c.healthyAt}, helloApp()).Poll(context.Background())

			if got := gh.states(4); !slices.Equal(got, c.want) {
				t.Fatalf("previous success statuses %v, want %v", got, c.want)
			}
			if got := gh.states(5); !slices.Equal(got, []deployagent.State{deployagent.Failure}) {
				t.Fatalf("earlier failure statuses %v", got)
			}
			if len(gh.statuses[3]) != 0 {
				t.Fatalf("touched a Deployment before the previous success: %v", gh.states(3))
			}
		})
	}
}

func TestRetiresSupersededDeploymentsAPreviousRunLeftBehind(t *testing.T) {
	gh := newFakeGitHub()
	rt := &fakeRuntime{healthyAt: 1}
	gh.create(repo, deployagent.Deployment{ID: 8, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})
	gh.create(repo, deployagent.Deployment{ID: 9, Environment: "production", Image: "sifatulrabbi/hello:1.1.0"})
	gh.statuses[9] = []deployagent.Status{{State: deployagent.InProgress}, {State: deployagent.Success}}

	newAgent(gh, rt, helloApp()).Poll(context.Background())

	if len(rt.applied) != 0 {
		t.Fatalf("applied %v", rt.applied)
	}
	if got := gh.states(8); !slices.Equal(got, []deployagent.State{deployagent.Inactive}) {
		t.Fatalf("statuses %v", got)
	}
}

func TestRollsBackToAnOlderImageThroughANewDeployment(t *testing.T) {
	gh := newFakeGitHub()
	rt := &fakeRuntime{healthyAt: 1}
	agent := newAgent(gh, rt, helloApp())
	gh.create(repo, deployagent.Deployment{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})
	agent.Poll(context.Background())
	gh.create(repo, deployagent.Deployment{ID: 8, Environment: "production", Image: "sifatulrabbi/hello:1.1.0"})
	agent.Poll(context.Background())

	gh.create(repo, deployagent.Deployment{ID: 9, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"})
	agent.Poll(context.Background())

	if !slices.Equal(rt.applied, []string{"sifatulrabbi/hello:1.0.0", "sifatulrabbi/hello:1.1.0", "sifatulrabbi/hello:1.0.0"}) {
		t.Fatalf("applied %v", rt.applied)
	}
	if got := gh.states(9); got[len(got)-1] != deployagent.Success {
		t.Fatalf("rollback statuses %v", got)
	}
	if got := gh.states(8); got[len(got)-1] != deployagent.Inactive {
		t.Fatalf("rolled-back-from statuses %v", got)
	}
}
