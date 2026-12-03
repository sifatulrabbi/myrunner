package applecontainer

import (
	"bufio"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestEgressRelayForwardsSocketConnectionsToHostAddress(t *testing.T) {
	host := listenEcho(t)
	socket := filepath.Join(shortTempDir(t), "egress.sock")

	relay, err := startEgressRelay(socket, host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { relay.Close() })

	for range 2 {
		if got := roundTrip(t, socket, "ping\n"); got != "ping\n" {
			t.Fatalf("got %q through the relay, want %q", got, "ping\n")
		}
	}
}

func TestEgressRelayStopsAcceptingAfterClose(t *testing.T) {
	host := listenEcho(t)
	socket := filepath.Join(shortTempDir(t), "egress.sock")

	relay, err := startEgressRelay(socket, host)
	if err != nil {
		t.Fatal(err)
	}
	relay.Close()

	if conn, err := net.Dial("unix", socket); err == nil {
		conn.Close()
		t.Fatal("relay still accepts connections after Close")
	}
}

func listenEcho(t *testing.T) string {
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
			go func() {
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				conn.Write([]byte(line))
			}()
		}
	}()
	return ln.Addr().String()
}

func roundTrip(t *testing.T, socket, msg string) string {
	t.Helper()
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(msg)); err != nil {
		t.Fatal(err)
	}
	got, _ := bufio.NewReader(conn).ReadString('\n')
	return got
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}
