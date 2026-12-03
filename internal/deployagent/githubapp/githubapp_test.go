package githubapp_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/deployagent"
	"github.com/sifatulrabbi/myrunner/internal/deployagent/githubapp"
)

var testKey = func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
}()

type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

type fakeGitHubAPI struct {
	*httptest.Server
	t            *testing.T
	tokensIssued int
	tokenTTL     time.Duration
	clock        *clock
	statuses     []map[string]any
	lastQuery    string
	pagesServed  []string
}

func newFakeGitHubAPI(t *testing.T, c *clock) *fakeGitHubAPI {
	f := &fakeGitHubAPI{t: t, tokenTTL: time.Hour, clock: c}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/456/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		claims := verifyJWT(t, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if claims["iss"] != "123" {
			t.Errorf("iss %v", claims["iss"])
		}
		f.tokensIssued++
		json.NewEncoder(w).Encode(map[string]any{
			"token":      fmt.Sprintf("ghs_token%d", f.tokensIssued),
			"expires_at": f.clock.now.Add(f.tokenTTL).Format(time.RFC3339),
		})
	})
	mux.HandleFunc("GET /repos/sifatulrabbi/hello/deployments", func(w http.ResponseWriter, r *http.Request) {
		f.requireToken(r)
		f.lastQuery = r.URL.RawQuery
		io.WriteString(w, `[
			{"id": 9, "environment": "production", "ref": "main", "creator": {"login": "github-actions[bot]"}, "payload": "{\"image\":\"ghcr.io/sifatulrabbi/hello@sha256:abc\"}"},
			{"id": 7, "environment": "production", "payload": {"image": "sifatulrabbi/hello:1.0.0"}},
			{"id": 5, "environment": "production", "payload": ""}
		]`)
	})
	mux.HandleFunc("GET /repos/sifatulrabbi/many/deployments", func(w http.ResponseWriter, r *http.Request) {
		f.requireToken(r)
		page := r.URL.Query().Get("page")
		f.pagesServed = append(f.pagesServed, page)
		first := map[string]int{"1": 100, "2": 90}[page]
		count := map[string]int{"1": 10, "2": 2}[page]
		var list []map[string]any
		for id := first; id > first-count; id-- {
			list = append(list, map[string]any{"id": id, "environment": "production"})
		}
		json.NewEncoder(w).Encode(list)
	})
	mux.HandleFunc("GET /repos/sifatulrabbi/hello/deployments/7/statuses", func(w http.ResponseWriter, r *http.Request) {
		f.requireToken(r)
		io.WriteString(w, `[{"state": "success"}]`)
	})
	mux.HandleFunc("GET /repos/sifatulrabbi/hello/deployments/9/statuses", func(w http.ResponseWriter, r *http.Request) {
		f.requireToken(r)
		io.WriteString(w, `[]`)
	})
	mux.HandleFunc("POST /repos/sifatulrabbi/hello/deployments/9/statuses", func(w http.ResponseWriter, r *http.Request) {
		f.requireToken(r)
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.statuses = append(f.statuses, body)
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{}`)
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeGitHubAPI) requireToken(r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ghs_token") {
		f.t.Errorf("%s %s authorized with %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
	}
}

func verifyJWT(t *testing.T, jwt string) map[string]any {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", jwt)
	}
	var header map[string]any
	decodeSegment(t, parts[0], &header)
	if header["alg"] != "RS256" {
		t.Fatalf("alg %v", header["alg"])
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&testKey.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("signature: %v", err)
	}
	var claims map[string]any
	decodeSegment(t, parts[1], &claims)
	return claims
}

func decodeSegment(t *testing.T, seg string, v any) {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}

func newClient(api *fakeGitHubAPI, c *clock) *githubapp.Client {
	return githubapp.New(api.URL, githubapp.App{ID: "123", InstallationID: 456, PrivateKey: testKey}, api.Client(), c.Now)
}

func TestAppJWTIsSignedAndShortLived(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	jwt, err := githubapp.App{ID: "123", PrivateKey: testKey}.JWT(now)
	if err != nil {
		t.Fatal(err)
	}
	claims := verifyJWT(t, jwt)
	iat, exp := int64(claims["iat"].(float64)), int64(claims["exp"].(float64))
	if iat > now.Unix() || iat < now.Add(-time.Minute).Unix() {
		t.Errorf("iat %v should be backdated up to a minute for clock drift", time.Unix(iat, 0))
	}
	if exp <= now.Unix() || exp > now.Add(10*time.Minute).Unix() {
		t.Errorf("exp %v must be within GitHub's 10 minute maximum", time.Unix(exp, 0))
	}
}

func TestInstallationTokenIsReusedUntilNearExpiryThenRefreshed(t *testing.T) {
	c := &clock{now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	api := newFakeGitHubAPI(t, c)
	client := newClient(api, c)
	ctx := context.Background()

	collect(client.ListDeployments(ctx, "sifatulrabbi/hello", "production"))
	c.now = c.now.Add(50 * time.Minute)
	collect(client.ListDeployments(ctx, "sifatulrabbi/hello", "production"))
	if api.tokensIssued != 1 {
		t.Fatalf("issued %d tokens, want the first one reused", api.tokensIssued)
	}

	c.now = c.now.Add(6 * time.Minute)
	collect(client.ListDeployments(ctx, "sifatulrabbi/hello", "production"))
	if api.tokensIssued != 2 {
		t.Fatalf("issued %d tokens, want a refresh within 5 minutes of expiry", api.tokensIssued)
	}
}

func TestListDeploymentsReadsImageRefAndCreator(t *testing.T) {
	c := &clock{now: time.Now()}
	api := newFakeGitHubAPI(t, c)

	got, err := collect(newClient(api, c).ListDeployments(context.Background(), "sifatulrabbi/hello", "production"))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(api.lastQuery, "environment=production") {
		t.Errorf("query %q does not filter by environment", api.lastQuery)
	}
	want := []deployagent.Deployment{
		{ID: 9, Environment: "production", Image: "ghcr.io/sifatulrabbi/hello@sha256:abc", Ref: "main", Creator: "github-actions[bot]"},
		{ID: 7, Environment: "production", Image: "sifatulrabbi/hello:1.0.0"},
		{ID: 5, Environment: "production", Image: ""},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestListDeploymentsPagesOnlyAsFarAsTheCallerReads(t *testing.T) {
	c := &clock{now: time.Now()}
	api := newFakeGitHubAPI(t, c)
	client := newClient(api, c)

	for range client.ListDeployments(context.Background(), "sifatulrabbi/many", "production") {
		break
	}
	if !slices.Equal(api.pagesServed, []string{"1"}) {
		t.Fatalf("served pages %v for a caller that read one Deployment", api.pagesServed)
	}

	all, err := collect(client.ListDeployments(context.Background(), "sifatulrabbi/many", "production"))
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 12 || all[0].ID != 100 || all[11].ID != 89 {
		t.Fatalf("got %+v", all)
	}
}

func collect(list iter.Seq2[deployagent.Deployment, error]) ([]deployagent.Deployment, error) {
	var out []deployagent.Deployment
	for d, err := range list {
		if err != nil {
			return out, err
		}
		out = append(out, d)
	}
	return out, nil
}

func TestLatestState(t *testing.T) {
	c := &clock{now: time.Now()}
	client := newClient(newFakeGitHubAPI(t, c), c)

	reported, _ := client.LatestState(context.Background(), "sifatulrabbi/hello", 7)
	fresh, _ := client.LatestState(context.Background(), "sifatulrabbi/hello", 9)

	if reported != deployagent.Success || fresh != "" {
		t.Fatalf("reported %q fresh %q", reported, fresh)
	}
}

func TestCreateStatus(t *testing.T) {
	c := &clock{now: time.Now()}
	api := newFakeGitHubAPI(t, c)

	err := newClient(api, c).CreateStatus(context.Background(), "sifatulrabbi/hello", 9, deployagent.Status{State: deployagent.Success, Description: "Running hello"})
	if err != nil {
		t.Fatal(err)
	}

	if len(api.statuses) != 1 || api.statuses[0]["state"] != "success" || api.statuses[0]["description"] != "Running hello" {
		t.Fatalf("statuses %v", api.statuses)
	}
}

func TestAPIErrorsCarryGitHubsMessage(t *testing.T) {
	c := &clock{now: time.Now()}
	api := newFakeGitHubAPI(t, c)

	_, err := collect(newClient(api, c).ListDeployments(context.Background(), "sifatulrabbi/other", "production"))

	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err %v", err)
	}
}

func TestParsePrivateKeyFromKeychainValue(t *testing.T) {
	for name, block := range map[string]*pem.Block{
		"PKCS#1 as GitHub issues it": {Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(testKey)},
		"PKCS#8":                     {Type: "PRIVATE KEY", Bytes: must(x509.MarshalPKCS8PrivateKey(testKey))},
	} {
		t.Run(name, func(t *testing.T) {
			value := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(block)) + "\n"

			key, err := githubapp.ParsePrivateKey([]byte(value))
			if err != nil {
				t.Fatal(err)
			}
			if !key.Equal(testKey) {
				t.Fatal("parsed a different key")
			}
		})
	}
}

func TestParsePrivateKeyRejectsARawPEM(t *testing.T) {
	_, err := githubapp.ParsePrivateKey(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(testKey)}))
	if err == nil || !strings.Contains(err.Error(), "base64") {
		t.Fatalf("err %v", err)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
