package baseimage

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const usageExitCode = 2

func runJob(t *testing.T, stdin string, args ...string) (int, string) {
	t.Helper()
	return runJobWith(t, nil, stdin, args...)
}

func runJobWith(t *testing.T, env []string, stdin string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{"run-job"}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), string(out)
}

func TestRunJobAcceptsTheJITConfigOnStdinWithOrWithoutATrailingNewline(t *testing.T) {
	for _, stdin := range []string{"ZW5jb2RlZC1qaXQ=", "ZW5jb2RlZC1qaXQ=\n"} {
		if code, out := runJob(t, stdin); code == usageExitCode || strings.Contains(out, "usage:") {
			t.Errorf("stdin %q was rejected: exit %d, %s", stdin, code, out)
		}
	}
}

func TestRunJobRefusesAMissingJITConfigOrOneOnTheCommandLine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stdin string
		args  []string
	}{
		{"empty stdin", "", nil},
		{"blank line", "\n", nil},
		{"config as an argument", "", []string{"ZW5jb2RlZC1qaXQ="}},
		{"config after the private repos flag", "", []string{"--private-repos-only", "ZW5jb2RlZC1qaXQ="}},
		{"unknown flag", "ZW5jb2RlZC1qaXQ=", []string{"--any-repo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code, out := runJob(t, tc.stdin, tc.args...); code != usageExitCode || !strings.Contains(out, "usage:") {
				t.Errorf("exit %d, %s; want the usage error", code, out)
			}
		})
	}
}

func TestRunJobAlwaysHooksTheTrustedTriggerGate(t *testing.T) {
	runnerDir := t.TempDir()
	fakeRunner := "#!/bin/sh\nprintf 'hook=%s\\n' \"$ACTIONS_RUNNER_HOOK_JOB_STARTED\"\n"
	if err := os.WriteFile(filepath.Join(runnerDir, "run.sh"), []byte(fakeRunner), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"MYRUNNER_RUNNER_DIR=" + runnerDir}
	for _, tc := range []struct {
		args []string
		hook string
	}{
		{nil, "/usr/local/libexec/myrunner/job-started.sh"},
		{[]string{"--private-repos-only"}, "/usr/local/libexec/myrunner/job-started-private-repos-only.sh"},
	} {
		code, out := runJobWith(t, env, "ZW5jb2RlZC1qaXQ=", tc.args...)
		if code != 0 || strings.TrimSpace(out) != "hook="+tc.hook {
			t.Errorf("args %q: exit %d, %q; want the runner started with hook %s", tc.args, code, out, tc.hook)
		}
	}
}
