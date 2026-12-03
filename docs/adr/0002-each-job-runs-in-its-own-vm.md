# Each Job runs in its own VM

Every **Job** gets a fresh Linux VM, built from a Debian trixie base image and destroyed when the **Job** ends. Where a **Scale set** enables Docker, that Docker daemon runs inside the VM. The VM is the isolation boundary, so a **Job** may be root and run `docker` freely without reaching the **Runner host** or the apps on the **Deploy target**. The VM runtime is chosen by a time-boxed spike: Apple `container` if a Docker daemon runs inside it and its internal network enforces the **Egress allowlist**, otherwise Lima for every **Job**. We never mix runtimes.

## Considered Options

- **Containers in Docker Desktop with no Docker access**: our first plan. We rejected it because real workflows build and run images, and working around a missing Docker daemon with tools like rootless BuildKit or `ko` is a workaround, not a runner.
- **Privileged Docker-in-Docker in Docker Desktop**: a privileged container that escapes lands as root in the Docker Desktop VM, which runs Sifatul's apps and has `/Users` mounted.
- **Sysbox**: it gives unprivileged Docker-in-Docker, but it needs a Linux host and does not run under Docker Desktop on macOS.
- **The official `actions-runner` container image**: it only applies to container runners. GitHub publishes no small arm64 Linux VM image, so we build our own Debian trixie base.

## Consequences

- CPU and memory limits (1 CPU, 2 GB to start) are the VM's real size, not a soft container cap.
- Only the base image stays on disk; per-**Job** disk is reclaimed when the VM is destroyed, and the runtime's leftover space is pruned by **myrunner**.
- A VM starts more slowly than a container, and that cost is paid on every **Job**.
