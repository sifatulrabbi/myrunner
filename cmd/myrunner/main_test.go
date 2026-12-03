package main_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestVersionFlagPrintsTheVersionSetAtBuildTime(t *testing.T) {
	for name, tc := range map[string]struct {
		ldflags string
		want    string
	}{
		"release build": {"-X main.version=v1.2.3", "myrunner v1.2.3"},
		"plain build":   {"", "myrunner dev"},
	} {
		t.Run(name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "myrunner")
			if raw, err := exec.Command("go", "build", "-ldflags", tc.ldflags, "-o", bin, ".").CombinedOutput(); err != nil {
				t.Fatalf("go build: %v\n%s", err, raw)
			}
			out, err := exec.Command(bin, "-version", "-config", "/nonexistent/myrunner.yaml").CombinedOutput()
			if err != nil {
				t.Fatalf("myrunner -version: %v\n%s", err, out)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Errorf("myrunner -version printed %q, want %q", got, tc.want)
			}
		})
	}
}
