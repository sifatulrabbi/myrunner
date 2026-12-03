# myrunner

A personal system that runs GitHub Actions jobs on hardware Sifatul owns, and delivers the results to the machines that serve his apps.

## Language

### Running jobs

**Runner host**:
A machine that runs **Ephemeral runners**. It never serves apps, even when it shares hardware with a **Deploy target**.
_Avoid_: server, homelab, the Mac

**Ephemeral runner**:
An isolated environment that exists for exactly one **Job** and is destroyed when that **Job** ends.
_Avoid_: worker, agent, runner (alone)

**Scale set**:
A named pool of **Ephemeral runners** that a workflow targets by name; a **Job** reaches the **Runner host** only by naming a **Scale set**.
_Avoid_: label, runner group, lane

**Job**:
One GitHub Actions job that targets a **Scale set**. **Jobs** run one at a time across all **Scale sets**.
_Avoid_: run, build, task

**Trusted trigger**:
An event allowed to start a **Job**: a pull request into `main` from a branch of the same repository, a push to `main`, or a manual dispatch on `main`. Pull requests from forks are never trusted.
_Avoid_: allowed event, safe trigger

**Egress allowlist**:
The only network destinations an **Ephemeral runner** may reach; everything else, including the local network and the **Runner host**, is unreachable.
_Avoid_: firewall, whitelist

### Delivering apps

**Deploy target**:
A machine that runs apps, always treated as a separate machine from the **Runner host**, even when both are the same hardware.
_Avoid_: server, host, VM

**Deployment**:
A request to run one specific image version of an app on a **Deploy target**. The **Deploy target** pulls it; a **Job** never reaches into a **Deploy target**.
_Avoid_: release, rollout, push

**Deploy agent**:
The process on a **Deploy target** that watches for **Deployments**, applies them, and reports their outcome.
_Avoid_: deployer, CD bot, watcher
