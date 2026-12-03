package vmruntimetest

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

type hostEgress struct {
	addr   string
	marker string

	mu       sync.Mutex
	dialedBy map[string]string
	peerOf   map[string]string
}

func startHostEgress(t *testing.T) *hostEgress {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	egress := &hostEgress{
		addr:     ln.Addr().String(),
		marker:   "myrunner-host-egress-" + randomSuffix(t),
		dialedBy: map[string]string{},
		peerOf:   map[string]string{},
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			tunnel(w, r)
			return
		}
		egress.mu.Lock()
		egress.peerOf[r.URL.Path] = r.RemoteAddr
		egress.mu.Unlock()
		fmt.Fprintln(w, egress.marker)
	})}
	go server.Serve(ln)
	t.Cleanup(func() { server.Close() })
	return egress
}

func (e *hostEgress) dialFor(vm string) func() (net.Conn, error) {
	return func() (net.Conn, error) {
		conn, err := net.Dial("tcp", e.addr)
		if err != nil {
			return nil, err
		}
		e.mu.Lock()
		e.dialedBy[conn.LocalAddr().String()] = vm
		e.mu.Unlock()
		return conn, nil
	}
}

func (e *hostEgress) dials(vm string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, owner := range e.dialedBy {
		if owner == vm {
			n++
		}
	}
	return n
}

func (e *hostEgress) dialerOf(path string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.dialedBy[e.peerOf[path]]
}

func tunnel(w http.ResponseWriter, r *http.Request) {
	upstream, err := net.DialTimeout("tcp", r.Host, 10*time.Second)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	client, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n")
	go func() { io.Copy(upstream, client); upstream.Close() }()
	go func() { io.Copy(client, upstream); client.Close() }()
}

func startHostListener(t *testing.T, addr string) string {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "a host port that Jobs must not reach")
	})}
	go server.Serve(ln)
	t.Cleanup(func() { server.Close() })
	return ln.Addr().String()
}
