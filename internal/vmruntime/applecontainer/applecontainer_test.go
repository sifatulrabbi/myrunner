package applecontainer_test

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/vmruntime"
	"github.com/sifatulrabbi/myrunner/internal/vmruntime/applecontainer"
)

type fakeCLI struct {
	t     *testing.T
	state string
}

func newFakeCLI(t *testing.T) fakeCLI {
	t.Helper()
	state := t.TempDir()
	t.Setenv("FAKE_CONTAINER_STATE", state)
	return fakeCLI{t: t, state: state}
}

func (f fakeCLI) flag(name string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.state, name), nil, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f fakeCLI) unflag(name string) {
	f.t.Helper()
	os.Remove(filepath.Join(f.state, name))
}

func (f fakeCLI) seedVM(name, vmState, label string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.state, "vm-"+name), []byte(vmState+" "+label+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f fakeCLI) vmExists(name string) bool {
	_, err := os.Stat(filepath.Join(f.state, "vm-"+name))
	return err == nil
}

func (f fakeCLI) mountedEgressSocket(name string) string {
	f.t.Helper()
	volume, err := os.ReadFile(filepath.Join(f.state, "volume-"+name))
	if err != nil {
		f.t.Fatalf("no egress socket mounted into %s: %v", name, err)
	}
	hostPath, _, _ := strings.Cut(strings.TrimSpace(string(volume)), ":")
	return hostPath
}

func (f fakeCLI) stdinOf(name string) string {
	f.t.Helper()
	in, err := os.ReadFile(filepath.Join(f.state, "stdin-"+name))
	if err != nil {
		f.t.Fatalf("nothing was run with stdin in %s: %v", name, err)
	}
	return string(in)
}

func (f fakeCLI) calls() []string {
	f.t.Helper()
	calls, _ := os.ReadFile(filepath.Join(f.state, "calls"))
	return strings.Split(strings.TrimSpace(string(calls)), "\n")
}

func newRuntime(t *testing.T, logs *bytes.Buffer) *applecontainer.Runtime {
	t.Helper()
	cli, err := filepath.Abs("testdata/fake-container")
	if err != nil {
		t.Fatal(err)
	}
	stateDir := shortTempDir(t)
	if logs == nil {
		logs = &bytes.Buffer{}
	}
	return applecontainer.New(applecontainer.Config{
		Image:    "myrunner-base:test",
		StateDir: stateDir,
		CLI:      cli,
		Logger:   slog.New(slog.NewTextHandler(logs, nil)),
	})
}

func spec(name, hostEgressAddr string) vmruntime.Spec {
	return vmruntime.Spec{Name: name, CPUs: 1, MemoryMiB: 2048, HostEgressAddr: hostEgressAddr}
}

func TestCreateMountsASocketThatReachesTheHostEgressAddress(t *testing.T) {
	cli := newFakeCLI(t)
	rt := newRuntime(t, nil)
	host := listenEcho(t)

	if _, err := rt.Create(context.Background(), spec("job-1", host.addr)); err != nil {
		t.Fatal(err)
	}

	socket := cli.mountedEgressSocket("job-1")
	for range 2 {
		if got := roundTrip(t, socket, "ping\n"); got != "ping\n" {
			t.Fatalf("got %q through the egress socket, want %q", got, "ping\n")
		}
	}
}

func TestRunPassesStdinToTheCommandWithoutPuttingItOnTheCommandLine(t *testing.T) {
	cli := newFakeCLI(t)
	rt := newRuntime(t, nil)
	vm, err := rt.Create(context.Background(), spec("job-1", ""))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := rt.Run(context.Background(), vm, strings.NewReader("secret-jit-config"), "/usr/local/sbin/myrunner-run-job"); err != nil {
		t.Fatal(err)
	}

	if got := cli.stdinOf("job-1"); got != "secret-jit-config" {
		t.Errorf("command got stdin %q", got)
	}
	for _, call := range cli.calls() {
		if strings.Contains(call, "secret-jit-config") {
			t.Errorf("the secret is on a command line: %q", call)
		}
	}
}

func TestEgressSocketStopsAcceptingAfterDestroy(t *testing.T) {
	cli := newFakeCLI(t)
	rt := newRuntime(t, nil)
	host := listenEcho(t)
	vm, err := rt.Create(context.Background(), spec("job-1", host.addr))
	if err != nil {
		t.Fatal(err)
	}
	socket := cli.mountedEgressSocket("job-1")

	if err := rt.Destroy(context.Background(), vm); err != nil {
		t.Fatal(err)
	}

	if conn, err := net.Dial("unix", socket); err == nil {
		conn.Close()
		t.Fatal("egress socket still accepts connections after Destroy")
	}
}

func TestEgressRelayLogsWhichVMOwnsEachHostSidePort(t *testing.T) {
	cli := newFakeCLI(t)
	var logs bytes.Buffer
	rt := newRuntime(t, &logs)
	host := listenEcho(t)
	if _, err := rt.Create(context.Background(), spec("job-1", host.addr)); err != nil {
		t.Fatal(err)
	}

	roundTrip(t, cli.mountedEgressSocket("job-1"), "ping\n")

	_, port, _ := net.SplitHostPort(host.lastRemoteAddr())
	line := logs.String()
	if !strings.Contains(line, "vm=job-1") || !strings.Contains(line, ":"+port) {
		t.Fatalf("relay log %q does not tie VM job-1 to host-side port %s", line, port)
	}
}

func TestCreateRejectsANameThatIsAlreadyInUseWithoutBreakingItsEgress(t *testing.T) {
	cli := newFakeCLI(t)
	rt := newRuntime(t, nil)
	host := listenEcho(t)
	if _, err := rt.Create(context.Background(), spec("job-1", host.addr)); err != nil {
		t.Fatal(err)
	}
	socket := cli.mountedEgressSocket("job-1")

	if _, err := rt.Create(context.Background(), spec("job-1", host.addr)); err == nil {
		t.Fatal("second Create with the same name succeeded")
	}

	if got := roundTrip(t, socket, "ping\n"); got != "ping\n" {
		t.Fatalf("live VM's egress broke after a duplicate Create: got %q", got)
	}
}

func TestCheckVMNameTellsAtStartupWhetherAVMNameFitsTheStateDir(t *testing.T) {
	newFakeCLI(t)
	rt := newRuntime(t, nil)

	if err := rt.CheckVMName("myrunner-canary-ffffffff"); err != nil {
		t.Errorf("rejected a name that fits: %v", err)
	}
	if err := rt.CheckVMName(strings.Repeat("x", 100)); err == nil || !strings.Contains(err.Error(), "unix socket limit") {
		t.Errorf("CheckVMName = %v, want the socket path limit named", err)
	}
	if err := rt.CheckVMName("../escape"); err == nil {
		t.Error("accepted an unsafe name")
	}
}

func TestCreateRejectsUnsafeNames(t *testing.T) {
	for _, name := range []string{"", "a/b", "../escape", strings.Repeat("x", 120)} {
		newFakeCLI(t)
		rt := newRuntime(t, nil)
		if _, err := rt.Create(context.Background(), spec(name, "127.0.0.1:1")); err == nil {
			t.Errorf("Create accepted name %q", name)
		}
	}
}

func TestCreateDestroysTheVMWhenItNeverBecomesReady(t *testing.T) {
	cli := newFakeCLI(t)
	cli.flag("never-ready")
	rt := newRuntime(t, nil)
	host := listenEcho(t)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	vm, err := rt.Create(ctx, spec("job-1", host.addr))

	if err == nil {
		t.Fatal("Create succeeded for a VM that never became ready")
	}
	if vm != (vmruntime.VM{}) {
		t.Errorf("Create returned %v alongside its error, want no VM", vm)
	}
	if cli.vmExists("job-1") {
		t.Error("the VM that never became ready is still there")
	}
	if conn, err := net.Dial("unix", cli.mountedEgressSocket("job-1")); err == nil {
		conn.Close()
		t.Error("the egress socket of the failed VM still accepts connections")
	}
}

func TestDestroyTearsDownEvenWhenTheCallersContextIsCanceled(t *testing.T) {
	cli := newFakeCLI(t)
	cli.seedVM("job-1", "running", "ephemeral-runner")
	rt := newRuntime(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := rt.Destroy(ctx, vmruntime.VM{Name: "job-1"}); err != nil {
		t.Fatal(err)
	}
	if cli.vmExists("job-1") {
		t.Fatal("VM still exists after Destroy")
	}
}

func TestDestroyFailsWhenItCannotTellWhetherTheVMIsGone(t *testing.T) {
	cli := newFakeCLI(t)
	cli.seedVM("job-1", "running", "ephemeral-runner")
	cli.flag("inspect-fails")
	rt := newRuntime(t, nil)

	if err := rt.Destroy(context.Background(), vmruntime.VM{Name: "job-1"}); err == nil {
		t.Fatal("Destroy reported success although the runtime could not be asked about the VM")
	}
}

func TestDestroyFailsWhenTheVMSurvives(t *testing.T) {
	cli := newFakeCLI(t)
	cli.seedVM("job-1", "running", "ephemeral-runner")
	cli.flag("delete-ignored")
	rt := newRuntime(t, nil)

	if err := rt.Destroy(context.Background(), vmruntime.VM{Name: "job-1"}); err == nil {
		t.Fatal("Destroy reported success although the VM still exists")
	}
}

func TestDestroyOfAVMThatIsAlreadyGoneSucceeds(t *testing.T) {
	newFakeCLI(t)
	rt := newRuntime(t, nil)

	if err := rt.Destroy(context.Background(), vmruntime.VM{Name: "job-1"}); err != nil {
		t.Fatal(err)
	}
}

func TestLeftoversAreOnlyVMsCarryingTheEphemeralRunnerLabel(t *testing.T) {
	cli := newFakeCLI(t)
	cli.seedVM("job-a", "running", "ephemeral-runner")
	cli.seedVM("someone-elses", "stopped", "none")
	cli.seedVM("job-b", "stopped", "ephemeral-runner")
	cli.seedVM("other-myrunner-value", "stopped", "something-else")
	rt := newRuntime(t, nil)

	got, err := rt.Leftovers(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	want := []vmruntime.VM{{Name: "job-a"}, {Name: "job-b"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestPruneDeletesOnlyStoppedEphemeralRunnersAndKeepsTaggedImages(t *testing.T) {
	cli := newFakeCLI(t)
	cli.seedVM("running-job", "running", "ephemeral-runner")
	cli.seedVM("stopped-job", "stopped", "ephemeral-runner")
	cli.seedVM("someone-elses", "stopped", "none")
	rt := newRuntime(t, nil)

	if err := rt.Prune(context.Background()); err != nil {
		t.Fatal(err)
	}

	if cli.vmExists("stopped-job") {
		t.Error("Prune kept a stopped Ephemeral runner")
	}
	if !cli.vmExists("running-job") {
		t.Error("Prune deleted a running Ephemeral runner")
	}
	if !cli.vmExists("someone-elses") {
		t.Error("Prune deleted a container myrunner does not own")
	}
	for _, call := range cli.calls() {
		if call == "prune" || strings.HasPrefix(call, "image prune") && strings.Contains(call, "-a") {
			t.Errorf("Prune ran %q, which can remove containers or images myrunner does not own", call)
		}
	}
}

func TestHostFreeBytesReadsTheVolumeHoldingTheRuntimesData(t *testing.T) {
	newFakeCLI(t)
	t.Setenv("FAKE_APP_ROOT", t.TempDir())
	rt := newRuntime(t, nil)

	free, err := rt.HostFreeBytes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if free <= 0 {
		t.Fatalf("got %d free bytes, want a positive number", free)
	}
}

func TestHostFreeBytesFailsWhenTheRuntimeReportsNoDataDirectory(t *testing.T) {
	newFakeCLI(t)
	t.Setenv("FAKE_APP_ROOT", "")
	rt := newRuntime(t, nil)

	if _, err := rt.HostFreeBytes(context.Background()); err == nil {
		t.Fatal("HostFreeBytes succeeded without a data directory")
	}
}

type echoServer struct {
	addr string

	mu         sync.Mutex
	remoteAddr string
}

func (e *echoServer) lastRemoteAddr() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.remoteAddr
}

func listenEcho(t *testing.T) *echoServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	server := &echoServer{addr: ln.Addr().String()}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			server.mu.Lock()
			server.remoteAddr = conn.RemoteAddr().String()
			server.mu.Unlock()
			go func() {
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				conn.Write([]byte(line))
			}()
		}
	}()
	return server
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
