package githubscaleset

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/githubapp"
	"github.com/sifatulrabbi/myrunner/internal/myrunner"
)

type fakeRESTAPI struct {
	mu       sync.Mutex
	requests []string
	cancel   int
	pages    map[string]string
}

func (f *fakeRESTAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
	status := f.cancel
	page, paged := f.pages[r.URL.RequestURI()]
	f.mu.Unlock()
	if r.URL.Path == "/app/installations/188713100/access_tokens" {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"token":"installation-token","expires_at":"2099-01-01T00:00:00Z"}`))
		return
	}
	if r.Method == http.MethodGet {
		if !paged {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"message":"Not Found"}`))
			return
		}
		w.Write([]byte(page))
		return
	}
	w.WriteHeader(status)
	w.Write([]byte(`{"message":"from the fake"}`))
}

func (f *fakeRESTAPI) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func workflowRunsAgainst(t *testing.T, status int) (workflowRuns, *fakeRESTAPI) {
	t.Helper()
	return workflowRunsOf(t, "https://github.com/sifatulrabbi/myrunner-canary", status, nil)
}

func workflowRunsOf(t *testing.T, configURL string, status int, pages map[string]string) (workflowRuns, *fakeRESTAPI) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	api := &fakeRESTAPI{cancel: status, pages: pages}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	scope, err := repoScopeOf(configURL)
	if err != nil {
		t.Fatal(err)
	}
	return workflowRuns{
		scope:          scope,
		apiURL:         srv.URL,
		app:            githubapp.App{ID: "6045321", PrivateKey: key},
		installationID: 188713100,
		http:           srv.Client(),
		now:            time.Now,
	}, api
}

func TestCancelWorkflowRunPostsTheCancelWithAnInstallationToken(t *testing.T) {
	runs, api := workflowRunsAgainst(t, http.StatusAccepted)

	if err := runs.cancel(context.Background(), "sifatulrabbi/myrunner-canary", 42, false); err != nil {
		t.Fatal(err)
	}

	got := api.seen()
	if len(got) != 2 || got[1] != "POST /repos/sifatulrabbi/myrunner-canary/actions/runs/42/cancel Bearer installation-token" {
		t.Errorf("requests %q, want a token then the cancel", got)
	}
}

func TestForceCancelWorkflowRunUsesTheForceCancelEndpoint(t *testing.T) {
	runs, api := workflowRunsAgainst(t, http.StatusAccepted)

	if err := runs.cancel(context.Background(), "sifatulrabbi/myrunner-canary", 42, true); err != nil {
		t.Fatal(err)
	}

	if got := api.seen(); got[len(got)-1] != "POST /repos/sifatulrabbi/myrunner-canary/actions/runs/42/force-cancel Bearer installation-token" {
		t.Errorf("requests %q, want the force-cancel", got)
	}
}

func TestCancelForbiddenMeansTheAppLacksActionsWrite(t *testing.T) {
	runs, _ := workflowRunsAgainst(t, http.StatusForbidden)

	err := runs.cancel(context.Background(), "sifatulrabbi/myrunner-canary", 42, false)

	if !errors.Is(err, myrunner.ErrActionsWriteMissing) {
		t.Errorf("err %v, want ErrActionsWriteMissing", err)
	}
}

func TestCancellingARunThatAlreadyCompletedIsNotAnError(t *testing.T) {
	runs, _ := workflowRunsAgainst(t, http.StatusConflict)

	if err := runs.cancel(context.Background(), "sifatulrabbi/myrunner-canary", 42, false); err != nil {
		t.Errorf("err %v, want nil for a run that is no longer cancellable", err)
	}
}

func TestRESTAPIURLFollowsTheScaleSetsHost(t *testing.T) {
	for configURL, want := range map[string]string{
		"https://github.com/sifatulrabbi/myrunner-canary": "https://api.github.com",
		"https://github.com/sifatulrabbi":                 "https://api.github.com",
		"https://ghes.example.com/acme/app":               "https://ghes.example.com/api/v3",
	} {
		got, err := restAPIURL(configURL)
		if err != nil || got != want {
			t.Errorf("restAPIURL(%q) = %q, %v; want %q", configURL, got, err, want)
		}
	}
}

const (
	inProgressRuns = "/repos/sifatulrabbi/myrunner-canary/actions/runs?status=in_progress&per_page=100&page=1"
	jobsOfRun42    = "/repos/sifatulrabbi/myrunner-canary/actions/runs/42/jobs?filter=latest&per_page=100&page=1"
	jobsOfRun43    = "/repos/sifatulrabbi/myrunner-canary/actions/runs/43/jobs?filter=latest&per_page=100&page=1"
)

func TestJobOnRunnerFindsTheInProgressJobThatRunsOnTheNamedRunner(t *testing.T) {
	runs, _ := workflowRunsOf(t, "https://github.com/sifatulrabbi/myrunner-canary", 0, map[string]string{
		inProgressRuns: `{"total_count":2,"workflow_runs":[{"id":43},{"id":42}]}`,
		jobsOfRun43:    `{"total_count":1,"jobs":[{"id":7,"run_id":43,"status":"in_progress","runner_name":"someone-elses-runner"}]}`,
		jobsOfRun42:    `{"total_count":2,"jobs":[{"id":8,"run_id":42,"status":"completed","runner_name":"myrunner-canary-0a1b2c3d"},{"id":9,"run_id":42,"status":"in_progress","runner_name":"myrunner-canary-0a1b2c3d"}]}`,
	})

	job, found, err := runs.jobOnRunner(context.Background(), "myrunner-canary-0a1b2c3d")

	want := myrunner.Job{ID: "9", Repository: "sifatulrabbi/myrunner-canary", WorkflowRunID: 42, RunnerName: "myrunner-canary-0a1b2c3d"}
	if err != nil || !found || job != want {
		t.Errorf("got %+v, %v, %v; want %+v found", job, found, err, want)
	}
}

func TestJobOnRunnerFindsNothingWhenNoInProgressJobRunsOnTheRunner(t *testing.T) {
	runs, _ := workflowRunsOf(t, "https://github.com/sifatulrabbi/myrunner-canary", 0, map[string]string{
		inProgressRuns: `{"total_count":1,"workflow_runs":[{"id":42}]}`,
		jobsOfRun42:    `{"total_count":1,"jobs":[{"id":9,"run_id":42,"status":"in_progress","runner_name":"myrunner-canary-ffffffff"}]}`,
	})

	_, found, err := runs.jobOnRunner(context.Background(), "myrunner-canary-0a1b2c3d")

	if err != nil || found {
		t.Errorf("got found %v, err %v; want nothing found", found, err)
	}
}

func TestJobOnRunnerOfAnOrgScaleSetSearchesTheInstallationsReposOfThatOrg(t *testing.T) {
	runs, _ := workflowRunsOf(t, "https://github.com/sifatulrabbi", 0, map[string]string{
		"/installation/repositories?per_page=100&page=1": `{"total_count":2,"repositories":[{"full_name":"someone-else/app","owner":{"login":"someone-else"}},{"full_name":"sifatulrabbi/myrunner-canary","owner":{"login":"sifatulrabbi"}}]}`,
		inProgressRuns: `{"total_count":1,"workflow_runs":[{"id":42}]}`,
		jobsOfRun42:    `{"total_count":1,"jobs":[{"id":9,"run_id":42,"status":"queued","runner_name":"myrunner-canary-0a1b2c3d"}]}`,
	})

	job, found, err := runs.jobOnRunner(context.Background(), "myrunner-canary-0a1b2c3d")

	if err != nil || !found || job.Repository != "sifatulrabbi/myrunner-canary" || job.WorkflowRunID != 42 {
		t.Errorf("got %+v, %v, %v; want the job in sifatulrabbi/myrunner-canary", job, found, err)
	}
}

func TestJobOnRunnerReadsEveryPageOfInProgressRuns(t *testing.T) {
	var full strings.Builder
	full.WriteString(`{"total_count":101,"workflow_runs":[`)
	for i := range 100 {
		if i > 0 {
			full.WriteString(",")
		}
		fmt.Fprintf(&full, `{"id":%d}`, 1000+i)
	}
	full.WriteString(`]}`)
	pages := map[string]string{
		inProgressRuns: full.String(),
		"/repos/sifatulrabbi/myrunner-canary/actions/runs?status=in_progress&per_page=100&page=2": `{"total_count":101,"workflow_runs":[{"id":42}]}`,
		jobsOfRun42: `{"total_count":1,"jobs":[{"id":9,"run_id":42,"status":"in_progress","runner_name":"myrunner-canary-0a1b2c3d"}]}`,
	}
	for i := range 100 {
		pages[fmt.Sprintf("/repos/sifatulrabbi/myrunner-canary/actions/runs/%d/jobs?filter=latest&per_page=100&page=1", 1000+i)] = `{"total_count":0,"jobs":[]}`
	}
	runs, _ := workflowRunsOf(t, "https://github.com/sifatulrabbi/myrunner-canary", 0, pages)

	job, found, err := runs.jobOnRunner(context.Background(), "myrunner-canary-0a1b2c3d")

	if err != nil || !found || job.WorkflowRunID != 42 {
		t.Errorf("got %+v, %v, %v; want the job on the second page", job, found, err)
	}
}

func TestJobOnRunnerThatGitHubRefusesIsAnError(t *testing.T) {
	runs, _ := workflowRunsOf(t, "https://github.com/sifatulrabbi/myrunner-canary", 0, nil)

	if _, _, err := runs.jobOnRunner(context.Background(), "myrunner-canary-0a1b2c3d"); err == nil {
		t.Error("got no error for a refused listing")
	}
}
