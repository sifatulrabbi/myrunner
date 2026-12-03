package egressproxy_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stripe/smokescreen/v2/pkg/smokescreen"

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

func TestSmokescreenListensOnlyOnTheConfiguredAddressAndDeniesEveryNonPublicRange(t *testing.T) {
	got, err := egressproxy.SmokescreenConfig("127.0.0.1:4750", "/state/egress/acl.yaml")
	if err != nil {
		t.Fatal(err)
	}

	want := `ip: 127.0.0.1
port: 4750
acl_file: /state/egress/acl.yaml
allow_missing_role: true
deny_ranges:
    - 0.0.0.0/8
    - 10.0.0.0/8
    - 100.64.0.0/10
    - 127.0.0.0/8
    - 169.254.0.0/16
    - 172.16.0.0/12
    - 192.0.0.0/24
    - 192.168.0.0/16
    - 198.18.0.0/15
    - 224.0.0.0/4
    - 240.0.0.0/4
    - ::/128
    - ::1/128
    - 64:ff9b::/96
    - 64:ff9b:1::/48
    - 2001::/32
    - 2002::/16
    - fc00::/7
    - fec0::/10
    - fe80::/10
    - ff00::/8
exit_timeout: 5s
`
	if string(got) != want {
		t.Fatalf("config:\n%s\nwant:\n%s", got, want)
	}
}

func TestSmokescreenStopsWithinSecondsWhenSignalled(t *testing.T) {
	dir := t.TempDir()
	acl := filepath.Join(dir, "acl.yaml")
	if err := os.WriteFile(acl, egressproxy.ACL([]string{"allowed.example"}), 0o600); err != nil {
		t.Fatal(err)
	}
	config, err := egressproxy.SmokescreenConfig("127.0.0.1:4750", acl)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "smokescreen.yaml")
	if err := os.WriteFile(path, config, 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, err := smokescreen.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}

	if loaded.ExitTimeout != 5*time.Second {
		t.Errorf("smokescreen waits %s for connections to close when signalled, want 5s", loaded.ExitTimeout)
	}
}
