# The Egress allowlist allows all of Azure blob storage

The runner uploads **Job** logs, step summaries, artifacts and caches to Azure blob storage, so the **Egress allowlist** must reach it. GitHub's self-hosted runner docs name only `*.blob.core.windows.net`, and smokescreen matches only a leading `*.`, so the entry lets a **Job** reach every Azure storage account, not just GitHub's. We accept that. The **Egress allowlist** exists to keep **Jobs** off the local network, the **Runner host** and the rest of the internet; it does not stop a **Job** from sending data out. `github.com`, `api.github.com`, `ghcr.io` and Docker Hub already accept writes from anyone holding their own credentials, so a compromised dependency can send secrets out through them whether Azure blob storage is reachable or not.

## Considered Options

- **List GitHub's storage accounts by name**: GitHub's `/meta` API lists them under `domains.actions_inbound` (`productionresultssa0` to `productionresultssa199`, with gaps, about 160 hosts today). Rejected because the set has grown before and will again, and a missing account breaks log and artifact uploads for whichever **Job** lands on it, while the exfiltration channel through GitHub itself stays open.
- **Fetch `/meta` when myrunner starts and allow what it lists**: narrow and self-updating, but it puts a GitHub API call between myrunner and every start, makes the allowlist something other than what the YAML config says, and still leaves GitHub as a channel.

## Consequences

- A **Job** can upload anything to any Azure storage account it has a SAS token or key for.
- A **Job** can also download from any Azure storage account, including public containers anyone can create, so tools and commands can come in this way as well as data going out.
- If keeping secrets in becomes a goal, the **Egress allowlist** is not the tool: it needs a proxy that inspects TLS, or **Jobs** that never hold secrets worth taking.
