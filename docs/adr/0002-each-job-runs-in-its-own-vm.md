# Each Job runs in its own VM

Every **Job** gets a fresh Linux VM, built from a Debian trixie base image and destroyed when the **Job** ends. Where a **Scale set** enables Docker, that Docker daemon runs inside the VM. The VM is the isolation boundary, so a **Job** may be root and run `docker` freely without reaching the **Runner host** or the apps on the **Deploy target**. The VM runtime is chosen by a contract test that any runtime must pass: Apple `container` if a Docker daemon runs inside it and its network isolation holds, otherwise Lima for every **Job**. We never mix runtimes.

## Decision: Apple `container`

Apple `container` 1.7.1 passes the whole contract suite (`internal/vmruntime/vmruntimetest`) on the MacBook Pro (M4 Pro, macOS 27.2), with no admin rights. Lima was not needed, so there is no Lima adapter. Apple `container` won on its own merits: it needs no admin rights, boots a VM in about half a second, and gives each VM its own copy-on-write disk that is reclaimed on delete.

It passes only with four adjustments, each one held in place by a contract check:

- **Network: no network at all, not an `--internal` network.** An `--internal` (host-only) network blocks the LAN and the internet, but every port the **Runner host** listens on with `0.0.0.0` stays reachable from the VM: through the host's LAN address, its Tailscale address and the bridge gateway. Blocking those would need pf rules, which need admin rights. Instead the VM runs with `--network none`, so its only interface is loopback. The single way out is a unix socket that **myrunner** creates on the **Runner host** and mounts into the VM, a documented feature that Apple `container` relays over vsock. **myrunner** forwards each connection on that socket to one host-side TCP address (the egress proxy). Inside the VM, `socat` exposes the socket as `http://127.0.0.1:3128`, and dockerd uses it as its proxy. Docker containers cannot reach the VM's loopback, so the same `socat` listens on the docker bridge gateway `172.17.0.1:3128` too, and the docker CLI's default proxy config points every container and build there. The runner copies its own proxy settings into `container:` and `services:` containers, so on a Docker-enabled VM the runner uses that address too. A container has no other way out: the VM has no network device, so anything not sent to the proxy has no route.
- **CPU: the guest kernel must only see the CPUs it is given.** `--cpus 1` boots a VM with 2 vCPUs and caps it with the cgroup `cpu.max`. A root **Job** with all capabilities (which Docker needs) can write `max` there and use both. Passing `--kernel-arg nr_cpus=1` makes the guest kernel bring up 1 CPU, so there is nothing to lift. Memory needs no such fix: the VM's kernel sees 2.05 GiB for `--memory 2048M`.
- **Docker: needs all capabilities and a writable `/proc/sys`.** Docker only starts with `--cap-add ALL`, after the VM's init unmounts the read-only `/proc/sys` mask so dockerd can turn on IP forwarding. Both happen only when the **Scale set** enables Docker. Without them, `docker info` fails and no dockerd runs.
- **Destroy: stop, then force-delete.** After a Docker container has run in the VM, `container stop` fails with `failed to write to .../docker/cgroup.kill` (errno 95) and leaves the VM half-stopped. A following `container delete --force` removes it. Destroy always does both and reports an error only if the VM still exists.

### Measured on the MacBook Pro

| What | Number |
| --- | --- |
| VM startup, Docker disabled (create until ready) | 0.52 to 0.56 s |
| VM startup, Docker enabled (create until `docker info` answers) | 1.74 to 1.95 s |
| Base image, compressed (arm64) | 166 MB |
| Base image, unpacked rootfs on disk | 518 MB |
| Guest kernel on disk | 29 MB |
| Per-**Job** disk, idle VM (host free space used) | 0 to 1 MiB (the VM disk is an APFS clone of the image) |
| Per-**Job** disk after writing 512 MiB inside the VM (host free space used) | 513 MiB |
| Per-**Job** disk, idle VM, as `du` counts it | 714 MiB (`du` counts the clone in full) |
| Host free space after destroy and prune | back to baseline |
| Base image build, cold | 104 s |

### Base image

`baseimage/Containerfile` pins Debian trixie by digest, and pins apt to a `snapshot.debian.org` date. Two clean builds give the same 135 packages at the same versions. Their image digests differ, because file timestamps differ and `container build` has no option to fix them. The VM's init (`baseimage/vm-init`) starts the egress relay, starts dockerd only when Docker is enabled, then marks the VM ready.

## Considered Options

- **Lima**: the fallback if Apple `container` failed the Docker or network checks. It did not, so Lima was never built.
- **Apple `container` with an `--internal` network**: what the spec expected. Rejected because the **Runner host**'s own listening ports stay reachable, and closing them needs admin rights (see above).
- **Apple `container` with a localhost DNS domain** (`container system dns create --localhost`): Apple's own way to reach a host service. Rejected because it needs `sudo` and a pf rule that is lost on restart.
- **Containers in Docker Desktop with no Docker access**: our first plan. We rejected it because real workflows build and run images, and working around a missing Docker daemon with tools like rootless BuildKit or `ko` is a workaround, not a runner.
- **Privileged Docker-in-Docker in Docker Desktop**: a privileged container that escapes lands as root in the Docker Desktop VM, which runs Sifatul's apps and has `/Users` mounted.
- **Sysbox**: it gives unprivileged Docker-in-Docker, but it needs a Linux host and does not run under Docker Desktop on macOS.
- **The official `actions-runner` container image**: it only applies to container runners. GitHub publishes no small arm64 Linux VM image, so we build our own Debian trixie base.

## Consequences

- CPU and memory limits (1 CPU, 2 GB to start) are the VM's real size, not a soft container cap.
- Only the base image stays on disk; per-**Job** disk is reclaimed when the VM is destroyed, and the runtime's leftover space is pruned by **myrunner**. Prune deletes only stopped VMs carrying **myrunner**'s label and only dangling images, so the base image and anything else on the **Runner host** survive.
- A **Job** has no disk cap. The VM's root disk is a sparse ext4 file of about 513 GiB on the host volume (the VM sees a 504 GiB filesystem), and Apple `container` 1.7.1 has no option to size it, so a **Job** can fill the host's disk. **myrunner** watches the host's free space while a **Job** runs and destroys its VM when free space drops below a floor (#8). If that is not enough, the runtime's data directory can live on its own APFS volume with a quota; creating one needs admin rights, so it is Sifatul's call.
- A VM starts more slowly than a container, and that cost is paid on every **Job**: about half a second, or about two seconds with Docker.
- An **Ephemeral runner** has no network interface. Everything it fetches, including Docker pulls, goes through the one socket **myrunner** relays to the egress proxy, so the **Egress allowlist** is enforced on the **Runner host**, outside the VM.
- Every VM reaches the egress proxy from 127.0.0.1, so the proxy alone cannot tell **Jobs** apart. **myrunner** records the host-side local port of each connection it dials for a VM, and looks up the port smokescreen reports for a refused connection, so each refusal is logged with its **Job**. GitHub can report that a **Job** started after its first steps have run, so a refusal from a VM whose **Job** is not yet known is held until it is, or until the VM is destroyed.
- The egress relay lives in the **myrunner** process. If **myrunner** stops, running VMs lose egress; they are leftovers that **myrunner** destroys when it starts again.
- `du` counts each VM's cloned disk in full, so it overstates real use. The VM runtime port therefore reports the free space of the host volume holding the runtime's data, and the disk guard uses that.
- Building the base image starts Apple `container`'s builder VM (`buildkit`, 2 CPUs and 2 GB). It must not be left running on the **Runner host** next to **Jobs**.
