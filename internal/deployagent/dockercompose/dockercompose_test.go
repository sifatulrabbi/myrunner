package dockercompose_test

import (
	"context"
	"encoding/json"
	"io"
	"iter"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/deployagent"
	"github.com/sifatulrabbi/myrunner/internal/deployagent/dockercompose"
)

func TestProbe(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer healthy.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer broken.Close()
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close()
	rt := dockercompose.New(t.TempDir())

	if err := rt.Probe(context.Background(), healthy.URL); err != nil {
		t.Errorf("healthy: %v", err)
	}
	if err := rt.Probe(context.Background(), broken.URL); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("503: %v", err)
	}
	if err := rt.Probe(context.Background(), closed.URL); err == nil {
		t.Error("closed port reported healthy")
	}
}

type oneDeployment struct {
	deployagent.Deployment
	statuses []deployagent.Status
}

func (o *oneDeployment) ListDeployments(context.Context, string, string) iter.Seq2[deployagent.Deployment, error] {
	return func(yield func(deployagent.Deployment, error) bool) { yield(o.Deployment, nil) }
}

func (o *oneDeployment) LatestState(context.Context, string, int64) (deployagent.State, error) {
	if len(o.statuses) == 0 {
		return "", nil
	}
	return o.statuses[len(o.statuses)-1].State, nil
}

func (o *oneDeployment) CreateStatus(_ context.Context, _ string, _ int64, s deployagent.Status) error {
	o.statuses = append(o.statuses, s)
	return nil
}

func TestDeployAgentAppliesDeploymentsWithDocker(t *testing.T) {
	if os.Getenv("DEPLOY_AGENT_DOCKER") != "1" {
		t.Skip("set DEPLOY_AGENT_DOCKER=1 to run against the local Docker daemon")
	}
	port := freePort(t)
	dir := t.TempDir()
	project := "deploy-agent-test-" + port
	appDir := filepath.Join(dir, project)
	os.Mkdir(appDir, 0o755)
	write(t, filepath.Join(appDir, "compose.yaml"), `services:
  web:
    image: stefanprodan/podinfo:6.7.0
    ports: ["127.0.0.1:`+port+`:9898"]
`)
	write(t, filepath.Join(appDir, ".env"), "PODINFO_UI_MESSAGE=from-env-file\n")
	t.Cleanup(func() {
		exec.Command("docker", "compose", "--project-directory", appDir, "down", "--remove-orphans").Run()
	})
	app := deployagent.App{
		Name: project, Repo: "sifatulrabbi/hello", Environment: "production",
		ComposeDir: appDir, Service: "web", EnvFile: filepath.Join(appDir, ".env"), DeployTimeout: 5 * time.Minute,
		HealthCheck: deployagent.HealthCheck{URL: "http://127.0.0.1:" + port + "/healthz", Timeout: time.Minute, Interval: time.Second},
	}
	rt := dockercompose.New(filepath.Join(dir, "state"))
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	for i, image := range []string{"stefanprodan/podinfo:6.7.1", "ghcr.io/stefanprodan/podinfo:6.7.0"} {
		app.ImageRepository = image[:strings.LastIndex(image, ":")]
		gh := &oneDeployment{Deployment: deployagent.Deployment{ID: int64(i + 1), Environment: "production", Image: image}}
		deployagent.New([]deployagent.App{app}, gh, rt, deployagent.SystemClock{}, log).Poll(context.Background())

		if last := gh.statuses[len(gh.statuses)-1]; last.State != deployagent.Success {
			t.Fatalf("%s: %+v", image, gh.statuses)
		}
		info := podinfo(t, port)
		if !strings.HasSuffix(image, ":"+info.Version) || info.Message != "from-env-file" {
			t.Fatalf("%s: running %+v", image, info)
		}
	}
	if raw, _ := os.ReadFile(filepath.Join(appDir, "compose.yaml")); !strings.Contains(string(raw), "podinfo:6.7.0") || strings.Contains(string(raw), "6.7.1") {
		t.Fatalf("compose file was edited:\n%s", raw)
	}
}

func TestComposeApplyFailsForUnknownService(t *testing.T) {
	if os.Getenv("DEPLOY_AGENT_DOCKER") != "1" {
		t.Skip("set DEPLOY_AGENT_DOCKER=1 to run against the local Docker daemon")
	}
	appDir := t.TempDir()
	write(t, filepath.Join(appDir, "compose.yaml"), "services:\n  web:\n    image: stefanprodan/podinfo:6.7.0\n")
	write(t, filepath.Join(appDir, ".env"), "")
	rt := dockercompose.New(t.TempDir())

	err := rt.Apply(context.Background(), deployagent.App{Name: "x", ComposeDir: appDir, Service: "api", EnvFile: filepath.Join(appDir, ".env")}, "stefanprodan/podinfo:6.7.0")

	if err == nil {
		t.Fatal("applied a service the compose file does not define")
	}
}

func TestPullFailsForMissingImage(t *testing.T) {
	if os.Getenv("DEPLOY_AGENT_DOCKER") != "1" {
		t.Skip("set DEPLOY_AGENT_DOCKER=1 to run against the local Docker daemon")
	}
	err := dockercompose.New(t.TempDir()).Pull(context.Background(), "ghcr.io/stefanprodan/podinfo:0.0.0-does-not-exist")
	if err == nil {
		t.Fatal("pulled a tag that does not exist")
	}
}

func TestApplyFailsWithoutAComposeFile(t *testing.T) {
	err := dockercompose.New(t.TempDir()).Apply(context.Background(), deployagent.App{Name: "x", ComposeDir: t.TempDir(), Service: "web"}, "nginx")
	if err == nil || !strings.Contains(err.Error(), "compose.yaml") {
		t.Fatalf("err %v", err)
	}
}

type podinfoInfo struct {
	Version string `json:"version"`
	Message string `json:"message"`
}

func podinfo(t *testing.T, port string) podinfoInfo {
	t.Helper()
	resp, err := http.Get("http://127.0.0.1:" + port + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var info podinfoInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return info
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestApplyKeepsItsStatePrivateEvenWhenItAlreadyExists(t *testing.T) {
	appDir := t.TempDir()
	write(t, filepath.Join(appDir, "compose.yaml"), "services:\n  web:\n    image: nginx\n")
	stateDir := filepath.Join(t.TempDir(), "state")
	os.Mkdir(stateDir, 0o755)
	override := filepath.Join(stateDir, "hello.compose.override.yaml")
	write(t, override, "")
	os.Chmod(override, 0o644)
	stopped, cancel := context.WithCancel(context.Background())
	cancel()

	dockercompose.New(stateDir).Apply(stopped, deployagent.App{Name: "hello", ComposeDir: appDir, Service: "web", EnvFile: "/srv/hello/.env"}, "nginx:1.27")

	for path, want := range map[string]os.FileMode{stateDir: 0o700, override: 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s: %v, want %v", path, info.Mode().Perm(), want)
		}
	}
}
