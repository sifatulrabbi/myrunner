package myrunner_test

import (
	"net"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/myrunner"
)

func listenAsEgressProxy(t *testing.T, cfg *myrunner.Config) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { conn.Close() })
		}
	}()
	cfg.Egress.Listen = ln.Addr().String()
}

func dialEgressFrom(t *testing.T, h *harness, runner string) string {
	t.Helper()
	conn, err := h.runtime.spec(runner).DialEgress()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn.LocalAddr().String()
}

func TestARefusedEgressConnectionIsLoggedWithTheJobWhoseVMOpenedIt(t *testing.T) {
	cfg := canaryConfig()
	listenAsEgressProxy(t, &cfg)
	h := startListening(t, cfg)
	runner := h.runnerAssigned()
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{canaryJob(runner)}})
	h.logs.wait(t, "job started")
	source := dialEgressFrom(t, h, runner)

	h.daemon.EgressRefused(source, "unlisted.example:443", "default rule policy used")

	entry := h.logs.find(t, "egress refused")
	for field, want := range map[string]any{
		"destination":     "unlisted.example:443",
		"reason":          "default rule policy used",
		"vm":              runner,
		"scale_set":       "myrunner-canary",
		"job_id":          "job-1",
		"repository":      "sifatulrabbi/myrunner-canary",
		"workflow_run_id": float64(42),
	} {
		if entry[field] != want {
			t.Errorf("egress refused %s = %v, want %v", field, entry[field], want)
		}
	}
}

func TestARefusalBeforeGitHubReportsTheJobStartedIsLoggedWithTheJobOnceItDoes(t *testing.T) {
	cfg := canaryConfig()
	listenAsEgressProxy(t, &cfg)
	h := startListening(t, cfg)
	runner := h.runnerAssigned()
	source := dialEgressFrom(t, h, runner)
	refusedAt := h.clock.Now()

	h.daemon.EgressRefused(source, "unlisted.example:443", "default rule policy used")
	if entry := h.logs.lookup("egress refused"); entry != nil {
		t.Fatalf("logged %v before the Job was known", entry)
	}
	h.clock.advance(40 * time.Second)
	h.deliver("myrunner-canary", myrunner.Message{Statistics: assigned(1), Started: []myrunner.Job{canaryJob(runner)}})

	h.logs.wait(t, "egress refused")
	entry := h.logs.find(t, "egress refused")
	if entry["job_id"] != "job-1" || entry["vm"] != runner || entry["destination"] != "unlisted.example:443" {
		t.Errorf("egress refused %v, want it tied to job-1 on %s", entry, runner)
	}
	if entry["refused_at"] != refusedAt.Format(time.RFC3339Nano) {
		t.Errorf("refused_at %v, want %s", entry["refused_at"], refusedAt.Format(time.RFC3339Nano))
	}
}

func TestARefusalFromAVMWhoseJobNeverStartedIsLoggedWhenTheVMIsDestroyed(t *testing.T) {
	cfg := canaryConfig()
	listenAsEgressProxy(t, &cfg)
	h := startListening(t, cfg)
	runner := h.runnerAssigned()
	source := dialEgressFrom(t, h, runner)
	h.daemon.EgressRefused(source, "unlisted.example:443", "default rule policy used")

	h.runtime.exit(runner, 0, "")
	h.expect("destroy " + runner)

	h.logs.wait(t, "egress refused")
	if entry := h.logs.find(t, "egress refused"); entry["vm"] != runner || entry["job_id"] != nil {
		t.Errorf("egress refused %v, want it tied to %s with no Job", entry, runner)
	}
}

func TestRefusalsHeldForAVMAreCappedAndTheDroppedCountIsLogged(t *testing.T) {
	cfg := canaryConfig()
	listenAsEgressProxy(t, &cfg)
	h := startListening(t, cfg)
	runner := h.runnerAssigned()
	source := dialEgressFrom(t, h, runner)
	for range 300 {
		h.daemon.EgressRefused(source, "unlisted.example:443", "default rule policy used")
	}

	h.runtime.exit(runner, 0, "")
	h.expect("destroy " + runner)

	h.logs.wait(t, "egress refusals dropped")
	if dropped := h.logs.find(t, "egress refusals dropped"); dropped["dropped"] != float64(44) || dropped["vm"] != runner {
		t.Errorf("egress refusals dropped %v, want 44 dropped for %s", dropped, runner)
	}
	logged := 0
	for _, entry := range h.logs.entries() {
		if entry["msg"] == "egress refused" {
			logged++
		}
	}
	if logged != 256 {
		t.Errorf("logged %d held refusals, want 256", logged)
	}
}

func TestAVMCannotOpenEgressConnectionsOnceItIsDestroyed(t *testing.T) {
	cfg := canaryConfig()
	listenAsEgressProxy(t, &cfg)
	h := startListening(t, cfg)
	runner := h.runnerAssigned()
	dial := h.runtime.spec(runner).DialEgress
	h.runtime.exit(runner, 0, "")
	h.expect("destroy " + runner)
	h.logs.wait(t, "VM destroyed")

	if conn, err := dial(); err == nil {
		conn.Close()
		t.Fatal("a destroyed VM opened an egress connection")
	}
}

func TestARefusedEgressConnectionFromNoKnownVMIsStillLoggedWithItsSource(t *testing.T) {
	cfg := canaryConfig()
	listenAsEgressProxy(t, &cfg)
	h := startListening(t, cfg)

	h.daemon.EgressRefused("127.0.0.1:61000", "unlisted.example:443", "default rule policy used")

	entry := h.logs.find(t, "egress refused")
	if entry["source"] != "127.0.0.1:61000" || entry["destination"] != "unlisted.example:443" || entry["vm"] != nil {
		t.Errorf("egress refused %v, want the source and destination and no VM", entry)
	}
}

func TestAVMsEgressConnectionsAreNoLongerAttributedToItOnceItIsDestroyed(t *testing.T) {
	cfg := canaryConfig()
	listenAsEgressProxy(t, &cfg)
	h := startListening(t, cfg)
	runner := h.runnerAssigned()
	source := dialEgressFrom(t, h, runner)
	h.runtime.exit(runner, 0, "")
	h.expect("destroy " + runner)
	h.logs.wait(t, "VM destroyed")

	h.daemon.EgressRefused(source, "unlisted.example:443", "default rule policy used")

	if vm := h.logs.find(t, "egress refused")["vm"]; vm != nil {
		t.Errorf("refusal attributed to destroyed VM %v", vm)
	}
}
