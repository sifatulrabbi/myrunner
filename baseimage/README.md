# Base image

The Debian trixie image every **Ephemeral runner** boots from. It is an OCI image for Apple `container` (ADR 0002).

Build it on the MacBook Pro:

```sh
container build --platform linux/arm64 -t myrunner-base:dev -f baseimage/Containerfile baseimage
container builder delete --force
```

The builder VM uses 2 CPUs and 2 GB while it runs, so delete it after building.

## What is in it

- Debian trixie, pinned by digest, with apt pinned to a `snapshot.debian.org` date (`DEBIAN_SNAPSHOT`). To update, bump both together.
- `ca-certificates`, `curl`, `git`, `jq`.
- The Docker engine (`docker.io`, `docker-cli`, `iptables`), installed but started only when the **Scale set** enables Docker.
- `socat`, which exposes the egress socket that **myrunner** mounts into the VM as `http://127.0.0.1:3128`.
- `vm-init`, the VM's entrypoint: it starts the egress relay, starts dockerd when `MYRUNNER_DOCKER=enabled`, then creates `/run/myrunner/ready`.

## Where the GitHub Actions runner goes

The runner is added in a later ticket, as its own `RUN` layer after the Docker layer in `Containerfile`, pinned to a version and checksum. The **Trusted trigger** gate goes in with it, registered as the runner's job-started hook.
