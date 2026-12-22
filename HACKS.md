# Hack audit

Inventory of every hack/workaround in the lab's scripts, what it papers over,
and what happened to it. One commit per resolved item. Statuses:

> **2026-08-27, Go port:** the lab was rewritten as a single Go binary
> (`agentlab`) with form-driven configuration; scripts/ and manifests/ are gone.
> Every fix below carries over — the checksum stamping (H2/H3), the digest
> gate (H9), the exact-tag image check (H1), key permissions (H10, now 0600 at
> creation) and the post-render patches (U1-U3, now `agentlab post-render`) all
> live in `internal/lab/`. Two NEW items surfaced during the port: H11, H12.
>
> **2026-09-08, the agent-platform meta chart in the lab shape:** the lab
> installs `giantswarm/agent-platform` (bundled Flux engine on,
> self-management off) instead of the git-vendored agent-platform-standalone
> umbrella. `fluxUp`, the vendored chart (`.vendor/`), the post-renderer
> binary and its generated Helm plugin (`state/helm-plugins/`) are gone; the
> post-render patches (U2, U9, U13) are per-component `postRenderers` values
> the chart forwards to the component HelmReleases (`postrenderers.go`), the
> image preload resolves the component charts from the rendered
> OCIRepositories (`fluxreleases.go`), and mcp-prometheus is a lab-rendered
> HelmRelease through the same engine. H12, H13, U3 and U4 are retired with
> the mechanisms they patched.

- **FIXED** — replaced with a proper solution (commit referenced).
- **BLOCKED UPSTREAM** — cannot be fixed in this repo; the exact upstream
  change that unblocks it is named.
- **ACCEPTED** — deliberate lab trade-off, not worth "fixing"; reasoning given.

## Script hacks (fixable here)

### H15. Workspace proof cleanup revokes already-held provider grants: FIXED
The run records grants only when its sign-in requests new authorization,
one per person and provider. Cleanup releases those grants and preserves
grants the person already held for other consumers. The GitLab part's
Disconnect stage revokes the admin's grant of the lab's GitLab and grants
it again; a grant held before the part stays connected afterwards.
Regression tests cover held GitHub and GitLab grants, release of a newly
created grant and one person's grants of two providers.

### H14. Workspace proof probes assume every Session directory belongs to UID 1000: FIXED
Actor-owned directories can be private to UID 65532. The proofs read their
metadata as the workspace parent owner, then probe and empty only the
directories belonging to each recorded UID and GID. Empty directory entries
are removed as the parent owner. Probes remain PodSecurity restricted.

### H1. `backstage.sh`: image-presence check ignores the tag — FIXED
`docker exec … crictl images | grep -q giantswarm/backstage` matches *any*
backstage image. Bumping `IMAGE` to a new tag would silently keep running the
old one already loaded into the node.
**Fix:** exact `repo:tag` match against `crictl images -o json` repoTags.

### H2. `backstage.sh`: unconditional `rollout restart` + secret applied after the Deployment — FIXED
The `dex-ca` secret was created *after* `kubectl apply -f manifests/backstage.yaml`,
so on first boot the pod sat in ContainerCreating waiting for a volume that did
not exist yet; an unconditional `rollout restart` then bounced the (2.4 GB,
Rosetta-emulated) pod on *every* re-run to compensate for possible cert changes.
**Fix:** namespace + secret are applied before the Deployment, and a
`checksum/lab-inputs` annotation (sha256 over the manifest + `certs/ca.crt`)
is stamped into the pod template — same pattern `dex.yaml` already uses — so
the pod rolls exactly when the config or CA changes and no-op re-runs stay
no-ops. The blanket `rollout restart` is gone.

### H3. `up.sh` + `Makefile reload`: duplicated sed/checksum stamping — FIXED
The `sed "s/REPLACED_BY_UP_SH/$SUM/" manifests/dex.yaml | kubectl apply` logic
lived in two places (up.sh and the `reload` target) and would drift.
**Fix:** extracted `scripts/apply-dex.sh` (stamp + apply + rollout wait);
up.sh and `make reload` both call it. The checksum now also covers
`certs/tls.crt`, so a cert rotation rolls the pod too. Placeholder renamed to
`REPLACED_AT_APPLY` to match its new owner.

### H4. `up.sh`: dex-tls secret created after the Dex Deployment — FIXED
Same ordering smell as H2: on first boot the Dex pod waited on a secret that
was applied a step later.
**Fix:** namespace + dex-tls secret are applied before the Deployment.

### H5. `restart-apiserver.sh`: blind `sleep 5` between manifest removal and restore — FIXED, then superseded by H6
The static-pod bounce moved the manifest away, slept 5 seconds, and moved it
back. If the kubelet had not yet noticed the removal, the restore was a no-op
and the apiserver never restarted — a silent false success.
**Fix:** poll `crictl ps` inside the node until the kube-apiserver container
is actually gone before restoring the manifest, fail loudly on timeout, and
restore the manifest via an EXIT trap on every path so the cluster is never
left without an apiserver.

### H6. Is the apiserver bounce needed at all on Kubernetes 1.35? — FIXED (script deleted)
The whole reason for `restart-apiserver.sh` was the claim that the OIDC
authenticator gives up discovery after ~40 s and never retries. Verified
false on a cold boot (kind v0.31, Kubernetes 1.35, 2026-08-27): the apiserver
logs `oidc.go:433 … initializing plugin: … connection refused` every 10
seconds indefinitely, and the first admin token was accepted immediately once
Dex answered — zero bounces. The 40s/4-retries behavior belonged to older
Kubernetes.
**Fix:** `restart-apiserver.sh` deleted, the call removed from up.sh, the
`restart-apiserver` Make target removed, README gotcha rewritten. up.sh's
existing 60 s verification loop comfortably covers the ≤10 s window until the
authenticator's next retry tick.

### H7. `platform-up.sh`: MCPServer "Connected" wait loop cannot fail — FIXED
The `for … seq 1 40` loop printed nothing and fell through silently when the
MCPServer never reached `Connected`; the script then declared the platform up.
**Fix:** the loop now reports the last observed state and exits non-zero on
timeout, pointing at `make platform-logs`.

### H8. `platform-test.sh`: fixed temp paths under /tmp — FIXED
Response headers/bodies went to `/tmp/.mcp-h` / `/tmp/.mcp-b` — collision-prone
between concurrent runs and left behind afterwards.
**Fix:** `mktemp` + `trap … EXIT` cleanup.

### H9. `platform-up.sh`: mtime-based chart-dependency freshness check — FIXED
`[[ Chart.lock -nt charts ]]` plus a `touch charts` stamp. mtimes lie (git
checkout order, copies, clock skew) and the failure mode is a stale charts/
dir silently installed.
**Fix:** store the sha256 of Chart.lock in `charts/.lock-digest` after a
successful `helm dependency build` and rebuild whenever it differs.

### H10. `gen-certs.sh`: private keys chmod 644 — FIXED
`chmod 644 certs/*.key` made the CA and server keys world-readable. Nothing
needs that: the kind mount is read by root in the node container regardless,
and the secrets are created from file by the invoking user.
**Fix:** 600 on keys, 644 on certs; re-runs also tighten keys left
world-readable by older versions of the script.

### H11. Dex `storage: memory` rotates signing keys on every pod roll — FIXED
Latent in the shell lab and exposed by the Go port's user-editing flow: a
config change rolls the Dex pod by design (checksum annotation), and with
in-memory storage the new pod mints new signing keys — the apiserver then
rejects **every** token with `failed to verify id token signature` until its
JWKS cache refreshes (observed: minutes). The old verification never noticed
because `make reload` was only ever tested as a no-op; edit a user and reload,
and all logins broke.
**Fix:** Dex now uses its CRD-backed `kubernetes` storage (ServiceAccount +
ClusterRole for the `dex.coreos.com` API group). Keys persist across rolls, an
immediate post-reload login verifies, and the state still dies with the
cluster.

### H12. Chart vendored into `vendor/` collides with the Go toolchain — RETIRED
The agent-platform-standalone checkout lived in `vendor/`, which flips a Go
module into vendored-build mode: after the first `agentlab platform`, `go build`
failed with "inconsistent vendoring".
**Fix:** the chart was vendored into `.vendor/` instead. **Retired 2026-09-08:**
the lab installs the released agent-platform chart from the registry (or a
local chart directory, `platform.chartPath`); nothing is vendored, and
`agentlab platform` removes a leftover `.vendor/`.

### H13. `agentlab platform` failed on Helm 4 server-side-apply conflicts after a dev-image swap — RETIRED
The documented way back from a dev-image swap (`kubectl set image` /
`kubectl patch` on a platform Deployment, see the agentlab skill) was "re-run
`agentlab platform`, which reconciles every Deployment to the vendored chart".
Helm 4 applies server-side, so the swapped image field belongs to the
`kubectl` field manager afterwards and the upgrade died on the conflict
(`Apply failed with 1 conflict: conflict with "kubectl-set" ... image`); the
workaround was deleting the Deployment by hand and re-running.
**Fix:** the umbrella upgrade passed `--force-conflicts`: Helm took the
fields it renders back from any other manager, so a re-run really did
reconcile the lab to the chart. **Retired 2026-09-08:** the workloads are the
component HelmReleases' now (helm-controller applies them), and the dev-image
loop goes through the values — `platform.devImages` renders a kustomize image
override into the component's `postRenderers`, so the swap and its restore are
plain `helm upgrade`s with no second writer and no flag. A hand `kubectl patch`
lasts until helm-controller's next release of that component.

## Blocked upstream (documented, not fixable in this repo)

### U1. `muster-post-render.sh` patch: `allowPublicClientRegistration` edited into the rendered ConfigMap — FIXED upstream
The muster chart exposed the key in values.yaml, values.schema.json, README
and unit tests, but `templates/configmap.yaml` never rendered it, so the value
was silently dropped and Claude Code's DCR registration died with
"Registration requires authentication". Neither alternative gate can work for
a public loopback client (no token, random port, http/https stripped from
allowed schemes by mcp-oauth validation), so the key was edited into the
rendered ConfigMap by the post-renderer.
**Fixed:** muster 5.7.2 (giantswarm/muster#1118) renders the key; the chart
BOM carries it since the curation that pinned muster 5.7.2. The post-render
ConfigMap edit is deleted — the values entry alone is effective now.

### U2. hostNetwork + dnsPolicy + one replica + maxSurge 0 on the muster (and Backstage) Deployment
On a lab created with the localhost issuer, muster must resolve
`https://localhost:32000/dex` to the Dex NodePort from inside the pod (the
lab's one-issuer-URL trick), which needs hostNetwork (under the domain,
`platform.issuerOnDomain`, cluster DNS answers it, and hostNetwork remains for
muster's direct debug port); and
with hostNetwork a default rolling update deadlocks on a single node because
both pods want :8090. For the same reason the lab runs one replica: the
agent-platform chart's HA default of two muster replicas would leave the
second pod Pending on the single node and the HelmRelease never Ready. The muster chart (checked through 5.6.2) exposes no
`hostNetwork`, `dnsPolicy` or `strategy` values; the Backstage chart neither. The
option `platform.musterPodNetwork` drops the patch for muster: two replicas on
the pod network, the issuer bridged by the U13 sidecar.
Since 2026-09-08 the patch is a Kustomize strategic merge in
`components.muster.postRenderers` / `components.backstage.postRenderers`
(`postrenderers.go`), which the agent-platform chart forwards to the component
HelmRelease and the bundled helm-controller applies — no post-renderer binary.
**Unblocks:** giantswarm/muster — add deployment-level `hostNetwork`/
`dnsPolicy`/`strategy` values. Until then the patch is surgical so chart bumps
need no hand-copying.

### U3. `muster-post-render.sh` patch: umbrella HTTPRoute stripped + placeholder parentRefs — RETIRED
`agent-platform-standalone`'s `_helpers.tpl` hard-failed on empty
`ingress.parentRefs` in **all** modes — even `muster-direct`, where the lab
had no Gateway at all. The values carried a `no-gateway-in-this-lab`
placeholder to pass the guard and the rendered route was stripped.
**Retired:** the lab runs the chart-owned agentgateway edge
(`gatewayApi.gateway.create: true`), so the routes attach to a real Gateway and
nothing is stripped; the post-renderer that did it is gone (2026-09-08).

### U4. `platform-up.sh`: chart vendored from git at a pinned SHA — RETIRED
The umbrella chart had no OCI release: `charts/giantswarm/agent-platform-standalone`
did not exist in gsoci (verified 2026-08-27, `NAME_UNKNOWN`), so the lab
vendored it from git at a pinned SHA (`platform.apsRef`).
**Retired 2026-09-08:** the lab installs the released agent-platform meta
chart — `helm upgrade --install … oci://gsoci.azurecr.io/charts/giantswarm/agent-platform
--version <platform.chartVersion>` — or a local chart directory
(`platform.chartPath`) for unreleased changes; the standalone umbrella retires
with the one-chart delivery story.

### U5. `platform.go`: mcp-kubernetes must be `--wait`ed serially before muster installs — RETIRED (#34)
muster dials its MCPServers ~2s after starting; a failed first dial schedules
a retry "after 30s" but the orchestrator's backoff-expiry sweep only fires
~60s later ("Attempting to reconnect failed MCPServer … (backoff expired)" at
+60s, observed 2026-08-28 on muster 5.5.6). Overlapping the two helm installs
therefore *added* ~30s to boot: muster started before mcp-kubernetes was
ready and ate the fixed penalty. The workaround was ordering — a separate
mcp-kubernetes release `--wait`ed before the umbrella so muster's first dial
always succeeded.
**Retired:** since agent-platform-standalone#44 the umbrella bundles
mcp-kubernetes itself (`components.mcp-kubernetes`, on by default, registering
an MCPServer named `mcp-kubernetes`, no muster family), and the lab adopted it
(#34): the standalone release, its version pin and its values template are
gone. The two workloads now start concurrently inside
one release, so a muster pod that wins the race can still eat the reconnect
backoff before the MCPServer shows Connected — the boot's 120s Connected wait
absorbs it. The muster-side fix (sweep at the scheduled retry time) would
remove that residual delay.

### U6. `platform.go`: token-validation probe + one-shot muster bounce after install
A muster pod (5.5.6, mcp-oauth v1.3.1) can come up with a TLS trust pool that
is missing the `--extra-ca-file` CA: every `/mcp` bearer is then rejected with
`invalid_token` — the JWKS fetch AND the userinfo fallback both fail with
`x509: certificate signed by unknown authority` against Dex — while
everything the lab used to check looks healthy (rollout done, MCPServer
Connected, OIDC discovery succeeded, `/.well-known/oauth-authorization-server`
answers 200). Observed 2026-08-28; the same pod's OIDC *discovery* over the
same endpoint succeeded, so only some client constructions miss the CA.
Verified not to be config: the `dex-ca` secret matched `certs/ca.crt` and Dex
served the lab-CA-signed cert at the moment the pod failed x509. Not
deterministic — a pod restart with identical inputs validated fine, and a
forced degraded-start reproduction (valkey down at muster start) also
validated fine, so it is an in-process race in muster/mcp-oauth client
construction, not the degraded-recovery path per se.
**Workaround:** after the install, `up` now probes the real token path
(password grant -> Bearer on `/mcp`, `ensureMusterValidatesTokens`) and, on
rejection, replaces the muster pod once and re-probes.
**Unblocks:** giantswarm/muster — find the client construction that misses
`ExtraCAFile`/RootCAs (candidates: anything cloning `http.DefaultTransport`
before bootstrap swaps it, or an mcp-oauth client built without
`opts.RootCAs`) and thread the pool deterministically; then the probe can
stay but the bounce becomes dead code.

### U7. Backstage agent create flow: `agent-deployment` Template embedded as a copy — RETIRED
The GS Backstage build up to 0.244.x deployed an agent by scaffolding the
hidden catalog Template `template:default/agent-deployment` (a `kube:apply`
of manifests the portal composed itself); the image shipped no such entity,
so the lab embedded a verbatim copy of the upstream template into its
catalog ConfigMap (`internal/lab/templates/static/`, the `staticFile` template
func). Retired with the kagent API v2 portal (backstage 2.x): the wizard's
Deploy is agent-manager's `create_agent` through the muster plugin's backend
as the signed-in person — no scaffolder task, no `kube:apply`, no manifest
composed in the portal — and `agentlab backstage-test` drives exactly that
path (docs/backstage.md "The agent create flow"). The embedded copy, the
catalog location and the template func are deleted; the lab catalog carries
the users and groups only.

### U8. `golang-adk:0.9.12` not published to gsoci — agent pods ImagePullBackOff — RETIRED
kagent 0.x's controller composed the runtime image for `runtime: go` agents
from its own version tag (`IMAGE_REGISTRY`/golang-adk:`IMAGE_TAG`), which
Giant Swarm's retagging lagged for exactly that repo, leaving every created
agent in ImagePullBackOff; `healADKImages` (`internal/lab/adk.go`) pulled
the tag or stood in the newest published older release and side-loaded it.
Retired with kagent API v2: the platform `Harness` pins its runtime image by
digest (the connectivity chart's `kagent.harness.image`, moved with the line's
re-pins), the controller composes no image from its tag, and there is no
agent pod — agents run as Substrate actors from the Harness's image. The
heal and its file are deleted; the image reaches the node through the
preload (`preload.go`) like every other of the platform's.

### U9. `components.kagent.postRenderers` patch: fixed nodePort pinned onto the kagent-ui Service
The lab host-publishes the kagent UI through a kind port mapping, which needs
a *stable* node-side port. `ui.service.type: NodePort` is a chart value, but
the upstream kagent chart's `ui-service.yaml` template renders no `nodePort`
field (verified in kagent 0.9.12 via the vendored wrapper chart 0.1.37), so
Kubernetes assigns a random one — useless to kind's fixed `extraPortMappings`.
A Kustomize strategic-merge patch in `components.kagent.postRenderers`
(`postrenderers.go`, since 2026-09-08; `agentlab post-render` before) pins the
Service's `ui` port entry to `config.KagentUINodePort` (30880); the kind config
maps that onto `platform.agentsPort` (default 8081) on the host.
**Unblocks:** kagent-dev/kagent — render `ui.service.ports.nodePort` when set
(the standard chart idiom). The value then moves into
`agent-platform-values.yaml.tmpl` and the patch is deleted.

### U10. Lab-owned NodePort Service selecting the agentgateway data-plane pods
The agentgateway edge (the chart-owned Gateway under
`gatewayApi.gateway.create`) is host-published through a kind port mapping,
which needs a *stable* node-side port. The data-plane Deployment/Service are
created by the agentgateway controller reconciling the Gateway — they are not
part of the Helm release, so neither chart values nor `agentlab post-render`
can pin the controller-created Service's NodePort. The lab applies its own
Service (`gateway-nodeport.yaml.tmpl`, NodePort `config.GatewayNodePort`
30443) selecting the data-plane pods by the standard
`gateway.networking.k8s.io/gateway-name` label the controller stamps on them;
the kind config maps 30443 onto `platform.gatewayPort` (default 443).
**Fragile if:** the controller changes its generated pod labels.
**Unblocks:** an agentgateway/AgentgatewayParameters knob for the generated
Service's nodePort; then this Service is deleted and the kind mapping targets
the controller's own Service.

### U11. Agent CRD patched with `spec.iconUrl` — RETIRED
The kagent 0.x package pinned upstream 0.9.x CRDs whose v1alpha2 Agent spec
predated the A2A-card metadata fields; the Backstage create flow composed
`agent.iconUrl`, the 0.x agent chart rendered it into `Agent.spec.iconUrl`,
and server-side apply rejected the whole HelmRelease. `patchAgentCRDIconURL`
(`internal/lab/kagentcrd.go`) added the property to the installed CRD.
Retired with kagent API v2: no `agents.kagent.dev` is served any more, and
the Generic agent chart 1.x renders `agent.iconUrl` as the
`ui.giantswarm.io/icon-url` annotation on the `AgentTemplate` (which has no
icon field) — the Dev Portal reads the annotation, `agents-test` asserts it.
The patch and its file are deleted.

### U12. kube-prometheus-stack: `kyvernoPolicyExceptions.enabled: false` required on Kyverno-less clusters
The GS kube-prometheus-stack wrapper (22.0.0) renders a `kyverno.io/v2alpha1
PolicyException` for node-exporter's host access whenever node-exporter is
enabled. The template's API-version selection has a final fallback that
carries **no** `.Capabilities.APIVersions.Has` guard, so on a cluster without
Kyverno (this lab) the object renders anyway and the install fails on the
missing CRD. The lab needs node-exporter (node CPU/memory is half the point
of `platform.observability`), so the exceptions are switched off wholesale in
`kube-prometheus-stack-values.yaml.tmpl` — correct here regardless (no
Kyverno to except from), but the toggle exists only because of the missing
guard.
**Unblocks:** giantswarm/kube-prometheus-stack-app — guard the PolicyException
fallback with a Capabilities check like the sibling branches; then the value
can be dropped (it would render nothing here either way).

### U13. `postRenderers` patch: `dex-localhost` sidecar on the OAuth resource servers — ACCEPTED
Since 2026-09-03 the bundled mcp-kubernetes, the managers (model-manager,
agent-manager, vm-manager, cluster-manager) and the lab's mcp-prometheus validate
the user's forwarded Dex id_token themselves (mcp-oauth resource servers against
`global.identity`), so each of them does OIDC discovery and JWKS fetches against
the issuer URL — `https://localhost:<dexPort>/dex`, the one URL the browser, the
apiserver and every pod must share (H-issuer, above). muster and Backstage reach
it through hostNetwork (U1); these cannot: all listen on :8080 and would collide
on the single kind node. **Fix:** a `dex-localhost` sidecar (socat, from its gsoci mirror) that
listens on the pod's own loopback :<dexPort> (IPv6 wildcard, dual-stack; the
IPv4 wildcard in a pod without an IPv6 stack, on a host that boots with
`ipv6.disable=1`, where the IPv6 socket cannot be created) and
forwards to the Dex ClusterIP Service, so `localhost` resolves inside the pod
exactly as on the host; Dex's certificate carries `localhost`, TLS verification
against the lab CA holds. Since 2026-09-08 a Kustomize strategic-merge patch in
`components.<server>.postRenderers` (`postrenderers.go`; the post-renderer
binary before), and the same patch on the lab's own mcp-prometheus HelmRelease
(mcp-prometheus.yaml.tmpl). Since 2026-09-16 the targets are a rule over the
component charts' renders, not a list: every Deployment whose containers are
told the lab Dex's localhost address (`--dex-issuer-url=`, `DEX_ISSUER_URL`) gets
the sidecar (`dexLocalhostTargets`), so a component an overlay turns on
(cluster-manager) or one the chart turns on by default is covered without a
lab release — the list had left both crash-looping on the unreachable issuer
(agentlab#58). model-manager, on by default in the chart since agent-platform
4.24.0 with no backend, never gets that far in a lab without one: the roster
states `components.model-manager.enabled` from `platform.modelManager`, so
the toggle off is the component off. `agentlab platform-test`
reads the same rule off the live Deployments and asserts the sidecar, a clean
rollout with no restart and the MCPServer Connected. Since 2026-09-17 the rule
keys on the *names* the servers dial the issuer by (`--dex-issuer-url`,
`DEX_ISSUER_URL`, `OIDC_ISSUER_URL`), not on any value carrying the address:
a resource server that pins the lab Dex as the authorization server it names
in its RFC 9728 metadata (`OAUTH_AUTHORIZATION_SERVER`) never dials it and had
been flagged by platform-test as a server missing its sidecar (agentlab#210). Since
2026-12-04 the names include `OAUTH_DEX_ISSUER_URL`, the issuer variable of
mcp-oauth's `oauthconfig`, which mcp-kubernetes renders from
giantswarm/mcp-kubernetes#903 on.
The annotation `agentlab.giantswarm.io/dex-localhost: "true"|"false"` on the
Deployment or its pod template overrides the rule either way, and both
commands name the key each target was selected by (`docs/platform.md`).
The sidecar's securityContext meets PodSecurity `restricted`
(`allowPrivilegeEscalation: false`, `capabilities.drop: [ALL]`,
`seccompProfile: RuntimeDefault`), so a rollout of a server prints no
PodSecurity warning. Lab-only by construction: real installations have a routable issuer.
**Retired for new labs:** mcp-oauth (v1.15 on: agent-manager 3.5, vm-manager
0.27) lets the issuer's host resolve to RFC 1918 and RFC 4193 addresses for
its JWKS, never to loopback, so a manager behind the sidecar answers every
forwarded token with 401 (agentlab#1347). Every cluster `agentlab up` creates
puts the issuer under the domain (`platform.issuerOnDomain`,
`https://dex.<domain>:<dexPort>/dex`): pods reach it on the `dex-issuer`
Service through cluster DNS and no sidecar is patched. The sidecar remains
for a lab whose cluster was created with the localhost issuer, until `down` +
`up` (docs/identity.md).

### U14. `hostmodels.go`: the further host backends are wired as static ModelConfigs — FIXED upstream
`platform.modelManager.backends` lists every model server on the lab host
(`agentlab configure` fills it from what answers: an Ollama, a Lemonade
Server), but model-manager 0.16.0 fronts ONE backend per instance
(`backend: ollama|kserve|lemonade`). Timo's direction (agentlab#60,
2026-09-04) is one multi-backend model-manager, not one release per backend
(the draft that did that, #61, is closed). Until it lands, the lab installs
model-manager with the first backend and, for every further one, renders its
downloaded tool-calling models as lab-labeled ModelConfigs in exactly the
shape model-manager writes for that backend (`lemonade-<model>`: `OpenAI` on
`<endpoint>/api/v1`, placeholder key; `ollama-<model>`: the native keyless
provider), refreshed and pruned on every `agentlab platform` run and proven
by the agent turn `models-test` ends with. Nothing manages those models
(pull/delete stay CLI-on-host) and the portal's Models pages show the first
backend only.
**Fix:** model-manager 0.17.0 fronts several backends in one process
(`--backends`, `GET /api/v1/backends`, `backend` on every object and request,
one ModelConfig per (backend, model) carrying the
`model-manager.giantswarm.io/backend` label), the fleet's connectivity chart
3.7.0 and the umbrella (v0.35.15+) take `model-manager.backends`. The lab now
hands the whole list to `model-manager.backends` (a single entry renders the
`backend:` form), preflights every server, and `hostmodels.go` keeps only the
inventories (discovery summary, the delete check of `models-test`); the static
wiring, its pruning and its agent-turn proof are gone. `models-test --backend
lemonade` proves the second backend through model-manager instead. The
`agentlab.yaml` shape did not change.

### U15. Backstage app-config overlay restates `baseUrl`/`cors.origin` with `platform.gatewayPort` — ACCEPTED
The umbrella's Backstage app-config renders `app.baseUrl`, `backend.baseUrl`
and `backend.cors.origin` as `https://<hostname>` — no port, because
`components.backstage.hostname` is also the HTTPRoute hostname and cannot
carry one. With `platform.gatewayPort != 443` Backstage's OAuth `redirect_uri`
is port-free while the Dex client (`dex.yaml.tmpl`) registers the ported one,
and every login fails with "Unregistered redirect_uri". The lab's app-config
overlay (`backstage-catalog.yaml.tmpl`) restates the three URLs from
`.BackstageBaseURL`; at 443 the values are identical. In-cluster, the lab's
edge Service (`gateway-nodeport.yaml.tmpl`) serves that port as well, so the
ported URLs resolve from pods too (agentlab#67). Lab-only by construction: a
real installation runs its edge on 443, so the umbrella has no reason to
carry a ported public URL; the overlay is the lab's permanent answer, not an
interim.

### U16. Podman: the side-load is one save per image — OPEN, FIXABLE IN THE LAB
A multi-image `docker save -o <tar> a b c` under Podman's docker-compatible
CLI writes ONE image carrying every name as a tag unless
`--multi-image-archive` is passed, so a batched archive lands one image under
all the tags (the Flux controllers crashlooped running flux-cli). Under podman
(`runtime.go`) the lab therefore saves and imports one image at a time
(`kindLoadImages`); under docker the batch is saved per platform (U21). The
save is the lab's own `docker save` now (the import is the embedded kind's
`nodeutils.LoadImageArchive`), so the lab could pass podman's
`--multi-image-archive` itself and batch there too — not done for lack of a
podman host to verify the flag through the compatible CLI on.

### U17. Rootless Podman: the edge moves off 443 — NOT A BUG, A HOST LIMIT
Rootless Podman publishes ports from the invoking user's network namespace,
where the kernel refuses everything below
`net.ipv4.ip_unprivileged_port_start` (1024). A bind probe alone reads a free
443 as usable, because the lab's own process cannot bind it either way, so
`configure` asks the engine instead (`MinPublishablePort`, `runtime.go`) and
`ChooseFreePorts` moves the edge to 8443. Resolves for a user who runs Podman
as root or lowers the sysctl; nothing to fix in the lab.

### U18. `oauth-fixture.yaml.tmpl`: the sign-in fixture pins Dex as its authorization server — BLOCKED UPSTREAM
The fixture points muster at its own protected `/mcp`, whose RFC 9728 metadata
names muster's own OAuth 2.1 server. That server identifies muster-as-client by
Client ID Metadata Document, and mcp-oauth's SSRF guards refuse the metadata
URL — `muster.127.0.0.1.nip.io` resolves to the edge's cluster IP in-cluster
(the CoreDNS rewrite) and to loopback everywhere else (`client_id metadata URL
resolves to private/internal IP address … (SSRF protection)`); dynamic
registration is refused the same way for the proxy callback's redirect URI
(`hostname resolves to private IP address (DNS rebinding protection)`). muster
exposes none of mcp-oauth's knobs for a lab (`AllowPrivateIPClientMetadata`,
`DisableDNSValidation`, `AllowPrivateIPRedirectURIs`), so no sign-in could
complete against it and the fixture was a challenge generator only. **Fix in
the lab:** the CR pins the lab Dex through `spec.auth.authorizationServer`
(Dex's `authorizationEndpoint`/`tokenEndpoint`, `clientCredentialsSecretRef` →
the platform client's id/secret in the Secret `lab-oauth-fixture-client`,
`scopes` — a pinned server gets no default scope and Dex refuses a request
without `openid` — and as `issuer` muster's own public URL, so the grant's
token-store key stays apart from muster's own login issuer (Dex) and a
`core_auth_logout` clears it; a pin naming Dex's URL as the issuer works since
muster 5.12.1 (muster#1174, muster#1175: the grant key follows the pin and a
changed pin takes effect without a restart) but leaves the grant behind on
logout, which would make the next run's sign-in proof reconnect without a
challenge), and `dex.yaml.tmpl` lists
muster's proxy callback on that client. Dex matches redirect URIs exactly and
the token it issues carries the platform client's audience, which the endpoint
trusts, so `agentlab toolsets-test` completes the sign-in headlessly. Unblocks
when muster exposes `allowPrivateIPClientMetadata` for its OAuth server — then
the pin can go and the challenge chain becomes proxy start → muster
`/oauth/authorize` → Dex again.

### U19. `components.agent-platform-connectivity.postRenderers`: the kagent controller metrics Service selects the wrong instance label — FIXED upstream
The connectivity chart (up to 3.20.1) rendered a Service for the kagent
controller's metrics port and a ServiceMonitor on it, selecting the controller
pods with `app.kubernetes.io/instance: <its own release name>`. Under the
standalone umbrella every subchart shared one release name, so that matched;
under the meta chart kagent is its own release named `kagent`, the Service
selected no pod, and the lab Prometheus scraped nothing of kagent
(`platform-test` "Prometheus scrapes the platform itself" caught it on the
first meta-chart run). The lab carried a Kustomize strategic-merge patch on
the Service's selector in `components.agent-platform-connectivity.postRenderers`.
**Fixed:** agent-platform 3.20.2
([giantswarm/agent-platform#305](https://github.com/giantswarm/agent-platform/issues/305),
PR #308) — the Service selects kagent's own release name. The patch is
deleted; the lab renders no `postRenderers` for the connectivity component,
and the lab's Prometheus scrapes the kagent controller through the chart's
own Service.

### U20. `platform.go`: the `kagent` namespace is created before the chart — FIXED upstream
The kagent chart renders its workloads into `kagent.namespaceOverride`
(`kagent`), but its HelmRelease targets the release namespace like every
component, so helm-controller's `createNamespace` never creates `kagent`; the
one chart object that did — the connectivity chart's Namespace — sits in a
release that `dependsOn` kagent. A first install on a fresh cluster failed
every kagent attempt with `namespaces "kagent" not found` until the retries
were exhausted, and everything behind kagent waited (seen on the first
meta-chart run: 6 attempts, then Stalled). The lab created the namespace in
`platformUp` when agents are on, the way management clusters do in their
bases, and the connectivity release adopted it.
**Fixed:** agent-platform 3.20.2
([giantswarm/agent-platform#306](https://github.com/giantswarm/agent-platform/issues/306),
PR #308) — with the bundled engine and kagent on, a `pre-install,pre-upgrade`
hook Job (`<release>-kagent-namespace`, weight -8) creates the namespace when
it is missing (and waits out a `Terminating` one left by a previous
uninstall) ahead of the kagent HelmRelease; the connectivity release adopts
it on install and deletes it with the release. `ensureNamespace` for kagent
is deleted; a fresh `agentlab up` gets the namespace from the hook.

### U21. `preload.go`: the docker side-load is `docker save --platform` + kind's archive import — BLOCKED UPSTREAM
kind's `load docker-image` runs a plain `docker save` and pipes the archive
into the node's `ctr images import --all-platforms`. Under Docker's containerd
image store — the default on Docker Desktop and on new Docker 29 installs —
that archive carries a pulled image's whole multi-platform index while only
the host platform's blobs were ever pulled, and the import fails on the first
missing digest: `failed to load image: command "docker exec ... ctr
--namespace=k8s.io images import --all-platforms ..." failed with error: exit
status 1` / `content digest sha256:...: not found`, once per side-load lane,
every image degrading to the in-node pull the preload exists to avoid
([kubernetes-sigs/kind#3795](https://github.com/kubernetes-sigs/kind/issues/3795),
open since 2024-11; the maintainers point consumers to `docker save --platform
| kind load image-archive` and will not lock the platform inside `kind load`).
The lab does exactly that, with kind embedded (`kind.go`): the load path of
kind's `load docker-image` command is not used at all — `dockerLoadImages`
asks `docker image inspect` which platform the host holds each ref in, runs
one `docker save --platform <p>` per platform and streams its stdout into
the node's `ctr images import` — the command of `nodeutils.LoadImageArchive`,
the library call behind `kind load image-archive`, minus its `--digests`
(`loadNodeArchive`): that flag names every imported manifest a second time
`import-<date>@sha256:…`, which the CRI lists as `docker.io/library/import-…`,
a name containerd does not have, and a container resolved to it fails with
"failed to check if this is a checkpoint image". Streamed, not staged: `kind load docker-image` writes the
archive to the temp dir first, and the archive of everything a lab ran is
tens of GiB — on `/tmp`, a tmpfs on many Linux hosts, that is RAM for the
length of the import, and for good when the boot is interrupted (a 20 GiB
leftover was found filling a host's swap). Needs Docker 28 (API 1.48) for
`docker save --platform`; an older client/daemon gets one plain save of the
batch, which is right under the classic graph driver. Podman keeps its
one-save-per-image load (U16).
Unblocks when kind's `load docker-image` logic (the re-tag of an image ID the
node already has, the per-image save) survives the containerd image store and
is worth reusing over the plain archive import.

### U22. `substratepools.go`: Substrate's CA/JWT pool bootstrap is a Go port of `kubectl-ate` — FIXED upstream
The substrate chart (0.0.26) mounts four pool Secrets, a trust-anchor Secret
and an authentication ConfigMap it does not render, and upstream's install was
`helm install` → `kubectl-ate admin make-ca-pool` / `make-jwt-pool` plus a
shell step → a second `helm upgrade --wait`. While no chart shipped Substrate
the lab installed it itself ahead of the platform, with `substratepools.go`
copying the generate + serialise subset of substrate's `localca` and
`localjwtauthority` packages and `substrate.go` creating every bootstrap
object before one waited install (the POC channel's shape).
**Fixed upstream (agent-platform 4.0.x):** the meta chart ships Agent
Substrate as the `substrate-crds` and `substrate` components, and the
connectivity release's `pre-install,pre-upgrade` hook Job
`<release>-substrate-bootstrap` mints the same key material (openssl in an
init container, the pools' wire format, a pool that exists is never touched)
and publishes the trust anchors — the lab's port was that Job's prior art.
The lab installs nothing of Substrate anymore: `substrate.go` keeps the one
check the chart cannot make early — the apiserver serves
`certificates.k8s.io/v1beta1`, else `agentlab down && agentlab up` — and the
`platform.substrate` knob, the Go port, its tests and the Substrate values
template are gone (agentlab#138). The chart's `substrate` component adopts a
lab's earlier `substrate`/`substrate-crds` releases in `ate-system` by name
(`storageNamespace` = `targetNamespace`), so a lab that ran the POC channel
upgrades in place.

### U23. LM Studio has no delete over its API — `models-test` proves the refusal — BLOCKED UPSTREAM
LM Studio's own API (`/api/v1`, 0.4.0+) serves the library, the download that
backs a pull, and load/unload — but no delete. Removing a model is `lms rm`
on the host, a CLI no pod can run, so the `lmstudio` backend of model-manager
reports `delete: false` and the platform answers `501 unsupported`.
**Consequence in the lab:** `agentlab models-test --backend lmstudio` is the
one proof run that leaves something behind — the model it pulls stays
downloaded, and the run's last line says so with the `lms rm` command. Rather
than skip the step, the run asserts the refusal (a stronger check: the
platform must refuse rather than pretend, nothing may be removed by a refused
delete, and the ModelConfig must still come off through `POST
/models/unwire`), and it cross-checks the advertised `delete` capability
against what the server really offers in both directions. **Unblocked by** an
LM Studio release that exposes over its API what `lms rm` does; the lab side
is then one `deleteOverREST: true` in `internal/lab/backends.go` plus the
driver's capability flag.

### U24. LM Studio identity cannot be read from a status code — ACCEPTED
Every other host model server answers a version or health document, so the
discovery could ask "HTTP 200 with a `version` field?". LM Studio has no
version, health or system-info endpoint anywhere, **and it answers HTTP 200
with an `{"error": …}` body for every path outside its own `/api/v1`** —
Ollama's `/api/version`, `/api/tags` and `/api/show` among them (verified
against 0.4.20; paths under `/api/v1` do 404). A probe that trusted the
status code would therefore find an "Ollama" on every LM Studio port.
**Fix:** detection is a per-backend fingerprint over the response *body*
(`backendProbe` in `internal/lab/backends.go`) — LM Studio is recognised by
an `/api/v1/models` document carrying a `models` array whose entries are
keyed by `key`, which also distinguishes it from Lemonade serving the very
same path with a `data` envelope. The discovery prints `api v1` where the
others print a version. Not a workaround to remove: the body is the only
evidence such a server offers. The unit tests carry the 200-on-unknown-path
behaviour in the fake, so a future "simplification" back to a status check
fails them.

### U25. `helm.go`: a schema refusal is classified by re-validating, not by Helm's error type — BLOCKED UPSTREAM
A render the values fail is the one render failure that predicts the install
(`schemaRejection`; `fluxreleases.go` refuses the install on it), so the lab
must tell it from every other render error. Helm 4.2 does type the verdict —
`ValidateAgainstSingleSchema` returns `JSONSchemaValidationError` for a
validation verdict and a plain error for a schema that does not unmarshal or
compile — but `ValidateAgainstSchema` walks the dependency tree and flattens
every chart's verdict into one `errors.New(sb.String())`
(`pkg/chart/common/util/jsonschema.go`), and `ToRenderValuesWithSchemaValidation`
wraps that with `%w`: the type never reaches `Install.RunWithContext`'s
caller, so `errors.As` cannot find it. `schemaRejectionOf` therefore re-runs
the same coalesce (`CoalesceValues`) and asks each chart's schema down the
tree itself (`ValidateAgainstSingleSchema`), on the error path only and only
for a render error carrying Helm's schema headline (`values don't meet the
specifications of the schema(s)`) — a second coalesce and schema compile per
refused render, and a second fetch of a remote `$ref` where a schema has one.
Unblocks when `ValidateAgainstSchema` keeps the verdicts' type on the way out
(an `errors.Join` of the per-chart `JSONSchemaValidationError`s, or a typed
aggregate); the re-validation then becomes one `errors.As` on the render
error.

### U26. `postRenderers` patch: the klaus-gateway component's Slack Web API is the proof's fake — ACCEPTED
klaus-gateway is Slack-only since 2.0 (giantswarm/klaus-gateway#319) and no
workspace answers the lab, so the component's Slack adapter has nothing to
talk to, and its chart has no value for the Web API base the gateway reads
(`KLAUS_GATEWAY_SLACK_API_BASE`, `--slack-api-base`). **Fix:** a
strategic-merge patch in `components.klaus-gateway.postRenderers`
(`slackAPIPatch`, `postrenderers.go`) sets it to the selector-less Service
`agent-platform/agentlab-slack-api`, which `klaus-gateway-test` points at its
fake Slack Web API while it runs, and removes afterwards. The fake then runs
as a container on the `kind` network (the proof's own static binary,
`agentlab slack-fake`, in the lab's probe image) rather than on this host:
pods reach a container on the kind network directly, while a service on the
host is behind the host's firewall, which a default-deny one closes to
them. Outside a proof nothing answers there and nothing calls it: the
Events API adapter calls the Web API only for an event, and the proof is
the only sender. `klaus-gateway-test` asserts the patch on the live
Deployment and fetches the fake through the Service from a probe pod first.
Lab-only by construction.

### U27. `hostkernel.go`: the node's kubelet and systemd-sysctl would rewrite the host's kernel settings — BLOCKED UPSTREAM
The kind node is a privileged container, and under a rootful engine its root
is the host's root, so a kernel-global sysctl written in the node lands on
the host (giantswarm/agentlab#309). At every node start (`up` and every host
boot) kubelet's `setupKernelTunables` sets `vm.overcommit_memory=1`,
`vm.panic_on_oom=0`, `kernel.panic=10`, `kernel.panic_on_oops=1` and the
root key quotas, so a kernel oops reboots the workstation. The node's
systemd-sysctl applies the node image's Debian `/usr/lib/sysctl.d`, where
`kernel.core_pattern=core` switches off the host's systemd-coredump. kubelet
has no mode that leaves the host alone: `protectKernelDefaults` refuses to
start on any host whose values differ. **Fix:** the kind config mounts a
kubelet drop-in whose `ExecStartPre` bind-mounts a shadow file carrying
kubelet's value over each of its six `/proc/sys` keys inside the node, so
kubelet reads what it wants and writes nothing. It also mounts an empty
directory over `/usr/lib/sysctl.d`, which leaves systemd-sysctl only kind's
own `/etc/sysctl.d` (per-network-namespace `net.*` keys). Pods mount their
own `/proc` and see the host's values. `up` compares the host's values
before and after it creates the node and warns with the restore command.
On an existing node created without the mounts it says to recreate the node.
Unblocks when kind stops applying the image's sysctl.d
(kubernetes-sigs/kind, as with its `systemd-binfmt` mask) and kubelet gains a
mode that neither writes nor refuses. A rootless engine needs none of it, since
the kernel refuses kernel-global writes from a user namespace.

### U28. The BYO issuer: an `/etc/hosts` of its own for the apiserver, a CoreDNS rewrite for the pods — ACCEPTED
With an externally provisioned pair (`platform.tls`) the issuer is
`https://dex.<domain>:<dexPort>/dex` (giantswarm/agentlab#20), and the name
must reach Dex from the apiserver, which reads the issuer at boot and
resolves through the node's resolver, and from every pod. kind exposes no
`--add-host` for its node, and the kubelet copies the node's `/etc/hosts`
into a hostNetwork pod at its start, so an entry written into the node after
`kind create` misses the apiserver. **Fix:** `certs/apiserver-hosts`
(`dex.<domain>` on loopback, where the Dex NodePort answers) mounted over the
apiserver's `/etc/hosts` through the ClusterConfiguration's `extraVolumes`
— a container that mounts `/etc/hosts` gets no kubelet-made one — and, for
the pods, a CoreDNS `rewrite` of `dex.<domain>` to the `dex-issuer` ClusterIP
Service on the issuer's port, ahead of the wildcard to the edge. The pair
covers no in-cluster name, so the agentgateway JWKS sources dial the issuer's
host too, and the `dex-localhost` sidecar (U13) is not patched. Inherent to
one issuer URL on a single-node kind cluster; nothing upstream to wait for.

### U29. `.nancy-ignore`: etcd/v3 v3.6.8 and prometheus/prometheus v0.51.0 from certificate-transparency-go v1.4.0 — BLOCKED UPSTREAM
`go install github.com/giantswarm/agentlab@latest` refuses a module whose
go.mod carries a `replace` or `exclude` directive (giantswarm/agentlab#388;
`gomod_test.go` fails on either), and a plain `require` of a fixed etcd or
prometheus does not stick: neither module provides a package the build
imports, so `go mod tidy` prunes it again. certificate-transparency-go, which
sigstore-go compiles in, is the module that pulls both into the graph.
v1.4.0, its release after v1.3.3, is cut from a branch of v1.3.3 (two
intermediate-blocking commits), not from master: its go.mod still requires
etcd/v3 v3.6.8 and prometheus v0.51.0. Only master carries the Trillian
v1.8.0 / etcd v3.7 bump that drops both. **Fix:** go.mod requires the v1.4.0
tag, a reviewed release, rather than a master pseudo-version, and the
graph's etcd/v3 and prometheus findings sit in `.nancy-ignore`, each
time-boxed with an `until=` date. Unblocks when a certificate-transparency-go
release carries master's Trillian v1.8.0 bump: the `renovate-custom.json5`
rule proposes that tag, and the bump PR drops their ignores with this
entry.

### U30. `workspaces.go`: the lab applies Substrate's `CSIDriverConfig` itself — BLOCKED UPSTREAM
Agent Substrate registers the CSI driver that mounts a workspace's volume
into an actor through its `CSIDriverConfig` (the controller endpoint, the node socket
override, the mTLS settings), which the agent-platform chart renders from
its `workspaces.substrate.csiDriver` values — agent-platform 4.127.0 and
newer. Releases before take no `workspaces` block, and 4.125.0 to
4.127.0-rc.2 take the block and render nothing from it, so taking the key is
not registering the driver. **Fix:** `ensureWorkspacesCSIDriverConfig`
applies the lab's own `CSIDriverConfig` `nfs.csi.k8s.io` (labelled
`app.kubernetes.io/managed-by=agentlab`) after the platform install whenever
the component renders the install applies carry none
(`rendersWorkspacesCSIDriverConfig` reads them, the render that failed
counts as none); a Helm-managed object still live is an earlier chart's
that helm-controller's upgrade removes, waited out before the lab applies
its own (one that outlasts the wait stays the chart's), and one applied by
hand becomes the lab's. Before the install of a chart
whose render carries it, the lab's object is removed
(`removeLabWorkspacesCSIDriverConfig`: Helm adopts no object another
manager created). The values template renders the `workspaces:` block for
every chart that takes it (`chartCarriesWorkspaces`). Unblocks when the
oldest chart the lab supports renders the `CSIDriverConfig`: the
lab-applied object and this entry go.

### U31. `workspacegrant.go`: the lab signs the workspace grants and wires kagent's admission — BLOCKED UPSTREAM
A Session on a workspace volume is admitted by kagent's jwt Session
admission against the workspace-manager's key set, with a grant the manager
signs. The platform renders neither half: the manager's `grant.signingKey`
names a Secret nothing creates, so it serves no `authorize_workspace` and no
`/.well-known/jwks.json`, and kagent's `controller.session.admission.jwt` is
unset, so every Session that names a volume is refused. **Fix:** with the
workspaces and the agents on, the lab generates an EC P-256 key once
(`certs/workspace-grant/grant.pem`), places it as the Secret
`agent-platform/workspace-manager-grant` ahead of the install and names it in
`workspace-manager.grant.signingKey`. It points kagent's admission at the
manager's key set through its Service, with the manager's base URL as the
issuer and `kagent` as the audience, and adds the claude Harness the proof's
Session runs on (`kagent.harnesses`). `workspaces-test` signs its grants with
the same key in the manager's claims, so they verify through the key set the
manager publishes. Unblocks when the platform creates the signing key
([agent-platform#935](https://github.com/giantswarm/agent-platform/issues/935))
and wires kagent's admission to it
([agent-platform#890](https://github.com/giantswarm/agent-platform/issues/890)).
Then the values template drops the lab's key and admission, and the proof's
grant comes from `authorize_workspace` once the manager signs the identity
kagent admits
([workspace-manager#36](https://github.com/giantswarm/workspace-manager/issues/36)).
A claude Session works in its volume directory from kagent 1.9.0
([agent-platform#936](https://github.com/giantswarm/agent-platform/issues/936)).
On an older kagent line, the proof's Session on the volume reports its default
directory and fails.

### U33. `agent-platform-values.yaml.tmpl`: the lab lists tenants-test's namespaces in Substrate's credential policy — FIXED
With `platform.tenants` on, an agent in an organization namespace needed
Substrate's credential provider to read that namespace's Secrets (its model
key), and the chart's policy named the kagent namespace only; the lab's
values listed `tenants-test`'s two namespaces by hand. **Fix:** the tenants
mode is gone (giantswarm/agent-platform#1272); with
`agentPlatformOrganizations` the chart selects the organization namespaces
by label (`ownNamespaceSelector`, Substrate 1.12), the lab's list is dropped,
and `organizations-test` checks the provider's live grants.

### U32. `postRenderers` patch: the klaus-gateway component trusts the lab CA for muster — ACCEPTED
The component dials muster at its public URL (`obo.musterUrl`): every Slack
Session starts through agent-manager's MCP tools over muster, the workspace
listing and the OBO discovery go there too. Inside a pod that URL is the edge,
whose certificate the lab CA signs, and the chart has a CA value only for a
`grpcs://` A2A target, so the turn fails with `x509: certificate signed by
unknown authority`. **Fix:** a strategic-merge patch in
`components.klaus-gateway.postRenderers` (`labCAPatch`, `postrenderers.go`)
mounts the lab's trust bundle, Secret `agent-platform/dex-ca` (the one muster,
the portal and workspace-manager trust), read-only at
`/etc/klaus-gateway/lab-ca` and names it as `SSL_CERT_FILE`, the system roots
Go reads; the image's own roots stay, read from its certificate directory.
`klaus-gateway-test` asserts the patch on the live Deployment and names the
muster URL and the CA source in the in-cluster turn's error. Lab-only by
construction: an installation's edge serves a publicly trusted certificate.

### U35. `organizationstest_slack.go`: on macOS the Slack steps run the gateway's image on the kind network — ACCEPTED
`organizations-test`'s Slack steps run klaus-gateway as `klaus-gateway-test` does,
the image on the host's network. Docker Desktop leaves host networking off by
default, so the Mac has no route to the container's loopback ports and the
readiness probe times out with an empty log; a darwin build of the gateway
cannot verify the lab CA either: `SSL_CERT_FILE` is not read on macOS (a
module whose `go` directive is below 1.27), so it verifies against the system
trust store. (The system verifier's "not standards compliant" seen on
2026-10-19 was a leaf valid for 825 days and two hours, which `certs.go`
mints within the cap since 1936eeb.) The proofs whose gateway calls muster
refuse such a binary before they start unless the lab CA is in the system
trust store (`hostGatewayTrustProblem`). **Fix:**
on darwin, with the image, the container joins the `kind` network, its two
ports are published on 127.0.0.1, `--add-host` names the edge's and muster's
public hostnames as the node's address, the target and muster are the edge's
NodePort (`config.GatewayNodePort`) under those names (TLS verifies as on the
host), the fake Slack Web API is `host.docker.internal`, and the gateway's
kubeconfig names the API server as the control-plane node's port 6443 on that
network (U52). Linux keeps the host network. The bridged shape is
`organizations-test`'s only; `klaus-gateway-test` is unchanged.

### U52. `organizationstest_slack.go`: the Slack part's gateway reads the API server with the lab's admin kubeconfig — ACCEPTED
klaus-gateway names an organization's tenant by the label
`agent-platform.giantswarm.io/organization` on the organization's namespace,
which it lists and watches through the API server (`pkg/orgnamespaces`);
without a Kubernetes client it writes `namespace <namespace>`, and the
proof's S1, S2 and S4 fail. On an installation the gateway's ServiceAccount
gives it that access. **Fix:** the proof gives its gateway the lab's admin
kubeconfig in each shape, explicitly also to a binary (never the environment
agentlab runs in): as it is on the host, and with its server moved to the
control-plane node on the `kind` network (U35). Lab-only: the admin
kubeconfig is more than the ServiceAccount has; a narrower credential is not
worth a ServiceAccount and a token per run while the proof judges the
wording, not the gateway's RBAC.

### U36. `organizationstest_slack.go`: an allowed collaborator sends again after the replay note — BLOCKED UPSTREAM
After the thread's person allows a collaborator who may not use the thread's
agent, klaus-gateway 4.10.0-rc.1 replays the held message, the controller
refuses it, and the replay path answers with its generic "Your message could
not be picked up again. Send it again." (`postReplayFailureNote` knows only a
share refusal), not the note naming the agent's tenant. **Fix:** the proof
records the note and sends the collaborator's message again; that turn gets
the refusal, and the verdict says so. Unblocks when the gateway's replay note
uses its not-permitted note (giantswarm/klaus-gateway, `postReplayFailureNote`
in `pkg/channels/slack/slack.go`): the resend then goes.

### U37. `organizationstest_edge.go`: the member's UpdateAgent is tried again while it answers Internal — BLOCKED UPSTREAM
Right after the editor's `CreateAgent`, kagent 1.19.0's `UpdateAgent` reads
the Agent from the controller's cache, which has not seen the create's own
status write yet, and the API server's conflict comes back as `Internal`
(`kubecrud.Service.Update` maps every error but Invalid to Internal). **Fix:**
the kagent API surface tries the update again while it answers `Internal`, for up to 30 s
(`edgeUpdateConflictWait`); any other answer, or `Internal` after that, fails
the step. Unblocks when kagent's Update maps a conflict to `Aborted` or
retries it on a fresh read (giantswarm/kagent-upstream,
`go/core/internal/service/kubecrud`): the retry then goes.

### U42. `agent-platform-values.yaml.tmpl`: the operator's quota counts ServiceAccounts under `count/serviceaccounts` — BLOCKED UPSTREAM
agent-platform-operator's default `objectQuota` (v0.1.0-rc.5 through main)
carries the bare key `serviceaccounts`, which is no standard quota resource,
so the API server refuses the ResourceQuota
`agent-platform-organization-objects` (k8s `ValidateResourceQuotaResourceName`).
The operator writes the quota last and joins its error into `Ready`: no
organization becomes Ready, and `up` fails at the default organization.
**Fix:** with `platform.organizations` the lab's values set
`agent-platform-operator.objectQuota` to `serviceaccounts: null` and
`count/serviceaccounts: "100"`; `organizations-test`'s quota check reads the
`count/` key. Unblocks when the operator's default counts
`count/serviceaccounts` and the chart pins that release: the override then
goes.

### U43. `agent-platform-values.yaml.tmpl`: muster accepts the klaus-gateway component's CIMD client on a private address — BLOCKED UPSTREAM
The component signs people in to muster as a public client whose `client_id`
is its Client ID Metadata Document on `agentgateway.<domain>` and whose
redirect URI is on the same host. In-cluster that hostname resolves to the
edge's cluster IP (the CoreDNS rewrite), and muster's SSRF guards refuse a
CIMD URL and a redirect URI that resolve to a private address (`client_id
metadata URL resolves to private/internal IP address`, `redirect_uri:
hostname resolves to private IP address`). **Fix in the lab:** with
`platform.klausGateway` on, muster's values list that one hostname in
`oauth.server.allowPrivateIPClientMetadataHosts` (muster 5.35.0 and later; the
CIMD fetch verifies the edge with the lab CA of `extraCaFile`) and set
`oauth.server.allowPrivateIPRedirectURIs: true`, which muster has only as a
switch for every host. Both are muster's own settings for an installation
whose hostnames resolve to an internal load balancer. The host-scoped list is
the end state; the global redirect switch is what stays a hack: every
client's redirect URI loses the DNS-rebinding guard in the lab. The switch
also lets muster register itself with its own authorization server for an
organization namespace's MCPServer, whose callback is on muster's own host:
`organizations-test --part credentials` skips its tenant sign-in without it.
**Unblocked by** a host-scoped redirect allowance, `AllowPrivateIPRedirectURIHosts` in
mcp-oauth (giantswarm/mcp-oauth#669) exposed as
`oauth.server.allowPrivateIPRedirectURIHosts` in muster
(giantswarm/muster#1787); the lab then lists `agentgateway.<domain>` and
muster's own host there and drops `allowPrivateIPRedirectURIs`, and the
credentials part reads that list instead of the switch. `klaus-gateway-test --part refresh` completes a real sign-in through
them. The OAuth fixture's pin (U18) is unchanged: muster's own CIMD host is not
listed.

### U44. `postRenderers` patch: the data plane reaches the kagent controller under plain NetworkPolicy — BLOCKED UPSTREAM
With `platform.networkPolicy` the lab runs the connectivity chart's
kubernetes-flavour policies. The data plane's egress policy
(`templates/agentgateway/networkpolicy-dataplane-kubernetes.yaml`) declares
muster, mcp-kubernetes, the agentgateway controller and Dex, but not the kagent
controller on 8083, the backend of the chart's controller route; the cilium
flavour declares it (`templates/kagent/netpol.yaml`,
`<release>-dataplane-to-kagent`). Without it every call on the route times out
at the edge (`upstream call failed: Connect: deadline has elapsed`;
`platform-test`'s controller identity stage, muster's `kagent` MCPServer
answering its initialize with 503). **Fix in the lab:** patch 10 of
`postrenderers.go` appends that egress rule to the chart's data-plane policy
(JSON 6902), next to the lab's own peer, the Prometheus behind the lab's
observability route. **Unblocked by** the kubernetes flavour of the data-plane
policy declaring the kagent controller in giantswarm/agent-platform; the
kagent rule then goes from patch 10.

### U45. `postRenderers` patch: the kagent controller's egress is not isolated by the workspaces' policy — BLOCKED UPSTREAM
With `platform.networkPolicy` and the workspaces on, the connectivity chart's
kubernetes flavour renders `<release>-kagent-controller-to-workspace-manager`
(`templates/workspace-manager/netpol.yaml`), an Egress NetworkPolicy on the
kagent controller that names the workspace-manager only. In the cilium flavour
it is additive to the controller's own egress policy
(`<release>-kagent-controller-egress`); the kubernetes flavour has no such
policy, and a plain Egress policy isolates the pod: the controller loses DNS,
its Postgres, the apiserver and Substrate (`lookup kagent-pg-rw.kagent …: i/o
timeout`, every agent `RuntimePreparationFailed`). **Fix in the lab:** patch 10
of `postrenderers.go` deletes that one policy (`$patch: delete`), so the
controller's egress stays undeclared in that flavour, as it is without the
workspaces. **Unblocked by** the kubernetes flavour rendering the controller's
full egress, or no isolating policy, in giantswarm/agent-platform; the
deletion then goes from patch 10.

### U48. `organizationstest_credentials.go`: the other organization admin's own credential operation is a SKIP before agent-manager 2.24.0-rc.2 — FIXED upstream
agent-manager before 2.24.0-rc.2 answers `set_organization_model` for an
organization admin outside `platform-admins` with `forbidden: credential
state cannot be verified`: it GETs the credential Secret as the caller, and
`agent-platform:admin` may write Secrets but never read them. It refuses a
viewer the same way, before the write's authorization. **Fix in the lab:**
below `credentialsWriteOnlyFloor` (2.24.0-rc.2), `ownCredentialRefused` turns
that one refusal of the other admin into a `SKIP` naming the fix
(`otherBlocked` skips the cancel), and `viewerRefusalVerdict` does the same
for the viewer; at or above the floor the same refusal fails. **Fixed by**
giantswarm/agent-manager#360 (closing #359), in 2.24.0-rc.2: once the lab's
agent-manager floor reaches 2.24.0, `ownCredentialRefused`, `otherBlocked`
and the viewer's skip go.

### U49. `vmmanagerguestimage.go`: the vm-manager release's timeout is sized for its guest image download — BLOCKED UPSTREAM
vm-manager's pod downloads its guest image (1,677 MiB for 0.24.10) in its
`guest-image` init container, with its own registry client, before the pod is
Ready. The meta chart's `components.vm-manager` sets no `timeout`, so
helm-controller's 5m default bounds a fresh install. On a 2 MB/s uplink the
install timed out, install remediation uninstalled the release and its state
claim, and `vm-manager image pull` started from an empty directory again: two
failed installs in a row, until the lab's 15-minute wait gave up with
`resource HelmRelease/agent-platform/vm-manager not ready`. **Fix in the
lab:** `agentlab platform` sizes the artifact off the vm-manager render and
the registry's manifest and renders `components.vm-manager.timeout` as 5m
plus the download at 1 MiB/s (`33m` for 0.24.10). It extends its own install
wait by as much and, unless the running pod already holds the image, samples
the link and refuses one too slow for that bound before the install.
**Unblocked by**
[giantswarm/vm-manager#240](https://github.com/giantswarm/vm-manager/issues/240):
a resumable pull and a pod whose readiness does not wait for the download, or
a meta chart default timeout that fits it. The rendered timeout and the link
sample then go; the sizing note may stay.

### U50. `reports.go`: Helm reads a Kyverno policy's readiness from its Ready condition — BLOCKED UPSTREAM
kstatus cannot read a Kyverno policy's readiness: Kyverno writes no
`status.observedGeneration`, and a policy it has not reconciled yet carries
no condition, which kstatus reads as Current
(`fluxcd/cli-utils` `status.Compute`); Kyverno's first status write is then
`Ready=False` "Not Ready", until its resource webhook carries the policy
([helm/helm#32066](https://github.com/helm/helm/issues/32066) is the same
early Current for other custom resources). Read by kstatus, a fresh
install's policies were all Current before Kyverno had judged one, and Helm's
kstatus waiter (`helm.sh/helm/v4` `pkg/kube/statuswait.go`, v4.2.4 and main),
which ends its wait on that reading but still judges the statuses its watch
delivers after it, failed a fresh `agentlab up` seconds into the 5m install
timeout: `INSTALL FAILED: resource
ClusterPolicy//disallow-capabilities-strict not ready. status: InProgress,
message: Not Ready`. **Fix in the lab:** the kyverno-policies release
installs and upgrades with Helm's kstatus wait and a status reader of the
lab's for Kyverno's ClusterPolicy and Policy (`kyvernoPolicyStatusReader`,
passed with `kube.WithKStatusReaders`): Current once the policy's `Ready`
condition is True, InProgress before Kyverno wrote one and while it is
False, never Failed. The wait so ends only past Kyverno's "Not Ready", and
whatever the watch delivers after it reads Ready as well. `waitPoliciesReady`
reads the same condition: after an install it finds every policy Ready at
once; on an unchanged release, which Helm leaves alone, it is the wait.
**Unblocked by** kstatus reading a custom resource that carries no condition
yet as not Current (helm/helm#32066): the reader goes then, and
`TestKyvernoPolicyStatusReaderGoesFirst` fails to say so. Helm's waiter
judging what its watch delivers after it ended the wait stays a Helm defect
for kinds without such a reader; its fix is queued for upstream Helm, and the
lab does not depend on it.

### U38. `postRenderers` patch: agentgateway binds IPv4 — BLOCKED UPSTREAM
agentgateway binds its readiness (15021) and stats (15020) servers and its
listeners on the IPv6 wildcard unless IPv6 is switched off
(giantswarm/agentgateway-upstream v2.1.2, the 2.1.2 image's `git_revision`
39023841: `crates/agentgateway/src/config.rs:52-68` — `IPV6_ENABLED` or
`config.enableIpv6`, default true, picks `bind_wildcard`;
`config.rs:363-369` the readiness default; `READINESS_ADDR`/`readinessAddr`
would move only that one server). On a host that boots with
`ipv6.disable=1` no pod has an IPv6 stack, so the edge's data plane (and
Substrate's atenet router and egress, agentgateway 2.2.1+) crash-loop on
`readiness server starts — Address family not supported by protocol (os
error 97)`. agentgateway does check for a disabled IPv6, but only lo's
`/proc/sys/net/ipv6/conf/lo/disable_ipv6` (`lib.rs:981-991`), only for the
localhost addresses, and treats the file being absent — exactly the
`ipv6.disable=1` case — as IPv6 on. **Fix:** patch 9 of `postrenderers.go`:
`rawConfig.config.enableIpv6: false` on every AgentgatewayParameters the
component charts render (the edge's, the models Gateway's) and
`IPV6_ENABLED=false` on every container that runs the data-plane image,
selected off the renders (`agentgatewayIPv4Targets`). On every host: the
kind cluster is IPv4 single-stack, so nothing reaches the data plane over
IPv6 anyway. Unblocks when agentgateway falls back to the IPv4 wildcard on a
host without IPv6 (an absent `/proc/net/if_inet6`, or `EAFNOSUPPORT` from
the IPv6 socket) — then the patch goes.

### U39. `agent-platform-values.yaml.tmpl`: the lab renders agent-manager's range beside the marked default model — FIXED upstream
From agent-platform 4.175.0-rc.7 the chart takes a `kagent.modelConfigs`
entry marked `default: true`, and the proofs ask agent-manager for it:
`list_model_configs` reports the namespace's default from agent-manager 2.19
on. The chart's own range was `components.agent-manager.versionRange:
">=2.16.0 <2.19.0"`, which installs a 2.18 that reports no default, so the
lab's values set `">=2.19.0-rc.2 <3.0.0-0"` beside the marked entry.
**Fixed:** agent-platform 4.175.0-rc.15 (giantswarm/agent-platform#1288)
moves the range to `>=2.19.0 <3.0.0`. The lab's default model floor
(`config.DefaultModelChart`) moves to that release, `DefaultChartVersion` to
4.175.0-rc.16, and the range override is deleted: below the floor the lab
renders `kagent.providers` and the kagent chart's `default-model-config`.

## Accepted lab trade-offs (not hacks to fix)

- **No HSTS from the portal** — Backstage's helmet sends
  `Strict-Transport-Security: max-age=15552000; includeSubDomains` and has no
  setting for it; a browser that trusted one lab CA then refuses the hostname
  for 180 days with no way past the warning once the CA changes (a recreated
  lab, another domain's re-mint). The lab's edge drops the header on the
  connectivity chart's `backstage` route (postrenderers.go, patch 8);
  `backstage-test` asserts it is gone. A machine-local CA has nothing HSTS
  protects.
- **Checksum stamping via the `REPLACED_AT_APPLY` placeholder** — the standard
  Helm `checksum/config` pattern, done with sed because there is no templating
  engine here. Deduplicated into one script (H3), otherwise kept.
- **Password grant + static secrets in git** (`kubernetes-lab-secret`, bcrypt
  of "password", the Backstage session key) — the lab's identity is
  self-contained and throwaway by design; nothing here guards anything real.
- **`skipTLSVerify: true`** for the Backstage→apiserver hop — the alternative
  is minting the kind CA into the Backstage trust store; zero value in a lab.
- **`test-backstage.sh` regex-parsing `decodeURIComponent('…')` out of the
  login response** — it drives a browser postMessage flow headlessly; there is
  no API that returns this payload cleanly. Inherent to the test's job.
- **`vendor/agent-platform-standalone/hack/curate.sh`** — upstream's file,
  vendored and gitignored; out of scope here.
- **`login-browser.py` fixed callback port 5555** — must be pre-registered in
  Dex's `redirectURIs`; a random port would break the static client. By design.
- **The Cilium policy CRDs served without Cilium** (`cilium.io/v2`,
  `internal/lab/templates/cilium-crds.yaml`, applied by `up` next to the
  Gateway API CRDs; `providedapis.go`) — every Giant Swarm cluster runs
  Cilium, so component charts render `CiliumNetworkPolicy` objects
  unconditionally (gpu-operator-app) and their HelmReleases fail in kind
  without the API. The alternative, a Cilium in kind, would replace kindnet
  for the sake of policies the lab never tests; the CRDs alone let the charts
  install and validate their policies against the real schema, and enforce
  nothing. Named as a lab-only difference in docs/platform.md.
- **connector-manager's own NetworkPolicy off** (`connector-manager.networkPolicy.enabled: false`
  in `internal/lab/templates/agent-platform-values.yaml.tmpl`, also with
  `platform.networkPolicy`) — its MCP port admits muster's pods by label,
  but the lab's muster runs hostNetwork unless `platform.musterPodNetwork`,
  so muster's calls time out; and its egress is TCP 443 and 6443 only, so the
  token check cannot reach the lab Dex on its own port. An installation's
  muster is on the pod network and its issuer on 443.
- **Flux's Kustomization CRD served without kustomize-controller**
  (`kustomize.toolkit.fluxcd.io/v1`,
  `internal/lab/templates/flux-kustomization-crd.yaml`, verbatim from the
  Flux release the chart's flux-engine pins, applied by `up` with the other
  provided APIs; `providedapis.go`) — model-manager and the agent-platform
  operator read a Kustomization's inventory, so the proofs of those paths
  need the API; running kustomize-controller would add a controller nothing
  in the lab applies from git with. The proofs apply their Kustomizations
  suspended and write the inventory themselves. A Kyverno that started
  before a provided CRD existed is restarted once (`admission.go`,
  `reloadKyvernoForProvidedAPIs`): Kyverno resolves a policy's kinds when it
  loads it and otherwise admits every Kustomization. Named as a lab-only
  difference in docs/platform.md.
- **The fleet's `flux-multi-tenancy` policy and Pod policies on the fleet's
  Kyverno charts, the platform namespace exempt in code, the Pod policies in
  Audit** (`internal/lab/admission.go`,
  `templates/flux-multi-tenancy.yaml` byte-identical to
  management-cluster-bases, `templates/kyverno-values.yaml`,
  `templates/org-fixture.yaml`, `internal/lab/reports.go`) — the lab
  installs what security-bundle installs, `kyverno-crds` 1.17.0, the kyverno
  app 0.24.2 (the upstream chart 3.7.2 = v1.17.2 and policy-reporter) and
  `kyverno-policies` 0.27.1 from `gsoci.azurecr.io/charts/giantswarm`, with
  values that turn off what a one-node kind cluster has no API or use for
  (CiliumNetworkPolicy, VerticalPodAutoscalers, PodLogs, ServiceMonitors,
  HPA, PodDisruptionBudgets, the app's own policies and PolicyExceptions, the
  background and cleanup controllers); the admission and reports
  controllers run as on an installation, so PolicyReports list the fleet's
  verdicts. The Pod policies keep the chart's Audit where security-bundle
  sets Enforce: the platform installs without its PolicyExceptions
  (`kyvernoPolicies.enabled: false`), and an enforced standard would refuse
  Pods an installation's exceptions admit. The lab's copy of
  `flux-multi-tenancy` also leaves out, at apply time, the Flux kinds the
  lab does not serve (Alert, Receiver, ImagePolicy; Kustomization is served,
  previous entry) and the
  rules left matching nothing: for a kind no API serves, Kyverno refetches
  its whole discovery about once a second, which slowed every policy
  validation past the webhook's deadline. Unblocks: serving every Flux kind
  the policy names in the lab.
  policy-reporter is a dependency without a condition, so its one
  Deployment runs too. The exemption of `agent-platform` is the lab's one deviation
  from the policy text: on an installation the platform's child HelmReleases
  live in the exempt `flux-giantswarm`, in the lab shape in the platform
  namespace, and rewriting the fleet's YAML by hand would hide that the file
  is the fleet's — so the namespace is appended to every rule's exclude list
  at apply time and the embedded file stays refreshable from the source.
  Named in docs/platform.md "Lab-specific deviations".
- **The OAuth sign-in fixture aggregates muster itself** (`lab-oauth-fixture`
  → muster's own protected `/mcp`, `internal/lab/oauthfixture.go`) — the one
  way to get a downstream that stays `Auth Required` behind an authorization
  server that accepts muster's CIMD client id without adding a workload (Dex
  knows only static clients). Costs: `Failed` for about a minute after a muster
  restart (self-dial before the listener is up; `agentlab platform` waits it
  out), and a completed sign-in connects muster to itself. Both accepted; see
  docs/platform.md "Signing in to a downstream server".
- **A twice-replaced, once-trusted CA lingers only until the next trust op** —
  a `platform.domain` change stashes the outgoing CA under `certs/replaced/`,
  and both `agentlab trust` and `untrust` sweep every stashed CA out of the
  trust stores before doing their own work. The stash (not the store) is the
  source of truth for what to remove, because the stores index roots by
  name+serial and the serial dies with the overwritten `ca.crt` otherwise.

## Full-stack verification (2026-08-27, shell lab)

With every fix above in place, one full cycle on a cold cluster:

| Step | Result |
|---|---|
| `make up` (fresh kind cluster, **no apiserver bounce**) | issuer up, apiserver accepts Dex tokens |
| `make test` | 10/10 RBAC assertions pass for admin/dev/viewer |
| `make platform` | deps rebuilt via digest gate, MCPServer `Connected`, muster live on :8090 |
| `make platform-test` | Dex → muster → mcp-kubernetes → apiserver chain passes |
| `make backstage` | image loaded once (exact-tag check), pod up |
| `make backstage-test` | all three users sign in, reach muster, see workflows/tools |
| `make backstage` re-run | no image reload, same pod, same revision (checksum no-op) |
| `make reload` | no-op apply, Dex stays at revision 1 |
| `make down` | cluster deleted, no leftovers |

## Full-stack verification (2026-08-27, Go binary)

The same cycle through `agentlab`, on a cold cluster, defaults from
`agentlab configure --defaults`:

| Step | Result |
|---|---|
| `agentlab configure --defaults` / `--platform --backstage` | agentlab.yaml written, bcrypt hashes cached |
| `agentlab up` (fresh kind cluster) | issuer up, apiserver accepts Dex tokens |
| `agentlab test` | 10/10 RBAC assertions pass for admin/dev/viewer |
| `agentlab login dev@lab.local` | kubeconfig.oidc works, `kubectl auth whoami` = `oidc:dev@lab.local` |
| `agentlab platform` | deps built via digest gate, MCPServer `Connected`, muster live on :8090 |
| `agentlab platform-test` | Dex → muster → mcp-kubernetes → apiserver chain passes |
| `agentlab backstage` | image loaded once (exact-tag check), pod up |
| `agentlab backstage-test` | all three users sign in, reach muster, see workflows + 29 core tools |
| `agentlab backstage` re-run | no image reload, same pod (checksum no-op) |
| `agentlab reload` (unchanged config) | no-op apply, single ReplicaSet |
| `agentlab up` re-run (components enabled) | idempotent: cluster reused, secrets kept, post-render patches survive the helm upgrade |
| edit a user in agentlab.yaml + `agentlab reload` | pod rolls (checksum), **immediate** login as the new user succeeds (H11) |
| custom config (`agentlab2`, Dex :31000, run from an empty dir) | second cluster up alongside the first, 10/10 RBAC, clean `down` |
| `agentlab down` | cluster deleted, no leftovers |

Form coverage: `go test ./...` drives the real huh form with scripted
keystrokes (accept defaults, edit fields, toggle components) and unit-tests
the post-renderer against a synthetic Helm release.

### U34. `exec.go`: the lab's containers run with SELinux separation off — ACCEPTED
On an SELinux-enforcing host (Fedora) under a rootful engine (Podman through
`sudo`), a container's process may not read or execute a bind-mounted file
labelled `user_home_t`, and every lab container bind-mounts one: the fakes
(the skill host, the fake Slack Web API, the mockllm) run agentlab's own binary
from the user's home, klaus-gateway mounts a run directory and the lab CA.
The container exits at once and the step that started it stops with no
log. **Fix:** `dockerRun` passes `--security-opt label=disable` to every
`docker run`. Relabelling (`:z`) would change the user's own files and is
undone by the next `self-update`; the lab's containers are throwaway
processes of the user's own binary and images, so the separation guards
nothing the user does not already own.

### U51. `nodepids.go`: the kind node's pids limit is lifted after it is created — ACCEPTED
Podman creates every container at its compiled-in `pids_limit` of 2048
unless `containers.conf` sets another, and kind passes no `--pids-limit`.
kind leaves that default to the user on purpose (kubernetes-sigs/kind#2830,
#2896: set `pids_limit` in `containers.conf`). A full lab runs about 2000
processes on the node, so the llm-d CPU runtime's OpenBLAS threads fail with
`pthread_create ... Resource temporarily unavailable` and `docker exec` into
the node fails with `errno=11` (giantswarm/agentlab#1336). **Fix:** every
`up` reads each node's `HostConfig.PidsLimit` and runs
`docker update --pids-limit=-1` on a node that has one, the same as Docker's
own default. The engine keeps the update in the container's configuration,
so it holds across node restarts. Asking for a `containers.conf` edit would
add a per-machine setup step and change every other container on the
machine. `agentlab status` shows each node's `pids.current/pids.max`. On
Docker the nodes have no limit and nothing changes.

### U53. `agent-platform-values.yaml.tmpl`: muster may call the organizations proof's MCP server fixtures at addresses in the cluster — ACCEPTED
From muster 5.68.0-rc.1 (giantswarm/muster#1996; agent-platform 4.190.0-rc.2
on) every call to an organization's `MCPServer`, its first 401 probe
included, and to the authorization server behind it (its metadata,
registration and token endpoints) goes through a guarded outbound transport
that refuses an address in the cluster and plain http unless the platform
lists the host in `muster.outbound.privateHosts`. Two fixtures of
`organizations-test` are such servers, so muster would never connect to them:
- `--part public` serves its MCP server fixture (the fake pro, anonymous, in
  a container on the `kind` network) to an organization's namespaces at the
  Service `agentlab-public-mcp` of the platform namespace, plain http;
- `--part credentials` applies a tenant sign-in fixture in the organization
  namespace that is muster itself: it points at muster's own protected `/mcp`
  through muster's Service (`muster.agent-platform.svc.cluster.local`,
  `oauthFixtureURL`), plain http, and its issuer is muster's public host
  (`muster.<platform.domain>`, `config.MusterBaseURL` without the port), which
  in the lab resolves to the edge's cluster IP. Without the Service host it
  never reads `Auth Required`; without the public host muster cannot read
  the issuer's metadata or register for the sign-in.

**Fix:** with `platform.organizations` on a chart from 4.190.0-rc.2
(`config.MusterOutboundChartFloor`; an older muster's closed schema refuses
the key), the lab renders those three hosts into `muster.outbound.privateHosts`.
When muster's `config.yaml` does not list them, the public part refuses to
start and the credentials part's sign-in verdict fails, each naming the fix.
The exception is the lab's own: its fixture Service, and muster's own hosts
because the sign-in fixture is muster itself. An organization's writer
cannot list a host, and the rest of the guard stays on. A real destination
would be served over https with a public address. The live
`--part credentials` run shows whether the issuer's host is needed; if it is
not, the lab drops it.

### U55. `docs/agents.md`: the public part's overlay lets connector-manager's write tools run without a person's approval — ACCEPTED
muster asks a person before an agent's call of a governed tool, and only a
browser answers that question: the decision API takes trusted clients only.
`organizations-test --part public` writes its fixture connector headless
through `x_connector-manager_create_connector` and `delete_connector`, so the
overlay in docs/agents.md sets `create_connector` and `delete_connector` to
`Allow` in `connector-manager.muster.mcpServer.approval.tools`.

**Fix:** none needed for the lab; it is an overlay the run adds and removes,
never a default. A run against an installation keeps the approval and has a
person answer in the browser.

### U54. `organizationstest_credentials.go`: the tenant sign-in waits until the admin's view sees the server — BLOCKED UPSTREAM
muster 5.68.0 keeps each caller's view, and the set of namespaces with
servers it is built from, for 5 s (`internal/mcpserver/visibility.go`). A
namespace's first `MCPServer` is therefore in nobody's view for up to about
10 s, and `core_auth_login` answers "Server '<namespace>/<name>' not found"
for it meanwhile. The credentials part's sign-in fixture is the first server
of a new organization namespace, and its `core_auth_login` came 2 s after
the registration (giantswarm/agentlab#1410). **Fix:** after `Auth Required`
the part polls the admin's `core_mcpserver_list` (`showAll`), the same view
`core_auth_login` judges, until it names the server. Then it calls
`core_auth_login` again while muster answers exactly that "not found": with
`platform.musterPodNetwork` each of the two muster pods keeps its own cache,
so a listing one pod answered does not prove the view of the pod that
answers the login. Both together take 15 s at most; the verdict says how
long the listing took and how many login tries there were, and a timeout
fails naming the cache. **Exit:** giantswarm/muster#2026, muster dropping
the cached namespace set when it registers a server of a namespace the set
does not hold; then the wait and the retry go.
