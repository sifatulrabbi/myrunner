package githubscaleset

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/githubapp"
	"github.com/sifatulrabbi/myrunner/internal/myrunner"
)

type workflowRuns struct {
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.apiURL+path, nil)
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
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return 0, "", err
	}
	return resp.StatusCode, strings.TrimSpace(string(raw)), nil
}
