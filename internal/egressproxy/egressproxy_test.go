package egressproxy_test

import (
	"testing"

	"github.com/sifatulrabbi/myrunner/internal/egressproxy"
)

func TestACLEnforcesOnlyTheAllowlist(t *testing.T) {
	got := string(egressproxy.ACL([]string{"github.com", "*.actions.githubusercontent.com"}))

	want := `version: v2
services: []
default:
    project: myrunner
    action: enforce
    allow:
        - domains:
            - github.com
            - '*.actions.githubusercontent.com'
`
	if got != want {
		t.Fatalf("ACL:\n%s\nwant:\n%s", got, want)
	}
}
