package githubapp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/deployagent"
)

type App struct {
	ID             string
	InstallationID int64
	PrivateKey     *rsa.PrivateKey
}

func (a App) JWT(now time.Time) (string, error) {
	header := segment(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims := segment(map[string]any{"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": a.ID})
	digest := sha256.Sum256([]byte(header + "." + claims))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.PrivateKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return header + "." + claims + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func segment(v any) string {
	raw, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(raw)
}

const refreshBeforeExpiry = 5 * time.Minute

type Client struct {
	apiURL string
	app    App
	http   *http.Client
	now    func() time.Time

	mu        sync.Mutex
	token     string
	expiresAt time.Time
}

func New(apiURL string, app App, httpClient *http.Client, now func() time.Time) *Client {
	return &Client{apiURL: strings.TrimRight(apiURL, "/"), app: app, http: httpClient, now: now}
}

func (c *Client) installationToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.now().Add(refreshBeforeExpiry).Before(c.expiresAt) {
		return c.token, nil
	}
	jwt, err := c.app.JWT(c.now())
	if err != nil {
		return "", err
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", c.app.InstallationID)
	if err := c.do(ctx, http.MethodPost, path, jwt, nil, &out); err != nil {
		return "", fmt.Errorf("installation token: %w", err)
	}
	c.token, c.expiresAt = out.Token, out.ExpiresAt
	return c.token, nil
}

const deploymentsPerPage = 10

func (c *Client) ListDeployments(ctx context.Context, repo, environment string) iter.Seq2[deployagent.Deployment, error] {
	return func(yield func(deployagent.Deployment, error) bool) {
		for page := 1; ; page++ {
			var out []struct {
				ID          int64  `json:"id"`
				Environment string `json:"environment"`
				Ref         string `json:"ref"`
				Creator     struct {
					Login string `json:"login"`
				} `json:"creator"`
				Payload json.RawMessage `json:"payload"`
			}
			query := url.Values{"environment": {environment}, "per_page": {strconv.Itoa(deploymentsPerPage)}, "page": {strconv.Itoa(page)}}
			if err := c.authed(ctx, http.MethodGet, "/repos/"+repo+"/deployments?"+query.Encode(), nil, &out); err != nil {
				yield(deployagent.Deployment{}, err)
				return
			}
			for _, d := range out {
				if !yield(deployagent.Deployment{ID: d.ID, Environment: d.Environment, Image: imageFrom(d.Payload), Ref: d.Ref, Creator: d.Creator.Login}, nil) {
					return
				}
			}
			if len(out) < deploymentsPerPage {
				return
			}
		}
	}
}

func imageFrom(payload json.RawMessage) string {
	var asString string
	if json.Unmarshal(payload, &asString) == nil {
		payload = json.RawMessage(asString)
	}
	var p struct {
		Image string `json:"image"`
	}
	json.Unmarshal(payload, &p)
	return p.Image
}

func (c *Client) LatestState(ctx context.Context, repo string, deploymentID int64) (deployagent.State, error) {
	var out []struct {
		State deployagent.State `json:"state"`
	}
	path := fmt.Sprintf("/repos/%s/deployments/%d/statuses?per_page=1", repo, deploymentID)
	if err := c.authed(ctx, http.MethodGet, path, nil, &out); err != nil {
		return "", err
	}
	if len(out) == 0 {
		return "", nil
	}
	return out[0].State, nil
}

func (c *Client) CreateStatus(ctx context.Context, repo string, deploymentID int64, status deployagent.Status) error {
	body := map[string]string{"state": string(status.State), "description": status.Description}
	path := fmt.Sprintf("/repos/%s/deployments/%d/statuses", repo, deploymentID)
	return c.authed(ctx, http.MethodPost, path, body, nil)
}

func (c *Client) authed(ctx context.Context, method, path string, body, out any) error {
	token, err := c.installationToken(ctx)
	if err != nil {
		return err
	}
	return c.do(ctx, method, path, token, body, out)
}

func (c *Client) do(ctx context.Context, method, path, bearer string, body, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", "Bearer "+bearer)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}
