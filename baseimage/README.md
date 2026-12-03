# Base image

The Debian trixie image every **Ephemeral runner** boots from. It is an OCI image for Apple `container` (ADR 0002).

Build it on the MacBook Pro, from the repository root (the build compiles the **Trusted trigger** gate from `cmd/trigger-gate`):

```sh
container build --platform linux/arm64 -t myrunner-base:dev -f baseimage/Containerfile .
container builder delete --force
```

The builder VM uses 2 CPUs and 2 GB while it runs, so delete it after building.

## What is in it

- Debian trixie, pinned by digest, with apt pinned to a `snapshot.debian.org` date (`DEBIAN_SNAPSHOT`). To update, bump both together.
- `ca-certificates`, `curl`, `git`, `jq`, `procps`.
- The Docker engine (`docker.io`, `docker-cli`, `iptables`), installed but started only when the **Scale set** enables Docker.
- `socat`, which exposes the egress socket that **myrunner** mounts into the VM as `http://127.0.0.1:3128`.
- System-wide proxy settings pointing at that relay, so ordinary tools reach the **Egress allowlist** without per-workflow setup: `http_proxy`, `https_proxy`, `no_proxy` (and their uppercase forms) in the image environment, which every process in the VM inherits, including the runner and its job steps, and in `/etc/environment` for login sessions; an apt proxy in `/etc/apt/apt.conf.d/80myrunner-egress-proxy`; and `http.proxy` in the system git config. dockerd inherits the environment too.
- `vm-init`, the VM's entrypoint: it starts the egress relay, starts dockerd when `MYRUNNER_DOCKER=enabled`, then creates `/run/myrunner/ready`.

## The GitHub Actions runner

- The linux-arm64 runner (`RUNNER_VERSION`, `RUNNER_SHA256` in `Containerfile`) in `/opt/actions-runner`, plus its .NET dependencies, as its own layer after the Docker layer. The tarball is checked against the SHA-256 before it is unpacked. To update, bump both together from the [runner releases](https://github.com/actions/runner/releases).
- `run-job` (`/usr/local/sbin/myrunner-run-job`), which **myrunner** runs with the just-in-time runner config on stdin, so the config never shows up in a process listing on the host or in the VM. It points `HTTPS_PROXY`/`HTTP_PROXY` at the egress relay, hands the config to the runner through `ACTIONS_RUNNER_INPUT_JITCONFIG`, and execs `run.sh`. The runner takes one job and exits. Its only argument is `--private-repos-only`, which **myrunner** passes for a **Scale set** with `private_repos_only: true`.

## The Trusted trigger gate

- The gate (`cmd/trigger-gate`, see the root README for what it allows) is compiled in a `golang` build stage, pinned by digest, with `GOPROXY=off`, and copied to `/usr/local/libexec/myrunner/trigger-gate`. It uses only the Go standard library.
- `run-job` always sets `ACTIONS_RUNNER_HOOK_JOB_STARTED`: to `/usr/local/libexec/myrunner/job-started.sh`, or to `job-started-private-repos-only.sh` beside it when given `--private-repos-only`. The runner only accepts hook paths ending in `.sh`, `.ps1` or `.js`, so each is a shell wrapper that execs the gate. If a hook is missing, the runner fails the Job, so the gate fails closed.
- The runner reads the hook path from its own environment, set before any Job exists, and the VM is single-use, so a Job cannot replace the hook before it runs.
- The build fails if the gate or a wrapper is missing: the last layer runs both wrappers against a dispatch on `main` and checks that `pull_request_target` is refused.
