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

func TestSmokescreenListensOnlyOnTheConfiguredAddressAndAcceptsClientsWithoutTLSRoles(t *testing.T) {
	got, err := egressproxy.SmokescreenConfig("127.0.0.1:4750", "/state/egress/acl.yaml")
	if err != nil {
		t.Fatal(err)
	}

	want := `ip: 127.0.0.1
port: 4750
acl_file: /state/egress/acl.yaml
allow_missing_role: true
`
	if string(got) != want {
		t.Fatalf("config:\n%s\nwant:\n%s", got, want)
	}
}
