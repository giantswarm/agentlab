# Getting started

Everything from an empty machine to a Claude Code session driving the
platform. The [README](../README.md) has the short version; this page is the
full walkthrough, including what `agentlab configure` discovers about the host
and how to exercise the identity on its own.

## Requirements

`docker` (or Podman >= 4's docker-compatible CLI). That is the whole list;
`go` (>= 1.26) only to build from source.

kind is not on it: it is built into `agentlab` as a Go dependency
(`sigs.k8s.io/kind`), which creates and deletes the cluster and side-loads
images through kind's own packages. The Kubernetes version the lab boots is
that kind release's default node image — `agentlab configure` names both
(`kind v0.32.0 (gsoci.azurecr.io/giantswarm/kind-node:v1.36.1)`), and a new agentlab release moves them
together. kind drives the container engine through its CLI, so `docker` (or
`podman`) is the prerequisite it does not remove.

Neither is `helm`: the binary embeds Helm 4's SDK, so the platform installs
with Helm 4's kstatus wait (which waits on the chart's Flux custom resources,
so the install returns with every component Ready) whatever Helm, if any, is
on the machine. The release it writes is a regular Helm release — `helm -n
agent-platform status agent-platform` with `KUBECONFIG=state/kubeconfig` reads
it.

Nor is `kubectl`: every call the lab makes to the apiserver — applying its
rendered manifests (server-side, under the field manager `agentlab`), reading
a status, the rollout waits, the RBAC reviews behind `agentlab test` — goes
through client-go in the binary, bound to the cluster's own kubeconfig,
`state/kubeconfig`. `agentlab pods` (`-n agent-platform` for one namespace)
is how *you* look at the lab's pods, from any directory; kubectl is the
optional deeper look (`describe`, events):
`KUBECONFIG=state/kubeconfig kubectl -n agent-platform describe pod <name>`.
The API server listens on `127.0.0.1:<apiServerPort>` (`agentlab.yaml`,
6443 by default; a second lab on the machine takes its own), fixed at node
creation, so a recreated lab keeps its address and an agent sandbox's
egress allow list can name it.

Under **rootless Podman** the lab publishes its ports from your own network
namespace, which cannot bind anything below
`net.ipv4.ip_unprivileged_port_start` (1024 by default). `agentlab configure`
detects this and moves the agentgateway edge off its default 443 — to 8443,
so the public URLs gain `:8443` — and reports the move. Run Podman as root, or
lower the sysctl, to keep 443.

## Docker resources

The lab runs the whole platform on a single kind node, so whatever backs
docker has to fit it — a Docker Desktop VM, Colima or a podman machine on a
Mac, the host itself under rootless Podman on Linux. **CPU is the binding
constraint, and it is a hard one**: the kube-scheduler refuses
a pod whose CPU *request* does not fit, so a node that is 100m short simply
leaves pods `Pending` forever. It does not degrade, it stalls.

What a full default lab requests and uses (measured on a live lab on the 4.x
line — agent-platform 4.15.2 —
2026-09-14, the use column keeping the higher of that and the 2026-09-11 reading on 4.7.11; the first column is what the kube-scheduler is asked for, the
second what the containers' memory working sets summed to):

| | CPU requests | memory requests | memory in use |
|---|---|---|---|
| kind's Kubernetes: apiserver, controller-manager, scheduler, etcd, CNI, CoreDNS | 950m | 290 MiB | ~2.0 GiB (the apiserver 1.6 GiB after a day of platform churn) |
| Dex | 50m | 64 MiB | 40 MiB |
| the agent platform: muster + valkey (256 MiB and a 64 MiB metrics sidecar), agentgateway + controller, mcp-kubernetes, agent-manager | 510m | 928 MiB | 245 MiB |
| the agents runtime: kagent controller + UI | 200m | 384 MiB | 110 MiB |
| Agent Substrate (from the chart): the WorkerPool's four gVisor workers at 250m/512Mi each; the control plane in `ate-system` (ate-api-server ×2, ate-controller, atelet, atenet router/egress/dns, RustFS) and the podcertificate-controller declare nothing | 1000m | 2048 MiB | 480 MiB (a worker idles at 9 MiB) |
| the platform Postgres (from the chart): the CloudNativePG operator and the one-instance Cluster declare nothing | 0 | 0 | ~180 MiB (the operator 63, the instance 114 right after its bootstrap) |
| model-manager | 55m | 80 MiB | 15 MiB |
| Backstage | 20m | 250 MiB | 500 MiB |
| the chart's Flux engine: the Flux Operator plus the `FluxInstance`'s source-controller and helm-controller (the lab shape brings it with the platform — it delivers every component and the agents) | 250m | 192 MiB | 320 MiB |
| observability: kube-state-metrics + mcp-prometheus (the Prometheus server, its operator and node-exporter declare nothing) and the OTLP receiver | 315m | 376 MiB | 735 MiB (the server 564 MiB) |
| the fleet's admission: Kyverno's admission controller alone, with the `flux-multi-tenancy` policy (installed with the platform) | 100m | 128 MiB | 66 MiB |
| **total** | **≈ 3.5 CPU** | **≈ 4.7 GiB** | **≈ 4.7 GiB** |

On a chart without Agent Substrate and the platform Postgres — the 0.10
product's 3.x line — kagent's bundled PostgreSQL (250m / 256 MiB) takes the
place of the two chart-shipped rows, and every agent is a pod of its own.

The requests column and the use column disagree in both directions: Backstage,
Prometheus and the kind apiserver use several times what they declare, while
Substrate's WorkerPool reserves two GiB for workers that idle at 40 MiB — the
reservation is capacity for the agents' sandboxes (one worker hosts one actor;
its limits, 2 CPU / 2 GiB, bound that actor), not what runs idle. So the CPU
floor is the requests (a request that does not fit never schedules), and the
memory floor is the measured use with a quarter of headroom — for the turns
(a Go ADK turn's working set on a worker is 55–70 MiB, about 0.3 core for a
second or two) and for Backstage and Prometheus growing under load — never
below the requests.

Give docker at least:

| | CPUs | Memory |
|---|---|---|
| the full default lab (platform + agents + observability + Backstage) | **4** | **6 GiB** (the floor is 5.8 GiB; whole GiB) |
| platform + agents only (`configure --backstage=false --observability=false`) | 4 (the WorkerPool is a CPU of requests by itself) | 5 GiB (4.3 GiB) |
| the platform without agents (`configure --agents=false`; Backstage and observability stay on) | 3 | 5 GiB (4.9 GiB) |
| the platform alone (`configure --agents=false --backstage=false --observability=false`) | 3 | 4 GiB (3.3 GiB) |

Those are the floors `agentlab up` enforces — computed for what the chart
about to be installed ships (its rendered roster, so a lab on the 3.x line is
held to that line's smaller floor) — and they already include room for the
pods the platform creates at run time: with Substrate a Go ADK turn inside a
pre-provisioned worker, without it six agent pods. `agentlab up` checks the
runtime before any cluster work — it prints the measured CPUs and memory next
to this configuration's requests, use and floor on every boot, refuses below
the CPU floor and warns below the memory one. Give it 6 CPUs and 8 GiB if you
have them: the lab is then comfortable rather than exactly large enough.

Two CPUs — what a small Docker Desktop or Colima VM gives you — is not enough
for any of it. The symptoms are specific, and worth recognising because
nothing says "out of CPU": `agentgateway` (or any late pod) sits `Pending` while
`kubectl describe node` shows CPU requests at 95%+ of allocatable; the
platform install then waits on a workload that will never start and times
out. With the platform up but the node full, `models-test` gets as far as the
agent turn and fails there — Substrate's workers cannot be scheduled, so the
agent's `AgentTemplate` never goes `Ready` on the Harness.

Disk is not usually the constraint. A first boot pulls a few GiB of images —
on the *host*, always, and side-loads them into the node — and that host
cache survives `agentlab down`, so a re-boot does not pay for them again.

## Quick start

Install the `agentlab` binary into `~/.local/bin` (on your `PATH`) one of
three ways:

```bash
# From a GitHub release — assets are named agentlab-<os>-<arch>:
curl -Lo ~/.local/bin/agentlab https://github.com/giantswarm/agentlab/releases/latest/download/agentlab-linux-amd64
chmod +x ~/.local/bin/agentlab

# Via go install (GOBIN names the folder):
GOBIN=~/.local/bin go install github.com/giantswarm/agentlab@latest

# From source (clone this repo first):
CGO_ENABLED=0 go build -o ~/.local/bin/agentlab .
```

Keep it current with `agentlab self-update`, which installs into
`~/.local/bin` and moves a release installed elsewhere there. Labs live in
the freedesktop folders — configuration in `~/.config/agentlab`, state (the
lab CA, kubeconfigs) in `~/.local/state/agentlab` — so `agentlab` runs from any
directory (see [Where things live](cli.md#where-things-live)). Every command also starts with a
one-line hint on stderr while a newer release is out — a hint, never a gate:
an outdated agentlab keeps working (see [Keeping agentlab current](cli.md#keeping-agentlab-current)).

Then bring the lab up:

```bash
export ANTHROPIC_API_KEY=sk-ant-...   # optional: powers the agents + Backstage AI chat (or record a vault reference: agents.md "The model")
agentlab up              # first run: asks one question, then certs, kind cluster, Dex, RBAC, the agent platform — verified
agentlab open portal     # the portal (Backstage) in the browser; `open agents` the kagent UI
agentlab platform-test   # headless proof: Dex -> muster -> mcp-kubernetes -> apiserver, + the per-server OAuth sign-in challenge
agentlab models-test     # with a model server on the host: pull -> ModelConfig -> agent turn -> delete, through the platform
agentlab serving-test    # with platform.serving: the lab preset on llm-d -> Ready on the CPU runtime -> ModelConfig -> a completion through the models Gateway -> agent turn -> unload
agentlab agents-test     # agent-manager as the signed-in user: create -> ready -> update -> plugins -> delete via muster; a viewer's create is Forbidden; the ServiceAccount holds no RBAC beyond its switches' (minting: the skills-Secret Role; organizations: read-only namespace and organization discovery; tenants: the reconciler's ClusterRole); a golden whose skill comes from a private repository boots with the credential
agentlab toolsets-test   # declared toolsets end to end: agent-manager requires one, the Agent carries the header, muster resolves and refuses per request, agents see their toolset, a per-server sign-in scopes tools to the token, the portal's Tools step and apply path
agentlab a2a-test        # turns over native gRPC through the edge as the surfaces drive them: the route and its JWT policy, no token refused, a forged x-user-id replaced, discovery with annotations, a streamed turn, HITL approve/reject, CancelTask server-side
agentlab a2a-entry-test  # platform.klausGateway.a2aEntry: an outside application's token from two issuers through the edge, cards, refusals, metadata, the organizations permission matrix
```

In an empty directory `up` runs the same discovery as `configure` (below),
prints it, and asks one question: use the detected defaults — the agent
platform with agents, observability and Backstage, three users, the free
ports it found — or customize every option. *Use the defaults* saves
`agentlab.yaml` and boots; *Customize* opens the full form first.
`agentlab configure` is the way to change the lab later.

On a terminal, `up` ends with the two steps its summary used to only describe:
while the lab CA is untrusted it asks whether to trust it now (one sudo
prompt), and then whether to open the portal — so a first boot ends in
Backstage's sign-in page, with a green lock in any browser started after the
install (one that was already running caches the old verdict; restart it
once). `--trust`/`--open` (or
`--trust=false`/`--open=false`) pre-answer both for a scripted run, and off a
terminal nothing is asked at all.

Then point Claude Code at the platform (`.mcp.json` in this repo already does
that):

```bash
agentlab trust             # if you said no above: green locks everywhere (one sudo prompt)
export NODE_USE_SYSTEM_CA=1  # Node >= 22.15 (older Node: export NODE_EXTRA_CA_CERTS=~/.local/state/agentlab/labs/<lab>/certs/ca.crt)
claude mcp add --transport http muster https://muster.127.0.0.1.nip.io/mcp
# in Claude Code:  /mcp  ->  authenticate  ->  Dex login page  ->  done
```

The trust step is optional — see [TLS: one lab CA, trusted
explicitly](tls.md) for what it does, how to
revert it (`agentlab untrust`), and the untrusted fallback.

Off a terminal (CI, a coding agent, a script) nothing is asked, and a
missing `agentlab.yaml` is refused: write it first with `agentlab configure
--defaults`, which skips every question and writes the canonical lab:
the **agent platform on** (it is what the lab exists to test) behind the
agentgateway edge, Backstage on, three users, Dex on 32000.
`--platform=false` gives a bare kind+Dex OIDC sandbox;
`--backstage=false` skips the portal. On a plain terminal or screen reader,
`agentlab configure --accessible` runs the form as one prompt per question.

## `configure` discovers this machine — on every run

Before it asks anything (or, with `--defaults`, writes anything), `agentlab
configure` probes the machine and prints what it found, then applies it to the
configuration — a fresh one and an existing `agentlab.yaml` alike, so the file
follows the host instead of freezing the first run's view of it:

```
Discovering this machine:
  tools             docker 29.7.2 — embedded: kind v0.32.0 (gsoci.azurecr.io/giantswarm/kind-node:v1.36.1), helm v4.2.4, client-go v0.36.1
  cluster           kind "agentlab" exists — its port mappings are fixed at node creation (`agentlab down && agentlab up` to change them)
  Ollama            0.33.2 on :11434 — answers on 172.21.0.1 (the address pods dial): yes; 10 downloaded, 4 tool-calling
  Lemonade Server   11.9.0 on :13305 — answers on 172.21.0.1 (the address pods dial): yes; 4 downloaded, 3 tool-calling
  LM Studio         api v1 on :1234 — answers on 172.21.0.1 (the address pods dial): yes; 6 downloaded, 4 tool-calling
  KVM               /dev/kvm and /dev/vhost-vsock present — platform.vmManager on, images from /home/you/projects/giantswarm/vm-manager/images/build
  Anthropic key     $ANTHROPIC_API_KEY is set — the agents' default ModelConfig and Backstage's AI chat get the real key at deploy time
  GitHub token      githubToken.source op://lab/github-token/credential — agentlab reads it through op 2.41.1 and places it into the Secret agent-platform/agentlab-github-token when it lacks the token: the portal's skill discovery and agent-manager's skill resolution call GitHub authenticated (5000 requests an hour)
  Telemetry         enabled — anonymous usage data (commands, platform installs, the portal's use, one random ID per lab) goes to TelemetryDeck; the form, or `agentlab configure --telemetry=false`, disables it (docs/telemetry.md)

Applied to the configuration:
  platform.modelManager.backends: [ollama] -> [ollama, lemonade, lmstudio]
```

- **Tools**: `docker` is looked up and its version shown, next to what the
  binary carries — the embedded kind with its node image (the Kubernetes it
  boots), Helm and client-go, at the versions this build was made with. A
  missing `docker` **refuses `configure` right here** — before the first
  question, with why the lab needs it and where to get it — rather than
  minutes into `agentlab up`. Nothing else is looked up: there is nothing else
  to install.
- **Ports**: every host-side port is probed on 127.0.0.1 — the address all
  kind port mappings bind. While **no kind node of this configuration
  exists** (a fresh lab, or after `agentlab down`), an occupied port is moved
  to a nearby free one, with a message saying what moved where (443 falls
  back to 8443). A port another registered lab's `agentlab.yaml` records
  counts as occupied too, running or stopped, so two labs on one machine can
  always be up together. When the edge leaves 443, every public URL in these docs
  gains that port suffix (`https://portal.127.0.0.1.nip.io:8443`); the
  lab's edge Service serves that port in-cluster as well, so the ported URLs
  resolve from pods too and every proof still passes. Once the cluster exists
  its mappings are fixed at node creation, so the ports it publishes never
  count as occupied and a foreign listener on one of them is **reported**, not
  renumbered around (free it, or `agentlab down`, re-run `configure`,
  `agentlab up`). A port taken after `configure` ran is caught by
  `agentlab up` itself: before `kind create` it probes the same ports and
  refuses with one line per held port, naming the setting, the lab and the
  holding process's name and PID where this user can see it.
- **Domain and address**: every public hostname is `<service>.<platform.domain>`,
  and the edge is published on `platform.gatewayAddress` (127.0.0.1 when
  unset). While no kind node of this configuration exists, a domain another
  registered lab records moves: lab *n* takes its own loopback address and
  the domain that resolves to it, `127.0.0.<n>` and `lab<n>.127.0.0.<n>.nip.io`,
  with the edge on 443 there. The first lab serves
  `https://portal.127.0.0.1.nip.io`, a second one
  `https://portal.lab2.127.0.0.2.nip.io` — no port in any URL — its
  muster, GitHub App and OAuth callback URLs with it. Each lab is its own site
  in the browser: cookies, a trusted CA and its sign-ins never cross over.
  Linux routes all of 127.0.0.0/8 to loopback; where only 127.0.0.1 binds
  (macOS) the lab takes `lab<n>.<base>` alone and the edge a free port. The
  Dex issuer follows the domain, `https://dex.<domain>:<dexPort>/dex`,
  published on the lab's own address, each lab on its own port. An existing cluster keeps both (its CA, its port mapping and every
  rendered URL name them); a clash is reported with the way out (`agentlab
  down`, `configure`, `up`). A moved domain re-mints the lab CA, whose name
  constraints pin the domain ([TLS](tls.md)): `agentlab trust` again. A domain of your own certificate
  ([TLS](tls.md#bring-your-own-certificate)) is never moved.
- **Host model servers**: an Ollama on `:11434`, a Lemonade Server on
  `:13305` and an LM Studio on `:1234` (their default ports) are detected,
  each with what it reports itself as, whether it listens on the kind docker
  gateway (pods' path to the host — the bind-address fix is named when it does
  not) and its downloaded models, counting the tool-calling ones. What answers
  becomes `platform.modelManager.backends` (Ollama first) and turns managed
  models on; a server that vanished drops out and, with none left, managed
  models go off — see [Managed
  models](models.md#managed-models-model-manager--the-host-model-servers). A
  standalone `flm serve` (FastFlowLM's own server, default `:52625`) is
  reported but not wired: it has no management API and lists its catalog
  rather than what is downloaded — the lab drives FLM through Lemonade.

  Each server is recognised by the **shape of its answer**, never by a status
  code, and the report prints what it identified itself as. Ollama and
  Lemonade report a version; **LM Studio reports none anywhere**, so its line
  reads `api v1` — the API generation the lab requires (0.4.0 or newer). The
  status code carries no information here because LM Studio answers HTTP 200
  with an `{"error": …}` document for every path outside its own `/api/v1`,
  Ollama's `/api/version`, `/api/tags` and `/api/show` among them; a probe
  that trusted the code would find an Ollama on every LM Studio port.
- **KVM**: whether this machine has `/dev/kvm` and `/dev/vhost-vsock`, the
  devices the platform's VM provisioner (vm-manager, a pod of the node) needs.
  Without them `platform.vmManager.enabled` goes off; with them the key stays
  what the file says (`--vm-manager` turns it on) — see
  [vm-manager](vm-manager.md).
- **The Anthropic key**: the source `agentlab.yaml` records (`aiKey.source`,
  read through `op` or `sops`, which must then answer on PATH; see
  [Secret sources](secrets.md)), else whether
  `$ANTHROPIC_API_KEY` is exported, else the placeholder the agents' default
  ModelConfig gets at deploy time. See [Agents](agents.md#the-model).
- **The GitHub token**: the source `agentlab.yaml` records
  (`githubToken.source`, placed into the Secret
  `agent-platform/agentlab-github-token`, key `GITHUB_TOKEN`) or the skills
  GitHub App, since the portal's skill discovery and agent-manager's skill
  resolution otherwise share this machine's unauthenticated GitHub window (60
  requests an hour); without either, the line names the Secret the lab lacks.
  The lab never takes `$GITHUB_TOKEN` (only `self-update` reads it). See [Agents](agents.md#the-github-token).
- **Telemetry**: whether the lab sends anonymous usage data to TelemetryDeck
  (`telemetry` in `agentlab.yaml`, on by default), or that
  `AGENTLAB_TELEMETRY_OPTOUT` or `DO_NOT_TRACK` turns it off for every lab.
  The form's last question, or `--telemetry=false`, turns it off for the lab.
  See [Usage data](telemetry.md).

Pins override the discovery for that run: `--model-manager[=false]` decides
the flag regardless of what answers (off keeps the chart's default-on
model-manager out of the lab: the values state
`components.model-manager.enabled: false`), `--model-manager-backends ollama,lmstudio`
sets the list (and its order) outright; `--platform`, `--agents`,
`--observability` and `--backstage` toggle the components as before, with or
without `--defaults`. Nothing else in an existing file is touched — users,
extra models and the pinned chart ref stay as they are.

To exercise the identity itself:

```bash
agentlab test                    # asserts RBAC for every configured user
agentlab login dev@lab.local     # headless, instant
agentlab login --browser         # real Dex login page in the browser
agentlab login --audience agent-platform --audience kubernetes  # a token muster's agent-platform servers accept too
export KUBECONFIG=$PWD/kubeconfig.oidc
kubectl auth whoami
```

Tear down with `agentlab down`. It keeps the lab and its CA for the next
`up`. `agentlab down --purge` removes the lab for good, its CA included.
