package githubscaleset

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/githubapp"
	"github.com/sifatulrabbi/myrunner/internal/myrunner"
)

const perPage = 100

type repoScope struct {
	owner string
	repo  string
}

func repoScopeOf(configURL string) (repoScope, error) {
	u, err := url.Parse(configURL)
	if err != nil {
		return repoScope{}, err
	}
	segments := strings.Split(strings.Trim(u.Path, "/"), "/")
	switch {
	case len(segments) == 1 && segments[0] != "":
		return repoScope{owner: segments[0]}, nil
	case len(segments) == 2:
		return repoScope{owner: segments[0], repo: segments[1]}, nil
	default:
		return repoScope{}, fmt.Errorf("scale set URL %q names neither an org nor a repository", configURL)
	}
}

type workflowRuns struct {
	scope          repoScope
	apiURL         string
	app            githubapp.App
	installationID int64
	http           *http.Client
	now            func() time.Time
}

func restAPIURL(configURL string) (string, error) {
	u, err := url.Parse(configURL)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(u.Host, "github.com") {
		return "https://api.github.com", nil
	}
	return u.Scheme + "://" + u.Host + "/api/v3", nil
}

func (w workflowRuns) cancel(ctx context.Context, repository string, runID int64, force bool) error {
	token, err := w.installationToken(ctx)
	if err != nil {
		return err
	}
	action := "cancel"
	if force {
		action = "force-cancel"
	}
	status, body, err := w.post(ctx, fmt.Sprintf("/repos/%s/actions/runs/%d/%s", repository, runID, action), token)
	switch {
	case err != nil:
		return err
	case status == http.StatusForbidden:
		return fmt.Errorf("%s workflow run %d: %w: %s", action, runID, myrunner.ErrActionsWriteMissing, body)
	case status == http.StatusConflict, status/100 == 2:
		return nil
	default:
		return fmt.Errorf("%s workflow run %d: %d %s", action, runID, status, body)
	}
}

func (w workflowRuns) jobOnRunner(ctx context.Context, runnerName string) (myrunner.Job, bool, error) {
	token, err := w.installationToken(ctx)
	if err != nil {
		return myrunner.Job{}, false, err
	}
	repos, err := w.repositories(ctx, token)
	if err != nil {
		return myrunner.Job{}, false, err
	}
	for _, repo := range repos {
		var runIDs []int64
		err := w.getPages(ctx, fmt.Sprintf("/repos/%s/actions/runs?status=in_progress", repo), token, func(body []byte) (int, error) {
			var page struct {
				Runs []struct {
					ID int64 `json:"id"`
				} `json:"workflow_runs"`
			}
			err := json.Unmarshal(body, &page)
			for _, r := range page.Runs {
				runIDs = append(runIDs, r.ID)
			}
			return len(page.Runs), err
		})
		if err != nil {
			return myrunner.Job{}, false, err
		}
		for _, runID := range runIDs {
			var found *myrunner.Job
			err := w.getPages(ctx, fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?filter=latest", repo, runID), token, func(body []byte) (int, error) {
				var page struct {
					Jobs []struct {
						ID         int64  `json:"id"`
						Status     string `json:"status"`
						RunnerName string `json:"runner_name"`
					} `json:"jobs"`
				}
				err := json.Unmarshal(body, &page)
				for _, j := range page.Jobs {
					if j.RunnerName == runnerName && j.Status != "completed" {
						found = &myrunner.Job{ID: strconv.FormatInt(j.ID, 10), Repository: repo, WorkflowRunID: runID, RunnerName: runnerName}
					}
				}
				return len(page.Jobs), err
			})
			if err != nil {
				return myrunner.Job{}, false, err
			}
			if found != nil {
				return *found, true, nil
			}
		}
	}
	return myrunner.Job{}, false, nil
}

func (w workflowRuns) repositories(ctx context.Context, token string) ([]string, error) {
	if w.scope.repo != "" {
		return []string{w.scope.owner + "/" + w.scope.repo}, nil
	}
	var repos []string
	err := w.getPages(ctx, "/installation/repositories", token, func(body []byte) (int, error) {
		var page struct {
			Repositories []struct {
				FullName string `json:"full_name"`
				Owner    struct {
					Login string `json:"login"`
				} `json:"owner"`
			} `json:"repositories"`
		}
		err := json.Unmarshal(body, &page)
		for _, r := range page.Repositories {
			if strings.EqualFold(r.Owner.Login, w.scope.owner) {
				repos = append(repos, r.FullName)
			}
		}
		return len(page.Repositories), err
	})
	return repos, err
}

func (w workflowRuns) getPages(ctx context.Context, path, token string, decode func(body []byte) (int, error)) error {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	for page := 1; ; page++ {
		pagePath := fmt.Sprintf("%s%sper_page=%d&page=%d", path, sep, perPage, page)
		status, body, err := w.do(ctx, http.MethodGet, pagePath, token)
		if err != nil {
			return err
		}
		if status/100 != 2 {
			return fmt.Errorf("GET %s: %d %s", pagePath, status, body)
		}
		n, err := decode([]byte(body))
		if err != nil {
			return fmt.Errorf("GET %s: %w", pagePath, err)
		}
		if n < perPage {
			return nil
		}
	}
}

func (w workflowRuns) installationToken(ctx context.Context) (string, error) {
	jwt, err := w.app.JWT(w.now())
	if err != nil {
		return "", err
	}
	status, body, err := w.post(ctx, fmt.Sprintf("/app/installations/%d/access_tokens", w.installationID), jwt)
	if err != nil {
		return "", err
	}
	if status/100 != 2 {
		return "", fmt.Errorf("installation token: %d %s", status, body)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		return "", fmt.Errorf("installation token: %w", err)
	}
	return out.Token, nil
}

func (w workflowRuns) post(ctx context.Context, path, bearer string) (int, string, error) {
	return w.do(ctx, http.MethodPost, path, bearer)
}

func (w workflowRuns) do(ctx context.Context, method, path, bearer string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, w.apiURL+path, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := w.http.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<22))
	if err != nil {
		return 0, "", err
	}
	return resp.StatusCode, strings.TrimSpace(string(raw)), nil
}
