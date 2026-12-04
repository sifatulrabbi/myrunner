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

const (
	gateHook        = "/usr/local/libexec/myrunner/job-started.sh"
	privateGateHook = "/usr/local/libexec/myrunner/job-started-private-repos-only.sh"
	refusalFile     = "/run/myrunner/trigger-refused"
)

type fakeVM struct{ root string }

func newFakeVM(t *testing.T, runner string, hooks ...string) fakeVM {
	t.Helper()
	vm := fakeVM{root: t.TempDir()}
	vm.write(t, "/opt/actions-runner/run.sh", "#!/bin/sh\nprintf 'runner started, hook=%s\\n' \"$ACTIONS_RUNNER_HOOK_JOB_STARTED\"\n"+runner, 0o755)
	for _, hook := range hooks {
		vm.write(t, hook, "#!/bin/sh\n", 0o755)
	}
	if err := os.MkdirAll(filepath.Join(vm.root, filepath.Dir(refusalFile)), 0o755); err != nil {
		t.Fatal(err)
	}
	return vm
}

func (vm fakeVM) write(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	full := filepath.Join(vm.root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func (vm fakeVM) runJob(t *testing.T, args ...string) (int, string) {
	t.Helper()
	return runJobWith(t, []string{"MYRUNNER_ROOT=" + vm.root}, "ZW5jb2RlZC1qaXQ=", args...)
}

func TestRunJobAlwaysHooksTheTrustedTriggerGate(t *testing.T) {
	vm := newFakeVM(t, "", gateHook, privateGateHook)
	for _, tc := range []struct {
		args []string
		hook string
	}{
		{nil, gateHook},
		{[]string{"--private-repos-only"}, privateGateHook},
	} {
		code, out := vm.runJob(t, tc.args...)
		if code != 0 || strings.TrimSpace(out) != "runner started, hook="+vm.root+tc.hook {
			t.Errorf("args %q: exit %d, %q; want the runner started with hook %s", tc.args, code, out, tc.hook)
		}
	}
}

func TestRunJobRefusesToStartTheRunnerWithoutAnExecutableGateHook(t *testing.T) {
	notExecutable := newFakeVM(t, "")
	notExecutable.write(t, gateHook, "#!/bin/sh\n", 0o644)
	for name, tc := range map[string]struct {
		vm   fakeVM
		args []string
	}{
		"hook missing":         {newFakeVM(t, "", privateGateHook), nil},
		"private hook missing": {newFakeVM(t, "", gateHook), []string{"--private-repos-only"}},
		"hook not executable":  {notExecutable, nil},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := tc.vm.runJob(t, tc.args...)
			if code == 0 || strings.Contains(out, "runner started") || !strings.Contains(out, "gate hook") {
				t.Errorf("exit %d, %q; want a refusal to start without the gate hook", code, out)
			}
		})
	}
}

func TestRunJobReportsTheGatesRefusalAfterTheRunnerIsKilled(t *testing.T) {
	gateKillsTheRunner := "printf 'refused push to refs/heads/gate-demo\\n' > \"$MYRUNNER_ROOT/run/myrunner/trigger-refused\"\nkill -9 $$\n"
	vm := newFakeVM(t, gateKillsTheRunner, gateHook)
	code, out := vm.runJob(t)
	if code == 0 || !strings.Contains(out, "refused push to refs/heads/gate-demo") {
		t.Errorf("exit %d, %q; want a non-zero exit naming the refusal", code, out)
	}
}

func TestRunJobIgnoresARefusalLeftBeforeTheRunnerStarted(t *testing.T) {
	vm := newFakeVM(t, "", gateHook)
	vm.write(t, refusalFile, "refused something long ago\n", 0o644)
	if code, out := vm.runJob(t); code != 0 || strings.Contains(out, "refused") {
		t.Errorf("exit %d, %q; want the runner's clean exit", code, out)
	}
}

func TestRunJobGivesTheRunnerAProxyThatDockerContainersCanReachWhenDockerIsEnabled(t *testing.T) {
	const (
		loopbackProxy  = "http://127.0.0.1:3128"
		containerProxy = "http://172.17.0.1:3128"
	)
	proxyVars := []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY"}
	vm := newFakeVM(t, "env\n", gateHook)
	for docker, want := range map[string]string{"enabled": containerProxy, "disabled": loopbackProxy} {
		env := []string{"MYRUNNER_ROOT=" + vm.root, "MYRUNNER_DOCKER=" + docker, "MYRUNNER_CONTAINER_EGRESS_PROXY=" + containerProxy}
		for _, name := range proxyVars {
			env = append(env, name+"="+loopbackProxy)
		}
		code, out := runJobWith(t, env, "ZW5jb2RlZC1qaXQ=")
		if code != 0 {
			t.Fatalf("Docker %s: exit %d, %s", docker, code, out)
		}
		for _, name := range proxyVars {
			if !strings.Contains(out, "\n"+name+"="+want+"\n") {
				t.Errorf("Docker %s: the runner did not get %s=%s:\n%s", docker, name, want, out)
			}
		}
	}
}

func TestRunJobPassesOnTheRunnersExitCode(t *testing.T) {
	vm := newFakeVM(t, "exit 7\n", gateHook)
	if code, out := vm.runJob(t); code != 7 {
		t.Errorf("exit %d, %q; want the runner's 7", code, out)
	}
}

func TestRunJobAsksTheRunnerForADistinctExitCodeWhenGitHubDeprecatesItsVersion(t *testing.T) {
	vm := newFakeVM(t, "echo \"deprecated_exit_code=$ACTIONS_RUNNER_RETURN_VERSION_DEPRECATED_EXIT_CODE\"\n", gateHook)
	if code, out := vm.runJob(t); code != 0 || !strings.Contains(out, "deprecated_exit_code=1\n") {
		t.Errorf("exit %d, %q; want the runner started with ACTIONS_RUNNER_RETURN_VERSION_DEPRECATED_EXIT_CODE=1", code, out)
	}
}
