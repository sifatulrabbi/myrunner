package baseimage

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

const usageExitCode = 2

func runJob(t *testing.T, stdin string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{"run-job"}, args...)...)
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code, out := runJob(t, tc.stdin, tc.args...); code != usageExitCode || !strings.Contains(out, "usage:") {
				t.Errorf("exit %d, %s; want the usage error", code, out)
			}
		})
	}
}
