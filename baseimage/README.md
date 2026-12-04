# Base image

The Debian trixie image every **Ephemeral runner** boots from. It is an OCI image for Apple `container` (ADR 0002).

Build it on the MacBook Pro, from the repository root (the build compiles the **Trusted trigger** gate from `cmd/trigger-gate`):

```sh
container build --platform linux/arm64 -t myrunner-base:dev -f baseimage/Containerfile .
container builder delete --force
```

The builder VM uses 2 CPUs and 2 GB while it runs, so delete it after building.

Releases build the same Containerfile with `docker buildx` on a GitHub-hosted linux/arm64 runner and push it to `ghcr.io/sifatulrabbi/myrunner-base:<tag>`; the install script pulls it by digest (see the root README).

## What is in it

- Debian trixie, pinned by digest, with apt pinned to a `snapshot.debian.org` date (`DEBIAN_SNAPSHOT`). To update, bump both together.
- `ca-certificates`, `curl`, `git`, `jq`, `procps`.
- The Docker engine (`docker.io`, `docker-cli`, `docker-buildx`, `iptables`), installed but started only when the **Scale set** enables Docker. With `docker-buildx`, `docker build` uses BuildKit.
- Egress for Docker containers and builds. A container has its own network namespace and cannot reach the VM's `127.0.0.1`, so `/etc/docker/daemon.json` pins the default bridge gateway to `172.17.0.1`, where the egress relay also listens (it binds every VM address), and `/root/.docker/config.json` sets `proxies.default` to `http://172.17.0.1:3128`. The docker CLI then adds `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` (and the lowercase forms) to every `docker run` and `docker create`, and passes them as build args to `docker build`. Containers on user-defined networks (`services:`, compose) reach the same address through their own gateway. dockerd itself pulls through `http://127.0.0.1:3128`, from the image environment.
- `socat`, which exposes the egress socket that **myrunner** mounts into the VM as `http://127.0.0.1:3128`.
- System-wide proxy settings pointing at that relay, so ordinary tools reach the **Egress allowlist** without per-workflow setup: `http_proxy`, `https_proxy`, `no_proxy` (and their uppercase forms) in the image environment, which every process in the VM inherits, including the runner and its job steps, and in `/etc/environment` for login sessions; an apt proxy in `/etc/apt/apt.conf.d/80myrunner-egress-proxy`; and `http.proxy` in the system git config. dockerd inherits the environment too.
- `vm-init`, the VM's entrypoint: it starts the egress relay on port 3128 of every VM address, starts dockerd when `MYRUNNER_DOCKER=enabled`, then creates `/run/myrunner/ready`.

## The GitHub Actions runner

- The linux-arm64 runner (`RUNNER_VERSION`, `RUNNER_SHA256` in `Containerfile`) in `/opt/actions-runner`, plus its .NET dependencies, as its own layer after the Docker layer. The tarball is checked against the SHA-256 before it is unpacked. A daily workflow bumps both together with `update-runner` and opens a pull request (see "Runner updates" in the root README); by hand, run `gh api repos/actions/runner/releases/latest | baseimage/update-runner baseimage/Containerfile` from the repository root.
- `run-job` (`/usr/local/sbin/myrunner-run-job`), which **myrunner** runs with the just-in-time runner config on stdin, so the config never shows up in a process listing on the host or in the VM. It refuses to start the runner unless the Trusted trigger gate hook is an executable file, hands the config to the runner through `ACTIONS_RUNNER_INPUT_JITCONFIG`, and runs `run.sh` with `ACTIONS_RUNNER_RETURN_VERSION_DEPRECATED_EXIT_CODE=1`, so a runner GitHub rejects as too old exits 7 instead of 0 and **myrunner** can say so. When `MYRUNNER_DOCKER=enabled`, it points the runner's `http_proxy`/`https_proxy` (and uppercase) at `MYRUNNER_CONTAINER_EGRESS_PROXY` (`http://172.17.0.1:3128`), because the runner copies its own proxy settings into `container:` and `services:` containers, where `127.0.0.1` is the container itself. The runner takes one job and exits; if the gate refused the Job, `run-job` prints the reason and exits non-zero. Its only argument is `--private-repos-only`, which **myrunner** passes for a **Scale set** with `private_repos_only: true`.

## The Trusted trigger gate

- The gate (`cmd/trigger-gate`, see the root README for what it allows) is compiled in a `golang` build stage, pinned by digest, with `GOPROXY=off`, and copied to `/usr/local/libexec/myrunner/trigger-gate`. It uses only the Go standard library.
- `run-job` always sets `ACTIONS_RUNNER_HOOK_JOB_STARTED`: to `/usr/local/libexec/myrunner/job-started.sh`, or to `job-started-private-repos-only.sh` beside it when given `--private-repos-only`. The runner only accepts hook paths ending in `.sh`, `.ps1` or `.js`, so each is a shell wrapper that execs the gate with `-stop-runner-on-refusal`. A missing hook would only fail the hook's own step, so `run-job` refuses to start the runner without one.
- The runner runs the hook as a step that fails only itself; later steps with `if: always()` and actions' `pre:` scripts would still run ([JobExtension.cs](https://github.com/actions/runner/blob/v2.338.2/src/Runner.Worker/JobExtension.cs#L303-L312)). So on a refusal, or any error of its own, a gate given `-stop-runner-on-refusal` writes the reason to `/run/myrunner/trigger-refused` and SIGKILLs its `Runner.Worker` ancestor while the hook step is still running. Without that flag a refusal only prints the error and exits 1, so running the gate anywhere else, such as in this repo's own tests inside a GitHub Actions job, never signals a runner.
- The runner reads the hook path from its own environment, set before any Job exists, and the VM is single-use, so a Job cannot replace the hook before it runs.
- The build fails if the gate or a wrapper is missing: the last layer runs both wrappers against a dispatch on `main` and checks that `pull_request_target` is refused.
