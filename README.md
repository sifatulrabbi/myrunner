# myrunner

Runs GitHub Actions jobs on my own Mac, one at a time, each in a throwaway VM, and delivers the results to the machines that serve my apps.

Start with [GLOSSARY.md](GLOSSARY.md) and [docs/adr](docs/adr).

## Runner host

1. Build the base image ([baseimage/README.md](baseimage/README.md)).
2. Give the runner GitHub App the repository permission **Actions: read and write** on every repo it serves. When myrunner destroys a VM in the middle of its Job (the disk guard, or a leftover found at startup), it cancels that Job's workflow run, force-cancelling it if it is still running a minute later; without the permission it logs a warning naming it and the run waits for its timeout. GitHub can only cancel a whole workflow run, not a single Job, so the run's other Jobs are cancelled too. Then store the App's private key in the Keychain: generic password, service `myrunner-github-app`, account = App ID, value = the PEM base64-encoded on one line.
3. Copy [myrunner.example.yaml](myrunner.example.yaml), adjust it, and run `go run ./cmd/myrunner -config myrunner.yaml`. On start it starts the egress proxy (Stripe's smokescreen, built into myrunner, so there is no separate binary and the old `egress.smokescreen` config key is gone; remove it from existing configs or they fail to load) on loopback, registers each **Scale set** (or reuses it, resetting its labels and runner settings if they drifted), retrying with a backoff while GitHub is unreachable, and runs each assigned Job in a fresh VM that is destroyed afterwards. The VM gets the just-in-time runner config on stdin and nothing else from the host. All **Scale sets** share one slot, so only one VM exists at a time; a **Scale set** with an assigned Job waits for the slot, and waiting **Scale sets** get it in the order their Jobs were assigned, so a busy **Scale set** can't starve another. A VM that fails to be destroyed is retried with a backoff and keeps the slot until it is gone. Before it listens for Jobs it destroys leftover VMs of its **Scale sets** from an earlier run, retrying with a backoff until they are gone. GitHub would keep a Job that was running in a leftover VM assigned to its vanished runner for about 10 minutes, holding up its **Scale set**, so myrunner looks that Job up among the in-progress workflow runs of the repos the **Scale set** serves, cancels its run, and starts no VM for it; the next Job starts within about a minute. Stop it with Ctrl-C, SIGTERM, SIGHUP, or SIGUSR2; running VMs are destroyed on the way out.

The canary is [sifatulrabbi/myrunner-canary](https://github.com/sifatulrabbi/myrunner-canary): `gh workflow run canary.yml -R sifatulrabbi/myrunner-canary` runs one Job on the `myrunner-canary` Scale set. `gh workflow run docker.yml -R sifatulrabbi/myrunner-canary` runs one Job on `myrunner-canary-docker` (`docker: true`) and one on `myrunner-canary-nodock` (Docker off); both are repo **Scale sets** on the canary repo, so a config needs entries for them to serve that workflow.

The steps above are for developing on the MacBook Pro. The Air runs only tagged releases, installed as below.

### Releases

Pushing a tag `v*` runs [.github/workflows/release.yml](.github/workflows/release.yml): `go vet` and `go test` on macOS, a darwin/arm64 build of `myrunner` (`myrunner -version` prints the tag), and the base image built from `baseimage/Containerfile` on a linux/arm64 runner and pushed to `ghcr.io/sifatulrabbi/myrunner-base:<tag>`. The GitHub Release carries the `myrunner` binary, `myrunner.plist` (the LaunchAgent template from [deploy/](deploy)), `base-image.txt` (the image pinned by digest, also in the release notes) and `SHA256SUMS` over all of them. A tag with a `-` (`v1.0.0-rc.1`) is published as a pre-release. Every pull request runs the same workflow as a dry run: tests, binaries and image are built, nothing is pushed or released. `gh workflow run release.yml --ref BRANCH` runs the dry run on a branch.

#### Runner updates

The base image pins the GitHub Actions runner, and myrunner disables the runner's self-update, so GitHub stops assigning Jobs to it about 30 days after a newer runner is released. [.github/workflows/runner-update.yml](.github/workflows/runner-update.yml) checks every day (and on `gh workflow run runner-update.yml`) for a new [actions/runner release](https://github.com/actions/runner/releases). When there is one, [baseimage/update-runner](baseimage/update-runner) pins its version and linux-arm64 SHA-256 in `baseimage/Containerfile`, taking the hash from the release notes and refusing it unless GitHub's digest of the asset agrees, and the workflow opens a pull request from `sifatul/runner-vX.Y.Z`. Merge it, push a tag, and run the install command below on the Runner host.

The workflow uses `GITHUB_TOKEN`, so the repository setting **Actions > General > Allow GitHub Actions to create and approve pull requests** must be on. Pull requests opened with `GITHUB_TOKEN` don't trigger `pull_request` workflows, so the workflow dispatches the release dry run on the branch itself and links it from the pull request; pushing a commit to the branch, or closing and reopening the pull request, runs the usual checks. A branch that already exists is left alone, so closing a runner pull request without deleting its branch skips that version. GitHub pauses scheduled workflows in a public repository after 60 days without activity; re-enable it from the Actions tab.

If the runner is too old anyway, it exits as soon as GitHub rejects its version, and myrunner logs `GitHub rejected the runner version in the base image; install a release with a newer runner` with the runner's own message.

### Install a release on a Runner host

myrunner runs as a LaunchAgent (`~/Library/LaunchAgents/io.github.sifatulrabbi.myrunner.plist`), not a system daemon, because Apple `container` runs in the user's login session. It starts at login, restarts after a crash or kill (at most once every 30 seconds), logs to `~/Library/Logs/myrunner/myrunner.log`, and runs `container system start` before myrunner on every start, so the VM runtime is up after a reboot too. It does not run before someone logs in: with FileVault on, a reboot waits for a login.

Steps marked **[admin]** need an administrator password; steps marked **[secret]** handle the GitHub App's private key. Everything else runs as the logged-in user.

1. **[admin]** Install Apple `container` 1.7.1, either with Homebrew (`brew install container`, no admin rights if Homebrew is already installed) or with the signed `.pkg` from [apple/container releases](https://github.com/apple/container/releases/tag/1.7.1).
2. Run `container system start` once in a terminal and accept the default kernel install. Later starts, including the one at each login, don't prompt.
3. **[secret]** Make sure the runner GitHub App has the permissions listed above, including **Actions: read and write**, and that each of its installations has accepted them. Store the runner GitHub App's private key in the login Keychain, as one base64 line, without the key appearing in any process's arguments (see the Deploy agent's setup below for why `security -i` on stdin), then delete the `.pem`:

   ```sh
   printf 'add-generic-password -U -s myrunner-github-app -a %s -w %s\n' APP_ID "$(base64 -i app.private-key.pem)" | security -i
   ```

4. Write the config to `~/.config/myrunner/myrunner.yaml`, starting from [myrunner.example.yaml](myrunner.example.yaml). A release install needs `vm.image: myrunner-base:release` (the install script tags the release's base image with this name); the script refuses to install otherwise.
5. Install, or upgrade to a newer tag, with the same command:

   ```sh
   curl -fsSL https://raw.githubusercontent.com/sifatulrabbi/myrunner/TAG/deploy/install.sh | sh -s -- TAG
   ```

   [deploy/install.sh](deploy/install.sh) downloads the release, checks every asset against `SHA256SUMS`, pulls the base image by digest and tags it `myrunner-base:release`, stops the running myrunner if there is one (its VMs are destroyed; a Job in progress fails, so upgrade while idle), installs `myrunner` into `~/.local/bin`, writes the LaunchAgent and loads it. It needs no admin rights and never reads the Keychain. Only one base image is kept: once the new myrunner is loaded, the script deletes every `ghcr.io/sifatulrabbi/myrunner-base` reference (the one it just pulled and any left by an interrupted install) and runs `container image prune`, which frees the previous release's image now that `myrunner-base:release` points at the new one. Local builds such as `myrunner-base:dev` are left alone. If that cleanup fails the install still succeeds and prints a warning saying what to remove by hand. `MYRUNNER_CONFIG`, `MYRUNNER_BIN_DIR` and `MYRUNNER_LABEL` override the config path, install directory and LaunchAgent label.

#### Verify

- `launchctl print gui/$(id -u)/io.github.sifatulrabbi.myrunner | grep -E '^\s*(state|pid|runs|last exit code) ='` shows `state = running` and a pid.
- `tail -f ~/Library/Logs/myrunner/myrunner.log` shows `myrunner started` with the release's `version`.
- `gh workflow run canary.yml -R sifatulrabbi/myrunner-canary`, then `gh run watch -R sifatulrabbi/myrunner-canary` passes, and the log shows the Job accepted and its VM destroyed.
- Restart after a crash: `launchctl kill SIGKILL gui/$(id -u)/io.github.sifatulrabbi.myrunner`. `launchctl print` then shows a new pid and `runs` one higher, the log shows `myrunner started` again, and another canary run passes. Killed mid-Job, the log shows `job ran on a VM myrunner destroyed, cancelling its workflow run` after the restart, and the next canary run starts within about a minute.
- Restart after a reboot: reboot, log in, and check `launchctl print` and a canary run as above, without running anything by hand.

#### Uninstall

```sh
launchctl bootout gui/$(id -u)/io.github.sifatulrabbi.myrunner
rm ~/Library/LaunchAgents/io.github.sifatulrabbi.myrunner.plist ~/.local/bin/myrunner
container image delete myrunner-base:release
rm -rf ~/Library/Logs/myrunner
```

The config, the `state_dir` and the Keychain item stay; remove them with `rm`, `rm -rf` and `security delete-generic-password -s myrunner-github-app -a APP_ID` if the host is leaving for good.

### Docker

A **Scale set** with `docker: true` gets a Docker daemon in each VM; one without it has the `docker` CLI but no daemon, so `docker info` fails. Workflows on a Docker-enabled **Scale set** use plain `docker run`, `docker build` (BuildKit, through `docker-buildx`), `services:` and `container:` with no proxy setup of their own; the canary's `docker.yml` exercises each of them:

- dockerd pulls images through the egress proxy, so every registry a workflow uses must be on the **Egress allowlist**. The example config lists Docker Hub (`registry-1.docker.io`, `auth.docker.io`, `production.cloudfront.docker.com`, which serves its layers) and GHCR.
- Every container and every build step gets `HTTP_PROXY`/`HTTPS_PROXY` (and lowercase) set to `http://172.17.0.1:3128`, the VM's egress relay on the docker bridge gateway, from the docker CLI's `proxies` config. The runner passes its own proxy settings to `container:` and `services:` containers, overriding that config, so on a Docker-enabled **Scale set** the runner and its steps use `http://172.17.0.1:3128` too; it is a VM address, so it works outside containers as well. A container has no other route out: the LAN, the **Runner host** and unlisted hosts are refused by the proxy, and a connection that skips the proxy has nowhere to go. Refusals are logged as `egress refused` with the **Job**, like any other.
- `NO_PROXY` is `localhost,127.0.0.1,::1`, so HTTP from a job container to a service container by name (`http://api:8080`) goes to the proxy and is refused. Add the service's name to `NO_PROXY` in that workflow.
- BusyBox `wget` (Alpine's default) cannot send HTTPS through a proxy: it sends `GET https://...` instead of `CONNECT`, which the proxy rejects with a 500. Use `curl` for HTTPS in Alpine containers. Alpine's package mirror `dl-cdn.alpinelinux.org` is not on the example allowlist; add it if your builds run `apk add`.
- Docker only starts with every capability and a writable `/proc/sys` in the VM, which are given only to Docker-enabled **Scale sets** (ADR 0002). A Docker VM takes about 2 seconds to start, against about half a second without Docker.

### Trusted triggers

Only a **Trusted trigger** runs a Job. The gate (`cmd/trigger-gate`) is baked into the base image and runs as the runner's job-started hook, before the first workflow step, so no repository can change or skip it. It reads the event the runner was given and allows only:

| Event | Allowed when |
| --- | --- |
| `pull_request` | into `main`, from a branch of the same repository (head repo id equals base repo id) |
| `push` | to `refs/heads/main` |
| `workflow_dispatch` | on `refs/heads/main` |

Everything else is refused before any workflow step runs: fork pull requests, pull requests into other branches, pushes to other branches or tags, dispatches on other refs, `pull_request_target`, `workflow_run`, `schedule`, `issue_comment`, and any event whose payload it cannot read. On a refusal the gate prints an error naming the refused trigger and kills the runner's worker process, so no later step runs, not even one with `if: always()` or an action's `pre:` script; the runner hook alone would only fail its own step. **myrunner** logs the reason when the runner exits and destroys the VM. A dispatch is limited to `main` because a branch already gets CI through a pull request into `main`; allowing dispatch on any ref would run code that no pull request has shown.

GitHub also blocks `pull_request_target` on public repositories by default, failing the run at startup before any Job is queued ([default policy](https://gh.io/securely-using-pull_request_target#default-policy-for-pull_request_target)); the gate refuses it anyway, in case that policy is relaxed or the repo is private.

Two more layers:

- The `dahuki-labs` org's runner group does not allow public repositories, so GitHub never routes a public org repo's Job to the **Runner host**, and its **Scale set** sets `private_repos_only: true` in case that setting is ever changed.
- In each opted-in public repo, set Settings, Actions, General, "Approval for running fork pull request workflows from contributors" to "Require approval for all external contributors". A fork pull request then waits for a maintainer before GitHub even queues its Job.
- If the gate is ever shown to be bypassable, set `private_repos_only: true` on a **Scale set** in the config. The gate then also refuses every Job whose event says the repository is public. The check lives in the gate, per Job, rather than in a GitHub API call at startup, because an org **Scale set** serves repos that are created or made public after myrunner starts, and the event's `repository.private` is what GitHub says about the repo at the moment the Job was queued.

## Deploy agent

The **Deploy agent** (`cmd/deploy-agent`) runs on a **Deploy target**. It polls GitHub Deployments outbound for the repos and environments in its config, pulls the image each new **Deployment** names, restarts the app with the compose file and env file that live on the **Deploy target**, checks its health, and reports `in_progress`, then `success` or `failure` as Deployment statuses. See [ADR 0001](docs/adr/0001-deploy-targets-pull-deployments.md).

### Deployment payload contract

A **Deployment** names its image in the payload's `image` field: an OCI reference from any registry, with a tag or digest, preferably pinned by digest.

```json
{"image": "ghcr.io/owner/app@sha256:4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"}
```

`docker.io/owner/app:1.2.3`, `owner/app:1.2.3` and `registry.example.com:5000/team/app:v2` work the same way. The agent pulls nothing and reports `failure` when:

- `image` is missing or malformed, has neither tag nor digest, or names a repository other than the app's `image_repository` (`owner/app`, `docker.io/owner/app` and `index.docker.io/owner/app` are the same repository, and `nginx` is `docker.io/library/nginx`)
- the app sets `require_digest` and `image` has no digest
- the app sets `allowed_creators` and the **Deployment**'s `creator.login` isn't one of them (a workflow's `GITHUB_TOKEN` creates them as `github-actions[bot]`)
- the app sets `allowed_refs` and the **Deployment**'s `ref` isn't one of them; `ref` is compared exactly as the workflow passed it, so pass the branch name, not the commit SHA

A workflow creates one with:

```sh
gh api repos/OWNER/REPO/deployments -f ref="$GITHUB_REF_NAME" -f environment=production \
  -F auto_merge=false -F 'required_contexts[]' -f 'payload[image]=ghcr.io/owner/app@sha256:...'
```

The agent applies the newest **Deployment** for each app's environment that hasn't finished: no status yet, or `queued`, `pending` or `in_progress`. It never re-applies one that ended in `success` or `failure`, even after a restart. An agent stopped mid-deploy, whether killed or shut down with SIGINT or SIGTERM, leaves that **Deployment** `in_progress`, and the next start applies it again; applying the same image twice is harmless. A status the agent has already decided on is still sent while it shuts down. Pull, compose apply and health check must finish within the app's `deploy_timeout` (default 10m).

Only the newest **Deployment** ever runs. When it finishes, the agent walks back through older ones in that environment and marks each unfinished one `inactive` ("Superseded by Deployment N"), so **Deployments** created while the agent was offline are caught up by applying the newest and retiring the rest. If the newest succeeded, it also marks the previously successful one `inactive`, because GitHub's own `auto_inactive` skips production environments. The walk stops at the first `success` or `inactive` **Deployment**, since everything before it was settled when that one was handled.

Rolling back is creating a new **Deployment** whose payload names the older image; it is applied like any other.

Status descriptions are public to anyone who can read the repo, so they carry only fixed phrases such as `pull failed, see Deploy agent log`. The full error, which can include docker or compose output, goes only to the agent's local log.

### Compose contract for apps

- `compose_dir` holds `compose.yaml` (or `compose.yml`, `docker-compose.yaml`, `docker-compose.yml`) defining the service named in `service`. A `compose.override.yaml` next to it is still applied.
- `name` and `service` may contain only letters, digits, `_`, `.` and `-`, and start with a letter or digit.
- The agent never edits these files. For each **Deployment** it writes `<state_dir>/<app name>.compose.override.yaml`, which sets that service's `image` to the payload's image and adds `env_file` to its `env_file` list, then runs `docker compose --project-directory <compose_dir> -f <compose file> [-f <compose override>] -f <generated override> up --detach --no-deps --pull never <service>`.
- The service's own `image:` is only what a manual `docker compose up` would run; the deployed image always comes from the **Deployment**.
- The service must answer `health_check.url` with a 2xx once it's ready, within `health_check.timeout`.
- `state_dir` is kept `0700` and the generated override `0600`, even if they already existed with looser modes.
- Secrets stay in `env_file` on the **Deploy target**; they never pass through GitHub or a **Job**.

### Setup

1. The **Deploy agent** uses its own GitHub App, separate from myrunner's. It needs only the repository permission **Deployments: read and write** (Deployment statuses are written through it) plus the mandatory **Metadata: read**, installed on the repos it deploys.
2. Store the App's private key in the login Keychain as one base64 line (`security` hex-encodes multi-line values). Feed the command to `security -i` on stdin; `printf` is a shell builtin, so the key never appears in any process's arguments, where other processes could read it with `ps`:

   ```sh
   printf 'add-generic-password -U -s myrunner-deploy-agent -a %s -w %s\n' APP_ID "$(base64 -i app.private-key.pem)" | security -i
   ```

   Ending the command with a bare `-w` so `security` prompts instead doesn't work: the base64 key is over 2,000 characters and a macOS terminal accepts at most 1,024 on one input line. The Keychain keeps the key from other users on the **Deploy target**, not from other processes running as the same user. Delete the downloaded `.pem` afterwards.
3. Copy [deploy-agent.example.yaml](deploy-agent.example.yaml), fill in `app_id`, `installation_id` and the apps, and run `go run ./cmd/deploy-agent -config deploy-agent.yaml`.

### Demo: deploy a hello image

1. On the **Deploy target**, create `~/apps/hello/compose.yaml`:

   ```yaml
   services:
     web:
       image: stefanprodan/podinfo:6.7.0
       ports: ["127.0.0.1:8080:9898"]
   ```

   and an env file next to it containing `PODINFO_UI_MESSAGE=hello from the Deploy target`.
2. Point an app in `deploy-agent.yaml` at a test repo the App is installed on: `image_repository: ghcr.io/stefanprodan/podinfo`, `environment: production`, `compose_dir` and `env_file` as absolute paths to the files above, `service: web`, `health_check.url: http://127.0.0.1:8080/healthz`. Leave `allowed_creators` unset, since `gh` creates the **Deployment** as you, not `github-actions[bot]`. Start the agent.
3. Create a **Deployment**:

   ```sh
   gh api repos/OWNER/TEST_REPO/deployments -f ref=main -f environment=production \
     -F auto_merge=false -F 'required_contexts[]' -f 'payload[image]=ghcr.io/stefanprodan/podinfo:6.7.1'
   ```

4. Within one poll interval, `curl -s 127.0.0.1:8080 | jq '{version, message}'` shows `6.7.1` and the env file's message, and `gh api repos/OWNER/TEST_REPO/deployments/<id>/statuses --jq '.[].state'` lists `success` then `in_progress`.

### Tests

`go test ./...` is hermetic. `DEPLOY_AGENT_DOCKER=1 go test ./internal/deployagent/dockercompose/` also drives the agent against the local Docker daemon, deploying podinfo from Docker Hub and then from GHCR with GitHub faked.
