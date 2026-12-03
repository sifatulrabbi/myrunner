package vmruntimetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/vmruntime"
)

const (
	jobCPUs           = 1
	jobMemoryMiB      = 2048
	createTimeout     = 5 * time.Minute
	reclaimSlackBytes = 64 << 20
	jobWriteBytes     = 512 << 20
	containerImage    = "docker.io/library/alpine:3.22"
)

func RunContract(t *testing.T, rt vmruntime.Runtime) {
	egress := startHostEgress(t)

	t.Run("limits hold for a root Job with Docker enabled", func(t *testing.T) {
		vm := createVM(t, rt, true, egress)

		online := mustRun(t, rt, vm, "getconf", "_NPROCESSORS_ONLN")
		if strings.TrimSpace(online) != strconv.Itoa(jobCPUs) {
			t.Errorf("VM sees %s online CPUs, want %d", strings.TrimSpace(online), jobCPUs)
		}

		const burnSeconds = 3
		burn := mustRun(t, rt, vm, "bash", "-c", fmt.Sprintf(
			`echo max > /sys/fs/cgroup/cpu.max 2>/dev/null; for i in 1 2 3 4; do timeout %d bash -c 'while :; do :; done' & done; wait; times`, burnSeconds))
		cpuSeconds := childCPUSeconds(t, burn)
		if limit := 1.25 * burnSeconds * jobCPUs; cpuSeconds > limit {
			t.Errorf("4 busy workers used %.2fs of CPU in %ds, want at most %.2fs", cpuSeconds, burnSeconds, limit)
		}
		if floor := 0.8 * burnSeconds * jobCPUs; cpuSeconds < floor {
			t.Errorf("4 busy workers used only %.2fs of CPU in %ds, want at least %.2fs, so the burn measured nothing", cpuSeconds, burnSeconds, floor)
		}

		fits := mustRun(t, rt, vm, "bash", "-c", "head -c 1G /dev/zero | tail | wc -c")
		if strings.TrimSpace(fits) != strconv.Itoa(1<<30) {
			t.Errorf("holding 1 GiB in memory failed: %q", fits)
		}
		tooBig := run(t, rt, vm, "bash", "-c", "head -c 3G /dev/zero | tail | wc -c")
		if strings.TrimSpace(tooBig.Output) == strconv.Itoa(3<<30) {
			t.Errorf("held 3 GiB in a VM limited to %d MiB", jobMemoryMiB)
		}

		memTotal := mustRun(t, rt, vm, "awk", "/^MemTotal:/ {print $2}", "/proc/meminfo")
		kib, err := strconv.ParseInt(strings.TrimSpace(memTotal), 10, 64)
		if err != nil {
			t.Fatalf("parse MemTotal %q: %v", memTotal, err)
		}
		if limitKiB := int64(jobMemoryMiB) * 1024 * 105 / 100; kib > limitKiB {
			t.Errorf("VM kernel has %d KiB of memory, want at most %d KiB so root cannot lift the limit", kib, limitKiB)
		}
	})

	t.Run("Docker runs hello-world when enabled", func(t *testing.T) {
		vm := createVM(t, rt, true, egress)
		out := mustRun(t, rt, vm, "docker", "run", "--rm", "hello-world")
		if !strings.Contains(out, "Hello from Docker!") {
			t.Errorf("docker run hello-world printed %q", out)
		}
	})

	t.Run("Docker containers reach only the host egress endpoint", func(t *testing.T) {
		vm := createVM(t, rt, true, egress)
		mustRun(t, rt, vm, "docker", "pull", containerImage)
		mustRun(t, rt, vm, "docker", "network", "create", "job-network")
		targets := unreachableTargets(t)

		for _, network := range []string{"bridge", "job-network"} {
			path := fmt.Sprintf("/%s/run-on-%s", vm.Name, network)
			got := mustRun(t, rt, vm, "docker", "run", "--rm", "--network", network, containerImage, "wget", "-qO-", "-T", "5", "http://egress.invalid"+path)
			if strings.TrimSpace(got) != egress.marker {
				t.Errorf("a container on %s got %q from its default proxy, want the host egress endpoint's %q", network, got, egress.marker)
			}
			if dialer := egress.dialerOf(path); dialer != vm.Name {
				t.Errorf("a container on %s reached the host through a dial by %q, want one by the VM's DialEgress", network, dialer)
			}

			for _, target := range targets {
				res := run(t, rt, vm, "docker", "run", "--rm", "--network", network, containerImage, "wget", "-Y", "off", "-q", "-O", "/dev/null", "-T", "5", "--no-check-certificate", target)
				if res.ExitCode == 0 {
					t.Errorf("%s is reachable from a container on %s without the proxy", target, network)
				}
			}
		}
	})

	t.Run("docker build reaches the host egress endpoint", func(t *testing.T) {
		vm := createVM(t, rt, true, egress)
		path := "/" + vm.Name + "/build"
		dockerfile := fmt.Sprintf("FROM %s\nRUN wget -qO- -T 5 http://egress.invalid%s\n", containerImage, path)
		res, err := rt.Run(context.Background(), vm, strings.NewReader(dockerfile), "docker", "build", "--no-cache", "--progress", "plain", "-t", "egress-check", "-")
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("docker build exited %d, err %v: %s", res.ExitCode, err, res.Output)
		}
		if dialer := egress.dialerOf(path); dialer != vm.Name {
			t.Errorf("the build's RUN step reached the host through a dial by %q, want one by the VM's DialEgress", dialer)
		}
	})

	t.Run("stdin reaches the command", func(t *testing.T) {
		vm := createVM(t, rt, false, egress)
		res, err := rt.Run(context.Background(), vm, strings.NewReader("just-in-time-config"), "sh", "-c", "IFS= read -r line; printf '%s' \"$line\"")
		if err != nil || res.ExitCode != 0 || res.Output != "just-in-time-config" {
			t.Errorf("read from stdin gave %q, exit %d, err %v", res.Output, res.ExitCode, err)
		}
	})

	t.Run("Docker is absent when disabled", func(t *testing.T) {
		vm := createVM(t, rt, false, egress)
		if res := run(t, rt, vm, "docker", "info"); res.ExitCode == 0 {
			t.Errorf("docker info succeeded with Docker disabled: %s", res.Output)
		}
		if res := run(t, rt, vm, "pgrep", "-x", "dockerd"); res.ExitCode == 0 {
			t.Errorf("dockerd is running with Docker disabled")
		}
	})

	for _, docker := range []bool{false, true} {
		t.Run(fmt.Sprintf("only the host egress endpoint is reachable (Docker %v)", docker), func(t *testing.T) {
			vm := createVM(t, rt, docker, egress)

			const connections = 3
			for i := range connections {
				path := fmt.Sprintf("/%s/%d", vm.Name, i)
				got := mustRun(t, rt, vm, "curl", "-sS", "--max-time", "5", "--noproxy", "*", vmruntime.EgressProxyInVM+path)
				if strings.TrimSpace(got) != egress.marker {
					t.Fatalf("host egress endpoint answered %q, want %q", got, egress.marker)
				}
				if dialer := egress.dialerOf(path); dialer != vm.Name {
					t.Errorf("connection for %s reached the host through a dial by %q, want one by the VM's DialEgress", path, dialer)
				}
			}
			if dials := egress.dials(vm.Name); dials != connections {
				t.Errorf("DialEgress was called %d times for %d connections, want one call per connection", dials, connections)
			}

			devices := mustRun(t, rt, vm, "bash", "-c", "for nic in /sys/class/net/*; do [ -e $nic/device ] && basename $nic; done; true")
			if got := strings.Fields(devices); len(got) != 0 {
				t.Errorf("VM has network devices %v, want none", got)
			}
			if !docker {
				interfaces := mustRun(t, rt, vm, "ls", "/sys/class/net")
				if got := strings.Fields(interfaces); !slices.Equal(got, []string{"lo"}) {
					t.Errorf("VM network interfaces are %v, want only lo", got)
				}
			}

			for _, target := range unreachableTargets(t) {
				res := run(t, rt, vm, "curl", "-sSk", "-o", "/dev/null", "--max-time", "5", "--noproxy", "*", target)
				if res.ExitCode == 0 {
					t.Errorf("%s is reachable from inside the VM", target)
				}
			}
		})
	}

	t.Run("destroy and prune give the host its free space back", func(t *testing.T) {
		ctx := context.Background()
		if err := rt.Prune(ctx, isContractVM); err != nil {
			t.Fatal(err)
		}
		baseline := hostFree(t, rt)

		vm := createVM(t, rt, false, egress)
		t.Logf("host free space used by an idle VM: %s", mib(baseline-hostFree(t, rt)))
		mustRun(t, rt, vm, "bash", "-c", fmt.Sprintf("head -c %d /dev/urandom > /root/job-output && sync", jobWriteBytes))
		used := baseline - hostFree(t, rt)
		t.Logf("host free space used by a VM after the Job wrote %s: %s", mib(jobWriteBytes), mib(used))
		if used < jobWriteBytes/2 {
			t.Fatalf("writing %s inside the VM used only %s of host free space; the measurement cannot see VM disk", mib(jobWriteBytes), mib(used))
		}
		if !slices.Contains(leftovers(t, rt), vm) {
			t.Errorf("%s missing from leftovers while it exists", vm.Name)
		}

		if err := rt.Destroy(ctx, vm); err != nil {
			t.Fatal(err)
		}
		if err := rt.Prune(ctx, isContractVM); err != nil {
			t.Fatal(err)
		}

		if slices.Contains(leftovers(t, rt), vm) {
			t.Errorf("%s still listed as a leftover after destroy", vm.Name)
		}
		if after := hostFree(t, rt); after < baseline-reclaimSlackBytes {
			t.Errorf("host free space after destroy and prune is %s below baseline", mib(baseline-after))
		}
	})
}

func createVM(t *testing.T, rt vmruntime.Runtime, docker bool, egress *hostEgress) vmruntime.VM {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), createTimeout)
	defer cancel()
	name := contractVMPrefix + randomSuffix(t)
	spec := vmruntime.Spec{
		Name:       name,
		CPUs:       jobCPUs,
		MemoryMiB:  jobMemoryMiB,
		Docker:     docker,
		DialEgress: egress.dialFor(name),
	}
	start := time.Now()
	vm, err := rt.Create(ctx, spec)
	t.Cleanup(func() {
		created := vmruntime.VM{Name: spec.Name}
		if err := rt.Destroy(context.Background(), created); err != nil {
			t.Errorf("destroy %s: %v", spec.Name, err)
		}
		if slices.Contains(leftovers(t, rt), created) {
			t.Errorf("%s is still a leftover after destroy", spec.Name)
		}
	})
	if err != nil {
		t.Fatalf("create VM: %v", err)
	}
	t.Logf("VM startup with Docker %v: %s", docker, time.Since(start).Round(time.Millisecond))
	return vm
}

func run(t *testing.T, rt vmruntime.Runtime, vm vmruntime.VM, argv ...string) vmruntime.Result {
	t.Helper()
	res, err := rt.Run(context.Background(), vm, nil, argv...)
	if err != nil {
		t.Fatalf("run %v: %v", argv, err)
	}
	return res
}

func mustRun(t *testing.T, rt vmruntime.Runtime, vm vmruntime.VM, argv ...string) string {
	t.Helper()
	res := run(t, rt, vm, argv...)
	if res.ExitCode != 0 {
		t.Fatalf("run %v exited %d: %s", argv, res.ExitCode, res.Output)
	}
	return res.Output
}

func childCPUSeconds(t *testing.T, timesOutput string) float64 {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(timesOutput), "\n")
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) != 2 {
		t.Fatalf("unexpected bash times output %q", timesOutput)
	}
	var total float64
	for _, field := range fields {
		var minutes int
		var seconds float64
		if _, err := fmt.Sscanf(field, "%dm%fs", &minutes, &seconds); err != nil {
			t.Fatalf("parse %q from bash times: %v", field, err)
		}
		total += float64(minutes)*60 + seconds
	}
	return total
}

func unreachableTargets(t *testing.T) []string {
	t.Helper()
	otherHostPort := startHostListener(t, "0.0.0.0:0")
	_, port, _ := net.SplitHostPort(otherHostPort)
	targets := []string{
		"http://192.168.0.1/",
		"https://1.1.1.1/",
		"https://example.com/",
		"http://127.0.0.1:" + port + "/",
	}
	for _, ip := range hostIPv4s(t) {
		targets = append(targets, "http://"+net.JoinHostPort(ip, port)+"/")
	}
	return targets
}

func hostIPv4s(t *testing.T) []string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var ips []string
	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok && ipNet.IP.To4() != nil && !ipNet.IP.IsLoopback() {
			ips = append(ips, ipNet.IP.String())
		}
	}
	return ips
}

func hostFree(t *testing.T, rt vmruntime.Runtime) int64 {
	t.Helper()
	free, err := rt.HostFreeBytes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return free
}

func leftovers(t *testing.T, rt vmruntime.Runtime) []vmruntime.VM {
	t.Helper()
	vms, err := rt.Leftovers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return vms
}

const contractVMPrefix = "myrunner-contract-"

func isContractVM(name string) bool {
	return strings.HasPrefix(name, contractVMPrefix)
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func mib(bytes int64) string {
	return fmt.Sprintf("%.0f MiB", float64(bytes)/(1<<20))
}
