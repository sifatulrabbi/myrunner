# myrunner

Runs GitHub Actions jobs on my own Mac, one at a time, each in a throwaway VM, and delivers the results to the machines that serve my apps.

Start with [GLOSSARY.md](GLOSSARY.md) and [docs/adr](docs/adr).

## Deploy agent

The **Deploy agent** (`cmd/deploy-agent`) runs on a **Deploy target**. It polls GitHub Deployments outbound for the repos and environments in its config, pulls the image each new **Deployment** names, restarts the app with the compose file and env file that live on the **Deploy target**, checks its health, and reports `in_progress`, then `success` or `failure` as Deployment statuses. See [ADR 0001](docs/adr/0001-deploy-targets-pull-deployments.md).

### Deployment payload contract

A **Deployment** names its image in the payload's `image` field: a full OCI reference from any registry, preferably pinned by digest.

```json
{"image": "ghcr.io/owner/app@sha256:4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"}
```

`docker.io/owner/app:1.2.3`, `owner/app:1.2.3` and `registry.example.com:5000/team/app:v2` work the same way. A **Deployment** with a missing or malformed `image` is reported `failure` without touching the app. A workflow creates one with:

```sh
gh api repos/OWNER/REPO/deployments -f ref="$GITHUB_SHA" -f environment=production \
  -F auto_merge=false -F 'required_contexts[]' -f 'payload[image]=ghcr.io/owner/app@sha256:...'
```

The agent applies the newest **Deployment** for each app's environment that has no status yet (`queued` and `pending` count as none), so it never re-applies one it already reported, even after a restart. Catching up on older **Deployments** and marking superseded ones inactive is #12.

### Compose contract for apps

- `compose_dir` holds `compose.yaml` (or `compose.yml`, `docker-compose.yaml`, `docker-compose.yml`) defining the service named in `service`. A `compose.override.yaml` next to it is still applied.
- The agent never edits these files. For each **Deployment** it writes `<state_dir>/<app name>.compose.override.yaml`, which sets that service's `image` to the payload's image and adds `env_file` to its `env_file` list, then runs `docker compose --project-directory <compose_dir> -f <compose file> [-f <compose override>] -f <generated override> up --detach --no-deps --pull never <service>`.
- The service's own `image:` is only what a manual `docker compose up` would run; the deployed image always comes from the **Deployment**.
- The service must answer `health_check.url` with a 2xx once it's ready, within `health_check.timeout`.
- Secrets stay in `env_file` on the **Deploy target**; they never pass through GitHub or a **Job**.

### Setup

1. The **Deploy agent** uses its own GitHub App, separate from myrunner's. It needs only the repository permission **Deployments: read and write** (Deployment statuses are written through it) plus the mandatory **Metadata: read**, installed on the repos it deploys.
2. Store the App's private key in the Keychain as one base64 line (`security -w` hex-encodes multi-line values): `security add-generic-password -s myrunner-deploy-agent -a <app id> -w "$(base64 -i app.private-key.pem)"`.
3. Copy [deploy-agent.example.yaml](deploy-agent.example.yaml), fill in `app_id`, `installation_id` and the apps, and run `go run ./cmd/deploy-agent -config deploy-agent.yaml`. `-once` polls every app once and exits.

### Demo: deploy a hello image

1. On the **Deploy target**, create `~/apps/hello/compose.yaml`:

   ```yaml
   services:
     web:
       image: stefanprodan/podinfo:6.7.0
       ports: ["127.0.0.1:8080:9898"]
   ```

   and an env file next to it containing `PODINFO_UI_MESSAGE=hello from the Deploy target`.
2. Point an app in `deploy-agent.yaml` at a test repo the App is installed on: `environment: production`, `compose_dir` and `env_file` as absolute paths to the files above, `service: web`, `health_check.url: http://127.0.0.1:8080/healthz`. Start the agent.
3. Create a **Deployment**:

   ```sh
   gh api repos/OWNER/TEST_REPO/deployments -f ref=main -f environment=production \
     -F auto_merge=false -F 'required_contexts[]' -f 'payload[image]=ghcr.io/stefanprodan/podinfo:6.7.1'
   ```

4. Within one poll interval, `curl -s 127.0.0.1:8080 | jq '{version, message}'` shows `6.7.1` and the env file's message, and `gh api repos/OWNER/TEST_REPO/deployments/<id>/statuses --jq '.[].state'` lists `success` then `in_progress`.

### Tests

`go test ./...` is hermetic. `DEPLOY_AGENT_DOCKER=1 go test ./internal/deployagent/dockercompose/` also drives the agent against the local Docker daemon, deploying podinfo from Docker Hub and then from GHCR with GitHub faked.
