package githubscaleset

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/http/httptest"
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
}

func (f *fakeRESTAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
	status := f.cancel
	f.mu.Unlock()
	if r.URL.Path == "/app/installations/188713100/access_tokens" {
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"token":"installation-token","expires_at":"2099-01-01T00:00:00Z"}`))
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
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	api := &fakeRESTAPI{cancel: status}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return workflowRuns{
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
