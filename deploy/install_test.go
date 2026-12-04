package deploy

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	tag          = "v9.9.9"
	remoteRepo   = "ghcr.io/sifatulrabbi/myrunner-base"
	newImage     = remoteRepo + "@sha256:new"
	releaseImage = "myrunner-base:release"
)

type host struct {
	state   string
	home    string
	release string
	fakes   string
}

func newHost(t *testing.T, images ...string) host {
	t.Helper()
	fakes, err := filepath.Abs("testdata/bin")
	if err != nil {
		t.Fatal(err)
	}
	h := host{state: t.TempDir(), home: t.TempDir(), release: t.TempDir(), fakes: fakes}
	h.write(t, filepath.Join(h.state, "images"), strings.Join(images, "\n")+"\n")
	h.write(t, filepath.Join(h.state, "loaded"), "")
	h.write(t, filepath.Join(h.home, ".config/myrunner/myrunner.yaml"), "vm:\n  image: "+releaseImage+"\n")
	h.publishRelease(t)
	return h
}

func (h host) write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (h host) publishRelease(t *testing.T) {
	t.Helper()
	plist, err := os.ReadFile("myrunner.plist")
	if err != nil {
		t.Fatal(err)
	}
	assets := map[string]string{
		"myrunner":       "#!/bin/sh\necho 'myrunner " + tag + "'\n",
		"myrunner.plist": string(plist),
		"base-image.txt": newImage + "\n",
	}
	var sums strings.Builder
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for name := range assets {
			if !yield(name) {
				return
			}
		}
	}) {
		h.write(t, filepath.Join(h.release, name), assets[name])
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256([]byte(assets[name])), name)
	}
	h.write(t, filepath.Join(h.release, "SHA256SUMS"), sums.String())
}

func (h host) install(t *testing.T) (int, string) {
	t.Helper()
	cmd := exec.Command("sh", "install.sh", tag)
	cmd.Env = []string{
		"PATH=" + h.fakes + ":/usr/bin:/bin",
		"HOME=" + h.home,
		"FAKE_STATE=" + h.state,
		"MYRUNNER_RELEASE_URL=file://" + h.release,
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), string(out)
}

func (h host) images(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(h.state, "images"))
	if err != nil {
		t.Fatal(err)
	}
	images := strings.Fields(strings.ReplaceAll(string(data), " ", "="))
	slices.Sort(images)
	return images
}

func (h host) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(h.state, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func indexOf(calls []string, prefix string) int {
	return slices.IndexFunc(calls, func(call string) bool { return strings.HasPrefix(call, prefix) })
}

func TestUpgradeLeavesOnlyTheNewBaseImageAfterMyrunnerIsBackUp(t *testing.T) {
	h := newHost(t,
		releaseImage+" sha256:old",
		remoteRepo+"@sha256:older sha256:older",
		remoteRepo+":v0.1.0 sha256:oldest",
		"myrunner-base:dev sha256:dev",
	)

	code, out := h.install(t)

	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if got, want := h.images(t), []string{"myrunner-base:dev=sha256:dev", releaseImage + "=sha256:new"}; !slices.Equal(got, want) {
		t.Errorf("images %q, want only the new release image and the untouched local dev build %q", got, want)
	}
	calls := h.calls(t)
	tagged, restarted := indexOf(calls, "container image tag "+newImage+" "+releaseImage), indexOf(calls, "launchctl bootstrap")
	deleted, pruned := indexOf(calls, "container image delete"), indexOf(calls, "container image prune")
	if tagged < 0 || restarted < tagged || deleted < restarted || pruned < deleted {
		t.Errorf("calls %q; want tag, restart, delete the previous images, then prune", calls)
	}
}

func TestFailingToRemoveThePreviousBaseImagesWarnsButLeavesMyrunnerRunning(t *testing.T) {
	h := newHost(t, releaseImage+" sha256:old")
	h.write(t, filepath.Join(h.state, "delete-fails"), "")

	code, out := h.install(t)

	if code != 0 || !strings.Contains(out, "warning: removing the previous base images failed") {
		t.Errorf("exit %d:\n%s\nwant a successful install with a warning", code, out)
	}
	if _, err := os.Stat(filepath.Join(h.state, "loaded")); err != nil {
		t.Error("myrunner is not loaded after the install")
	}
}
