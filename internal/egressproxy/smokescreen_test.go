package egressproxy_test

import (
	"bufio"
	"context"
	"fmt"
	"go/build"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/egressproxy"
)

type refusal struct {
	source, destination, reason string
}

type refusals struct {
	mu   sync.Mutex
	seen []refusal
}

func (r *refusals) record(source, destination, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, refusal{source, destination, reason})
}

func (r *refusals) waitFor(t *testing.T, source string) refusal {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		for _, got := range r.seen {
			if got.source == source {
				r.mu.Unlock()
				return got
			}
		}
		r.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no refusal reported for a connection from %s", source)
	return refusal{}
}

func smokescreenBinary(t *testing.T) string {
	t.Helper()
	path := os.Getenv("MYRUNNER_SMOKESCREEN")
	if path == "" {
		path = filepath.Join(build.Default.GOPATH, "bin", "smokescreen")
	}
	if _, err := os.Stat(path); err != nil {
		t.Skipf("smokescreen not installed at %s (set MYRUNNER_SMOKESCREEN): %v", path, err)
	}
	return path
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func startProxy(t *testing.T, allowlist []string, logs io.Writer) (string, *refusals) {
	t.Helper()
	seen := &refusals{}
	listen := freeLoopbackAddr(t)
	proxy, err := egressproxy.Start(context.Background(), egressproxy.Config{
		Smokescreen: smokescreenBinary(t),
		Listen:      listen,
		Dir:         t.TempDir(),
		Allowlist:   allowlist,
		Logs:        logs,
		Refused:     seen.record,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { proxy.Stop() })
	return listen, seen
}

func connect(t *testing.T, proxy, destination string) (source string, status int) {
	t.Helper()
	conn, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", destination, destination)
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return conn.LocalAddr().String(), resp.StatusCode
}

func TestTheProxyRefusesHostsOffTheAllowlistAndReportsWhichConnectionAsked(t *testing.T) {
	var logs strings.Builder
	var mu sync.Mutex
	proxy, seen := startProxy(t, []string{"allowed.example"}, lockedWriter{&mu, &logs})

	source, status := connect(t, proxy, "unlisted.example:443")

	if status == http.StatusOK {
		t.Fatal("the proxy tunneled to a host off the allowlist")
	}
	got := seen.waitFor(t, source)
	if got.destination != "unlisted.example:443" || got.reason == "" {
		t.Errorf("refusal %+v, want destination unlisted.example:443 and a reason", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(logs.String(), `"requested_host":"unlisted.example:443"`) {
		t.Errorf("smokescreen's own log was not passed through:\n%s", logs.String())
	}
}

func TestTheProxyRefusesAllowlistedNamesAndAddressesThatAreNotPublic(t *testing.T) {
	destinations := []string{
		"localhost",
		"0.1.2.3",
		"10.0.0.1",
		"100.64.0.1",
		"127.0.0.2",
		"169.254.169.254",
		"172.16.0.1",
		"192.0.0.8",
		"192.168.0.1",
		"198.18.0.1",
		"224.0.0.1",
		"240.0.0.1",
	}
	proxy, seen := startProxy(t, destinations, io.Discard)
	upstream := freeLoopbackAddr(t)
	_, port, _ := net.SplitHostPort(upstream)

	for _, host := range destinations {
		t.Run(host, func(t *testing.T) {
			source, status := connect(t, proxy, net.JoinHostPort(host, port))
			if status == http.StatusOK {
				t.Fatalf("the proxy tunneled to %s", host)
			}
			if got := seen.waitFor(t, source); !strings.Contains(got.reason, "denied by rule") {
				t.Errorf("refused for %q, want the address rule to refuse it, not the allowlist", got.reason)
			}
		})
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
