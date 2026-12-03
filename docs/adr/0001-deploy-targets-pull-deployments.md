# Deploy targets pull Deployments; Jobs never reach into them

A **Job** ends by publishing an image to a registry and creating a GitHub **Deployment** that names it. An agent on each **Deploy target** watches for **Deployments**, pulls the image from whichever registry the **Deployment** names, applies it, and reports the outcome back as a Deployment status. We treat the **Runner host** and **Deploy target** as separate machines even while they share one MacBook Air, so the design holds once either moves elsewhere. Because the two machines only ever talk through GitHub and the registry, an **Ephemeral runner** never needs a route to the local network.

## Considered Options

- **Push over SSH from the Job**: the usual pattern, and what `sifatul-api` did before. We rejected it because the **Egress allowlist** would need an exception into the local network, a deploy key would live in GitHub secrets, and a deploy would fail outright whenever the **Deploy target** was offline.
- **Deploy from the Job via the host's Docker socket**: the easiest option while everything is one machine, and the reason we rejected it. A Job that controls the **Deploy target**'s container daemon controls every app on it.

## Consequences

- Each **Deploy target** runs a small agent with its own GitHub App, which needs read and write access to repository Deployments; GitHub has no separate permission for Deployment statuses, so the agent's credential can also create Deployments.
- Anyone who can create a **Deployment** chooses what it names, so a **Deploy agent** accepts only **Deployments** naming its app's configured image repository, and optionally only those from trusted creators and refs. Everything else is reported as failed without pulling.
- Rollback is a new **Deployment** naming an older image, not a re-run of a **Job**.
- The registry is configuration: GHCR, Docker Hub, or any OCI registry works without changing the flow.
