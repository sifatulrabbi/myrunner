package main_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type binaries struct{ gate, worker string }

func build(t *testing.T) binaries {
	t.Helper()
	dir := t.TempDir()
	bins := binaries{gate: filepath.Join(dir, "trigger-gate"), worker: filepath.Join(dir, "Runner.Worker")}
	for pkg, out := range map[string]string{".": bins.gate, "./testdata/fakeworker": bins.worker} {
		if raw, err := exec.Command("go", "build", "-o", out, pkg).CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v\n%s", pkg, err, raw)
		}
	}
	return bins
}

func (b binaries) runUnderWorker(t *testing.T, eventName, payload string, gateArgs ...string) (continued bool, out string) {
	t.Helper()
	dir := t.TempDir()
	event := filepath.Join(dir, "event.json")
	if err := os.WriteFile(event, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "next-step-ran")
	cmd := exec.Command(b.worker, append([]string{marker, b.gate}, gateArgs...)...)
	cmd.Env = append(os.Environ(), "GITHUB_EVENT_NAME="+eventName, "GITHUB_EVENT_PATH="+event)
	raw, _ := cmd.CombinedOutput()
	_, err := os.Stat(marker)
	return err == nil, string(raw)
}

const stopRunner = "-stop-runner-on-refusal"

func TestRefusedJobCannotRunAnyLaterStep(t *testing.T) {
	bins := build(t)
	for name, tc := range map[string]struct {
		event, payload string
		args           []string
	}{
		"push to a branch":                {"push", `{"ref": "refs/heads/gate-demo"}`, []string{stopRunner}},
		"pull_request_target":             {"pull_request_target", `{}`, []string{stopRunner}},
		"unreadable payload":              {"push", `not json`, []string{stopRunner}},
		"unknown flag after the stop":     {"workflow_dispatch", `{"ref": "refs/heads/main"}`, []string{stopRunner, "-allow-everything"}},
		"unknown flag before the stop":    {"workflow_dispatch", `{"ref": "refs/heads/main"}`, []string{"-allow-everything", stopRunner}},
		"public repo, private repos only": {"workflow_dispatch", `{"ref": "refs/heads/main", "repository": {"private": false}}`, []string{stopRunner, "-private-repos-only"}},
	} {
		t.Run(name, func(t *testing.T) {
			continued, out := bins.runUnderWorker(t, tc.event, tc.payload, tc.args...)
			if continued {
				t.Errorf("a step after the refusal ran; output %q", out)
			}
			if !strings.Contains(out, "::error title=Trusted trigger gate::refused") {
				t.Errorf("output %q does not name the refusal", out)
			}
		})
	}
}

func TestTrustedJobContinues(t *testing.T) {
	continued, out := build(t).runUnderWorker(t, "workflow_dispatch", `{"ref": "refs/heads/main"}`, stopRunner)
	if !continued {
		t.Errorf("the next step did not run; output %q", out)
	}
}

func TestRefusalWithoutTheStopFlagNeverSignalsTheRunner(t *testing.T) {
	bins := build(t)
	for name, args := range map[string][]string{
		"no flags":     nil,
		"unknown flag": {"-allow-everything"},
	} {
		t.Run(name, func(t *testing.T) {
			continued, out := bins.runUnderWorker(t, "pull_request_target", `{}`, args...)
			if !continued {
				t.Errorf("the gate stopped its Runner.Worker ancestor without %s; output %q", stopRunner, out)
			}
			if !strings.Contains(out, "::error title=Trusted trigger gate::refused") {
				t.Errorf("output %q does not name the refusal", out)
			}
		})
	}
}

func TestRefusalOutsideARunnerJustFails(t *testing.T) {
	cmd := exec.Command(build(t).gate)
	cmd.Env = append(os.Environ(), "GITHUB_EVENT_NAME=pull_request_target", "GITHUB_EVENT_PATH=/dev/null")
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 {
		t.Errorf("exit %v (%v), want 1; output %q", cmd.ProcessState, err, out)
	}
}
