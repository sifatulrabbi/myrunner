package baseimage

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	newSHA   = "1111111111111111111111111111111111111111111111111111111111111111"
	otherSHA = "2222222222222222222222222222222222222222222222222222222222222222"
)

type runnerRelease struct {
	tag         string
	bodySHA     string
	assetDigest string
	assetName   string
}

func newerRelease() runnerRelease {
	return runnerRelease{
		tag:         "v2.339.0",
		bodySHA:     newSHA,
		assetDigest: "sha256:" + newSHA,
		assetName:   "actions-runner-linux-arm64-2.339.0.tar.gz",
	}
}

func (r runnerRelease) json(t *testing.T) string {
	t.Helper()
	body := "## Linux arm64\n"
	if r.bodySHA != "" {
		body += "- actions-runner-linux-arm64-" + strings.TrimPrefix(r.tag, "v") + ".tar.gz <!-- BEGIN SHA linux-arm64 -->" + r.bodySHA + "<!-- END SHA linux-arm64 -->\n"
	}
	body += "- actions-runner-linux-arm-x.tar.gz <!-- BEGIN SHA linux-arm -->" + otherSHA + "<!-- END SHA linux-arm -->\n"
	assets := []map[string]any{{"name": "actions-runner-linux-x64-x.tar.gz", "digest": "sha256:" + otherSHA}}
	if r.assetName != "" {
		assets = append(assets, map[string]any{"name": r.assetName, "digest": r.assetDigest})
	}
	out, err := json.Marshal(map[string]any{"tag_name": r.tag, "body": body, "assets": assets})
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func pinnedContainerfile(t *testing.T) (path, original string) {
	t.Helper()
	data, err := os.ReadFile("Containerfile")
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "Containerfile")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path, string(data)
}

func updateRunner(t *testing.T, containerfile, release string) (int, string, string) {
	t.Helper()
	cmd := exec.Command("sh", "update-runner", containerfile)
	cmd.Stdin = strings.NewReader(release)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

var pinnedVersion = regexp.MustCompile(`(?m)^ARG RUNNER_VERSION=(.+)$`)

func TestUpdateRunnerPinsANewerReleasesVersionAndChecksum(t *testing.T) {
	path, original := pinnedContainerfile(t)
	oldVersion := pinnedVersion.FindStringSubmatch(original)[1]
	oldSHA := regexp.MustCompile(`(?m)^ARG RUNNER_SHA256=(.+)$`).FindStringSubmatch(original)[1]

	code, stdout, stderr := updateRunner(t, path, newerRelease().json(t))

	if code != 0 || stdout != "2.339.0\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q; want the new version printed", code, stdout, stderr)
	}
	want := strings.Replace(original, "ARG RUNNER_VERSION="+oldVersion+"\n", "ARG RUNNER_VERSION=2.339.0\n", 1)
	want = strings.Replace(want, "ARG RUNNER_SHA256="+oldSHA+"\n", "ARG RUNNER_SHA256="+newSHA+"\n", 1)
	if got := read(t, path); got != want {
		t.Errorf("Containerfile changed beyond the two runner pins:\n%s", got)
	}
}

func TestUpdateRunnerLeavesTheContainerfileAloneWhenThePinnedReleaseIsTheLatest(t *testing.T) {
	path, original := pinnedContainerfile(t)
	release := newerRelease()
	release.tag = "v" + pinnedVersion.FindStringSubmatch(original)[1]
	release.assetName = "actions-runner-linux-arm64-" + strings.TrimPrefix(release.tag, "v") + ".tar.gz"

	code, stdout, stderr := updateRunner(t, path, release.json(t))

	if code != 0 || stdout != "" {
		t.Errorf("exit %d, stdout %q, stderr %q; want a silent success", code, stdout, stderr)
	}
	if read(t, path) != original {
		t.Error("the Containerfile changed")
	}
}

func TestUpdateRunnerRefusesReleasesItCannotTrust(t *testing.T) {
	for name, change := range map[string]func(*runnerRelease){
		"an older version":                 func(r *runnerRelease) { r.tag, r.assetName = "v2.300.0", "actions-runner-linux-arm64-2.300.0.tar.gz" },
		"a pre-release version":            func(r *runnerRelease) { r.tag = "v2.339.0-rc.1" },
		"a tag that is not a version":      func(r *runnerRelease) { r.tag = "v2.339.0;rm" },
		"no published linux-arm64 hash":    func(r *runnerRelease) { r.bodySHA = "" },
		"a malformed published hash":       func(r *runnerRelease) { r.bodySHA = "abc" },
		"no linux-arm64 asset":             func(r *runnerRelease) { r.assetName = "" },
		"an asset digest that disagrees":   func(r *runnerRelease) { r.assetDigest = "sha256:" + otherSHA },
		"an asset without a sha256 digest": func(r *runnerRelease) { r.assetDigest = "" },
		"an asset of a different version":  func(r *runnerRelease) { r.assetName = "actions-runner-linux-arm64-2.338.0.tar.gz" },
	} {
		t.Run(name, func(t *testing.T) {
			path, original := pinnedContainerfile(t)
			release := newerRelease()
			change(&release)

			code, stdout, stderr := updateRunner(t, path, release.json(t))

			if code == 0 || stdout != "" || !strings.Contains(stderr, "update-runner:") {
				t.Errorf("exit %d, stdout %q, stderr %q; want a refusal", code, stdout, stderr)
			}
			if read(t, path) != original {
				t.Error("the Containerfile changed")
			}
		})
	}
}

func TestUpdateRunnerRefusesAContainerfileWithoutExactlyOnePinOfEach(t *testing.T) {
	path, original := pinnedContainerfile(t)
	if err := os.WriteFile(path, []byte(original+"ARG RUNNER_VERSION=2.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := updateRunner(t, path, newerRelease().json(t)); code == 0 || stdout != "" {
		t.Errorf("exit %d, stdout %q, stderr %q; want a refusal", code, stdout, stderr)
	}
}
