package dockercompose

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/sifatulrabbi/myrunner/internal/deployagent"
)

var composeFileNames = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

var composeOverrideFileNames = []string{"compose.override.yaml", "compose.override.yml", "docker-compose.override.yaml", "docker-compose.override.yml"}

type Runtime struct {
	stateDir string
	http     *http.Client
}

func New(stateDir string) *Runtime {
	return &Runtime{stateDir: stateDir, http: &http.Client{Timeout: 5 * time.Second}}
}

func (r *Runtime) Pull(ctx context.Context, image string) error {
	return run(ctx, "docker", "pull", image)
}

func (r *Runtime) Apply(ctx context.Context, app deployagent.App, image string) error {
	base := firstExisting(app.ComposeDir, composeFileNames)
	if base == "" {
		return fmt.Errorf("no %s in %s", strings.Join(composeFileNames, ", "), app.ComposeDir)
	}
	override, err := r.writeOverride(app, image)
	if err != nil {
		return err
	}
	args := []string{"compose", "--project-directory", app.ComposeDir, "-f", base}
	if userOverride := firstExisting(app.ComposeDir, composeOverrideFileNames); userOverride != "" {
		args = append(args, "-f", userOverride)
	}
	args = append(args, "-f", override, "up", "--detach", "--no-deps", "--pull", "never", app.Service)
	return run(ctx, "docker", args...)
}

func (r *Runtime) writeOverride(app deployagent.App, image string) (string, error) {
	override := map[string]any{"services": map[string]any{app.Service: map[string]any{
		"image":    image,
		"env_file": []string{app.EnvFile},
	}}}
	raw, err := yaml.Marshal(override)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(r.stateDir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(r.stateDir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(r.stateDir, app.Name+".compose.override.yaml")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return "", err
	}
	return path, os.Chmod(path, 0o600)
}

func (r *Runtime) Probe(ctx context.Context, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return nil
}

func firstExisting(dir string, names []string) string {
	for _, name := range names {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

func run(ctx context.Context, name string, args ...string) error {
	var output bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, args[0], err, lastLine(output.String()))
	}
	return nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}
