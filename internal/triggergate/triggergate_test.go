package triggergate_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sifatulrabbi/myrunner/internal/triggergate"
)

func payload(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestOnlyTrustedTriggersAreAllowed(t *testing.T) {
	for _, tc := range []struct {
		event, payload string
		refusal        string
	}{
		{"pull_request", "pull_request_same_repo_into_main", ""},
		{"push", "push_to_main", ""},
		{"workflow_dispatch", "workflow_dispatch_on_main", ""},
		{"pull_request", "pull_request_from_fork", "pull_request from the fork unsafePtr/runner"},
		{"pull_request", "pull_request_same_repo_into_release", "pull_request into release"},
		{"push", "push_to_branch", "push to refs/heads/gate-demo"},
		{"push", "push_tag", "push to refs/tags/v1.0.0"},
		{"workflow_dispatch", "workflow_dispatch_on_branch", "workflow_dispatch on refs/heads/gate-demo"},
		{"pull_request_target", "pull_request_same_repo_into_main", "pull_request_target"},
		{"pull_request_target", "pull_request_from_fork", "pull_request_target"},
		{"workflow_run", "push_to_main", "workflow_run"},
		{"issue_comment", "push_to_main", "issue_comment"},
	} {
		t.Run(tc.event+"/"+tc.payload, func(t *testing.T) {
			err := triggergate.Check(tc.event, payload(t, tc.payload), triggergate.Policy{})
			switch {
			case tc.refusal == "" && err != nil:
				t.Errorf("refused a Trusted trigger: %v", err)
			case tc.refusal != "" && err == nil:
				t.Error("allowed an untrusted trigger")
			case tc.refusal != "" && !strings.Contains(err.Error(), tc.refusal):
				t.Errorf("refusal %q does not name %q", err, tc.refusal)
			}
		})
	}
}

func TestPullRequestWhoseForkWasDeletedIsRefused(t *testing.T) {
	deletedFork := `{"pull_request": {
		"head": {"ref": "main", "repo": null},
		"base": {"ref": "main", "repo": {"id": 1482423918, "full_name": "sifatulrabbi/myrunner-canary"}}},
		"repository": {"id": 1482423918, "full_name": "sifatulrabbi/myrunner-canary"}}`
	if err := triggergate.Check("pull_request", []byte(deletedFork), triggergate.Policy{}); err == nil {
		t.Error("allowed a pull request with no head repository")
	}
}

func TestUnreadableEventsAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		event   string
		payload []byte
	}{
		"no event name":       {"", payload(t, "push_to_main")},
		"no payload":          {"push", nil},
		"payload is not JSON": {"push", []byte("refs/heads/main")},
		"payload has no ref":  {"push", []byte(`{"repository": {"full_name": "sifatulrabbi/myrunner-canary"}}`)},
	} {
		t.Run(name, func(t *testing.T) {
			if err := triggergate.Check(tc.event, tc.payload, triggergate.Policy{}); err == nil {
				t.Error("allowed")
			}
		})
	}
}

func TestPrivateReposOnlyRefusesPublicRepos(t *testing.T) {
	privateOnly := triggergate.Policy{PrivateReposOnly: true}

	err := triggergate.Check("push", payload(t, "push_to_main"), privateOnly)
	if err == nil || !strings.Contains(err.Error(), "sifatulrabbi/myrunner-canary is public") {
		t.Errorf("public repo: %v, want a refusal naming the public repo", err)
	}
	if err := triggergate.Check("push", payload(t, "push_to_main_in_private_repo"), privateOnly); err != nil {
		t.Errorf("private repo refused: %v", err)
	}
}
