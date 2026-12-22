# klaus-gateway

Swarmgeist ([giantswarm/klaus-gateway](https://github.com/giantswarm/klaus-gateway)),
the fleet's Slack bridge, in the lab. It runs its conversations on the kagent
controller — A2A v1 over gRPC through agentgateway, the roster from
`ListAgents`, one `Session` per Slack thread, human in the
loop as kagent's HITL extension — every call made as the person behind the
turn, whose Dex id_token the gateway forwards. Slack is its only channel
(since 2.0, giantswarm/klaus-gateway#319), and no workspace answers the lab,
so the proof stands in for Slack on both sides: a fake Slack Web API that
records what each thread shows, and signed Events API callbacks and Block
Kit clicks as the people's messages and buttons. Events are delivered the
way Slack delivers them. If the gateway does not answer an event with a
2xx within three seconds, the event is sent again, at most three times,
with `X-Slack-Retry-Num` and `X-Slack-Retry-Reason`. Each retry is printed
in the proof's output. A click is sent once, because Slack does not resend
one either. The lab carries the gateway in two shapes, and
`agentlab klaus-gateway-test` proves both:

- **On the host** — the released image or a local build, its a2a target the
  lab's *public* `grpcs://` hostname with the lab CA and the JWT policy at
  the edge, bolt stores in a run directory. Always part of the proof; the
  public leg an installation exposes to Swarmgeist's own cluster. See
  [The Swarmgeist proof](platform.md#the-swarmgeist-proof-klaus-gateway-on-kagent-api-v2).
- **As the meta chart's component** (`platform.klausGateway`) — the
  installation's shape: `components.klaus-gateway` on the *in-cluster*
  target `grpc://agentgateway.agent-platform.svc.cluster.local:8080`, its own
  ServiceAccount and RBAC, and the OBO link store in a Kubernetes Secret,
  the store the fleet runs since klaus-gateway 1.3.0. This page.

## What the lab does

`platform.klausGateway` in `agentlab.yaml` (`agentlab configure
--klaus-gateway`; off by default; needs `platform.agents`):

```yaml
platform:
  klausGateway:
    enabled: true
  devImages:
    klaus-gateway: klaus-gateway:dev-1a2b3c     # optional: a build of the checkout
```

- **`agentlab platform`** creates two Secrets in `agent-platform` before the
  install and leaves them alone afterwards: `agentlab-klaus-gateway-slack`
  (`bot-token`, `signing-secret` — placeholders no Slack workspace answers;
  the Events API adapter makes no outbound call at start, and the proof
  signs its events with the `signing-secret`) and `agentlab-klaus-gateway-obo`
  (`state-key`, `store-key` — random, generated once; `store-key` seals every
  link in the link Secret, so a new key would orphan them). Then it turns
  `components.klaus-gateway` on with the `klausGateway:` block of
  `state/agent-platform-values.yaml`: `a2a` on the in-cluster target,
  `namespace: kagent`, the proof's fixture `agentlab-klaus-gateway-test` as
  `defaultAgent` (the Slack adapter refuses to start without one; the name
  resolves on a turn, never at start) — except on a lab whose
  `platform.valuesFiles` turn on `platformPublicNamespace.changeOver` (the
  overlays merged in order, as `helm -f` reads them): the block then names
  neither key, because the chart sets `a2a.namespace` to `public-agents` and
  fails the render on any other value, and derives `a2a.defaultAgent`,
  `public-agents/default-agent` while the default agent runs;
  `slack.enabled` in `events` mode on the placeholder Secret (no `web` key:
  the Slack-only chart's closed schema has none); `obo.enabled` with
  `store: secret`, `musterUrl` the lab muster's public URL, `callbackBaseUrl`
  `https://agentgateway.<domain>` (no port: the connectivity chart derives
  the hostname of the OBO route it renders on the edge from it, and a
  Gateway API hostname carries none) and `existingSecret` the keys Secret;
  `serviceMonitor.enabled` following `platform.observability`. The meta
  chart's own `klausGateway` block keeps the static lifecycle driver, no
  second agentgateway and the disruption guards. The chart's edge route for
  the channels (`agentgatewayRoute`) stays off — the public leg is the
  host-mode proof's.
- **The component trusts the lab CA for muster**: it dials muster's public
  URL for every Session (agent-manager's tools), the workspace listing and the
  OBO discovery, and inside a pod that is the edge, whose certificate the lab
  CA signs. A `postRenderers` strategic merge (HACKS.md U32) mounts Secret
  `agent-platform/dex-ca` read-only at `/etc/klaus-gateway/lab-ca` and sets
  `SSL_CERT_FILE` to its `ca.crt`; the image's own roots stay.
- **The component's Slack Web API** is the proof's fake: a second
  patch on the component (a `postRenderers` strategic merge, HACKS.md U26)
  sets `KLAUS_GATEWAY_SLACK_API_BASE`, which the chart has no value for, to
  `http://agentlab-slack-api.agent-platform.svc.cluster.local/api` — a
  selector-less Service that `klaus-gateway-test` points at its fake while it
  runs and removes afterwards. Nothing calls it otherwise: the Events API
  adapter calls the Web API only for an event. With the component on, the
  fake runs as a container on the `kind` docker network — the proof's own
  binary (`agentlab slack-fake`, hidden) in the lab's probe image, the
  EndpointSlice on its address — so pods reach it container to container and
  a host firewall never sees the traffic; the proof reaches it through a port
  published on loopback. The binary must be a static Linux build (`make
  build`, or `CGO_ENABLED=0 go build`; the releases are), or name one with
  `--slack-fake-binary`. A probe pod fetches the fake through the Service
  before anything else runs.
- **muster accepts the component as an OAuth client.** The component signs
  people in to muster as a public client identified by its Client ID
  Metadata Document, `https://agentgateway.<domain>/auth/slack/client.json`,
  with the redirect URI `https://agentgateway.<domain>/auth/slack/callback`.
  In-cluster that hostname resolves to the edge's cluster IP, which muster's
  SSRF guards refuse by default, so the lab sets
  `muster.oauth.server.allowPrivateIPClientMetadataHosts` to that one
  hostname and `allowPrivateIPRedirectURIs: true` (HACKS.md U43, muster
  5.35.0 and later). muster fetches the document through the edge and
  verifies it with the lab CA it already trusts (`extraCaFile`).
- **What the chart renders** with `obo.store: secret`: Deployment
  `klaus-gateway` (`KLAUS_GATEWAY_OBO_STORE=secret`, no store volume, the
  routing store `--store=valkey` on the platform's Valkey; a release before
  giantswarm/klaus-gateway#651 runs one replica with Recreate, and more than
  one replica must roll), the empty link Secret `klaus-gateway-obo-links` with
  `helm.sh/resource-policy: keep`, and Role + RoleBinding
  `klaus-gateway-obo-links` granting the gateway's ServiceAccount
  `get`/`update`/`patch` on exactly that Secret (`resourceNames`; no
  `create`, which `resourceNames` cannot scope — the chart creates the
  Secret). `agentlab logs klaus-gateway` tails the pod.
- **A build of the checkout** swaps in through the dev-image loop
  ([Dev images](platform.md#dev-images)): the target `klaus-gateway` replaces
  the image of Deployment `klaus-gateway`'s container `klaus-gateway`, read
  off the component's render (`gsoci.azurecr.io/giantswarm/klaus-gateway`).
  Refused while the component is off — there would be nothing to swap.

  ```bash
  cd ~/projects/giantswarm/klaus-gateway
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o klaus-gateway-linux-amd64 .
  docker build -t klaus-gateway:dev-$(git rev-parse --short HEAD) .
  # agentlab.yaml: platform.devImages: {klaus-gateway: klaus-gateway:dev-<sha>}
  agentlab platform && agentlab klaus-gateway-test
  ```

- **Removing the key** removes the component on the next `agentlab
  platform` (the chart uninstalls the release; the kept link Secret and the
  two lab Secrets stay).

## The proof

`agentlab klaus-gateway-test` runs the five host-mode assertions first
([The Swarmgeist proof](platform.md#the-swarmgeist-proof-klaus-gateway-on-kagent-api-v2))
and, on a lab with the component, continues on it:

6. **The render.** Deployment `klaus-gateway` runs the Secret store (the env
   above), mounts no `obo-store` volume, is not `Recreate`, carries the
   lab's Slack Web API base and trusts the lab CA for muster; Role
   `klaus-gateway-obo-links` has one rule — the core group's `secrets`,
   `resourceNames: [klaus-gateway-obo-links]`, exactly `get`/`update`/`patch`;
   the RoleBinding binds the Deployment's ServiceAccount to it; the link
   Secret carries `helm.sh/resource-policy: keep`.
7. **The store.** Two link records are written **through the gateway's own
   store package** (`github.com/giantswarm/klaus-gateway/pkg/auth/musterlink`,
   `SecretStore.Put`) with the lab's `store-key`, so they are sealed byte for
   byte as the gateway seals them (AES-256-GCM, the JSON of the link); the
   Secret's count grows by two and both read back unchanged. The first is the
   person's link — the Dex subject and e-mail, the lab user's id_token as its
   cached token with its expiry — filed under the Slack user step 9 sends
   as; the second a lab user's with a fake refresh token. Their Slack user
   ids carry the prefix `UAGENTLABTEST`; a leftover of an aborted run is
   removed first, by that prefix (or the earlier `agentlab-klaus-gateway-test-`).
8. **Pod loss.** The pod is deleted — the node-loss shape of the incident the
   Secret store fixed, not a rolling restart. The replacement must be Ready
   within 60 s (the elapsed time is reported; the claim needed minutes when
   the node was gone), and its `obo link store ready` record must report the
   same link count; both records read back unchanged afterwards.
9. **The in-cluster leg.** Through a port-forward to the replacement pod,
   one conversation the person linked in step 7 opens through the signed
   **Ask an agent here** shortcut and the picker is answered in the fake
   thread with the word, its `turn_dispatch` record under the
   person's e-mail and subject — the component forwarding the link's cached
   id_token and talking to the controller over the in-cluster plaintext h2c
   target, which the host-mode gateway never touches. Its Session starts
   through agent-manager over muster's public URL, verified with the lab CA;
   a failed turn names that URL and the CA source. With the
   workspace-manager behind muster, the person holds the grant of the App
   muster pins it to before the conversation opens, whatever an earlier step or run
   left: the gateway lists a new thread's workspaces (klaus-gateway 4.9.0 and
   later hold a listing muster refuses behind the Connect prompt). The
   person must have granted the pinned App (a GitHub App's grant takes
   github.com's sign-in in a person's browser), else the run fails with
   muster's sign-in link. A workspace prompt (the person has workspaces,
   whatever an earlier proof left in their name) is answered with No
   workspace: the turn proves the gateway, not a workspace.
9b. **Two replicas, rolled mid-turn** (giantswarm/klaus-gateway#651). The
   component runs the routing store its replicas share, the platform's Valkey
   (`klausGateway.routing.store: valkey`, which the lab sets), next to the
   Secret link store. The step scales Deployment `klaus-gateway` to two
   replicas with the RollingUpdate strategy the klaus-gateway chart renders on
   those stores (surge one, none unavailable), and puts both back on every
   exit path. In step 9's conversation, a count asked through one pod runs for
   minutes; a question is sent through the other pod and queues behind it;
   then the Deployment rolls, both pods replaced one at a time. The proof
   reads every pod's log, keeping the last read of a pod the rollout removed:
   a pod records `turn_resume` for the thread (another pod took the turn
   over), the count repeats no run of five lines in order (it was continued,
   not replayed; a stream cut mid-line leaves fragments equal to single count
   lines, which a replay's runs are not), and the queued
   question is answered once. After the rollout, a tool call through one new
   pod pauses on the approval card, and Approve through the other new pod
   resumes the task in place to completion. A component on another routing
   store skips the step with a note: two Slack pods that do not share their
   state must not overlap.
10. **The egress refusal notice.** The chart runs the notices
    (`klausGateway.refusals`) where Slack, kagent and Substrate are, from
    agent-platform 4.154.0 on; the lab sets only `refusals.interval: 10s`.
    An agent named `agentlab-refusal-<run>` is created through
    agent-manager as the person (its Agent's
    `agent-platform.giantswarm.io/created-by` must be the person's e-mail),
    its egress `https://example.com` alone; one turn in a Session of it
    fetches `https://proxy.golang.org/`, which the Substrate egress refuses.
    The Session stays until the notice is in, since the gateway resolves the
    refusing actor through it. Within 3 minutes the fake must hold exactly
    one notice for the agent in the person's direct message — the person is
    the Slack user the fake answers `users.lookupByEmail` with, the lowest
    id carrying the e-mail. Before klaus-gateway 4.16.20 the notice's header
    is "Egress refused for <agent>" and the section naming
    `proxy.golang.org:443` must be mrkdwn sent `verbatim` with no link in
    it, so Slack shows the destination as written. From 4.16.20 on the
    header is "Outgoing connection to <host> blocked", the fallback text
    ends in "(<agent>)", the context's technical details must name
    `proxy.golang.org:443 (https)`, and every mrkdwn of the notice must be
    sent `verbatim` with no link in it. The name is per run because the notice's record
    covers an agent and a destination for 24 hours: a rerun's notice for the
    same name would rewrite the last run's message instead of posting. The
    agent and its Session are removed, and an aborted run's
    `agentlab-refusal-*` agents first. On an older meta chart the step is
    skipped with a note. `agentlab klaus-gateway-test --refusal-only` runs
    this step and 10b alone, without the host gateway and its fixture.
11. **The notice for a deleted Session (step 10b).** The same with a second
    agent, except that the Session is gone before the gateway reads it: the
    Deployment `klaus-gateway` is scaled to 0 replicas and its pods are
    awaited gone before the turn, the Session is deleted as the person after
    it (the person's `GetSession` must answer `NotFound`), and only then is
    the Deployment put back at its replicas. The gateway's first read of the
    refusing actor is therefore of a deleted Session, which the controller
    answers its session reader with the Session's tombstone, naming the
    Agent; without the tombstone the actor is no Session the gateway knows
    and nobody is told. A series the gateway sees for the first time counts
    whole, so the refusal made while it was held is still noted. The
    HelmRelease has no drift detection, so the scale holds until the proof
    restores it, on every exit path.

Then the proof's records are removed (the count is back where it was), and
the host-mode cleanup takes the fixtures and the Sessions with it. On a
lab without the component the proof says so and passes on the host-mode
assertions alone.

## The sign-in surfaces

`agentlab klaus-gateway-test --part signin` proves a sign-in a turn needs,
decided from Slack and from the portal (giantswarm/klaus-gateway#140). The
Agent `klaus-gateway-signin` carries muster on the OAuth fixture's toolset
(`server:lab-oauth-fixture`, Auth Required) with no approval on the binding,
so the only pause is the sign-in: its turn asks for the fixture's
`filter_tools`, and the runtime parks the task at `input-required` on
muster's `url_elicitation_request`. The gateway runs on the host as in the
proof above, with `--obo-connectors-enabled`. The prompt must show the whole link, in code, and
its Sign in button must open muster's link unchanged, with no `redirect=`
(MCP URL mode elicitation). The portal is signed in as the same person; its
`POST /kagent/sessions/:id/answer` is the portal's half of each decision.

Each stage opens a new thread, waits for the pause (the ephemeral prompt to
the person alone, the controller's task at `input-required` on a
`url_elicitation_request`) and checks the decision from the gateway's
records, muster's dispatch log and the controller:

- **Not now** resumes the same task with decline: the call never reaches
  muster, the prompt reads "Not signed in", the next turn completes.
- **A typed `no`** in the thread does the same.
- **`stop`** on the paused turn leaves the task out of `input-required`
  without the call, and the next turn completes: no tool call is left
  without its result.
- **The portal first**: the portal declines the task, naming the status
  message it answers (`askedIn`); Slack's Not now afterwards sends nothing,
  the turn ends `prompt_answered` and the thread says it was answered
  elsewhere.
- **Slack first**: the turn's prompt asks the agent to retry a declined call
  once, so after Slack's Not now the same task asks again in a new status
  message. The portal's answer naming the first is refused with a 409
  (giantswarm/backstage#3331) and the task keeps waiting on the second,
  which Slack then declines. A model that does not retry fails the stage as
  the model's doing.
- **Accepted**: the click on Sign in is the person's consent: the gateway
  resumes the task with accept (a resume, not a message of the person's)
  before the sign-in, and the prompt reads "Opened the sign-in link". The
  stage then waits for the task to leave `input-required` (the runtime's
  retry is in flight, held in muster's sign-in wait of up to five minutes)
  and holds
  the sign-in back for `--hold` (default 10s), failing as soon as the task
  ends or asks again. Only then does the sign-in from the link go through
  Dex and muster, ending on muster's own page; the call runs once in the
  same task and the answer carries the fixture's tools. muster's `tool call`
  line, whose `duration_s` covers the sign-in wait, must show the call
  reaching muster before the sign-in began, and the verdict says how long
  muster held it. A `--hold` longer
  than the Harness's MCP call timeout (on `claude` the RemoteMCPServer's
  timeout, 30s by default) proves the retry outlives it; the hold stays at
  most 4m, inside muster's wait.

The stages run on `--harness` (default the platform Harness; `omp` and
`claude` as the lab renders them) on the Anthropic default model; codex needs
a Responses model through `--model-config`.

## The refresh race

`agentlab klaus-gateway-test --part refresh` proves that two replicas of the
component sharing the Secret link store never sign a person out when both
refresh that person's link at the same time (giantswarm/klaus-gateway#568).
muster rotates the refresh token on every refresh, and a rotated token
presented again is a replay to it: it revokes the token's whole family, the
token it has just issued included. The gateway's refresh lease, written
into the stored link, lets one process present the token while the other
waits for the rotated link and adopts it. The part runs on the component
alone (no host gateway, no fixture, no model) and needs
`platform.klausGateway` with muster's client allowances above (run
`agentlab platform` with this agentlab first).

1. **A real sign-in.** For a new Slack user under the `UAGENTLABTEST`
   prefix (a leftover of an aborted run removed first, by that prefix),
   `@bot login` through a port-forward to the component's pod gets the Sign
   in button. Its `/auth/slack/link` URL is followed headlessly: the
   component, muster's authorize, the Dex login form as the lab user, muster,
   and the component's `/auth/slack/callback`, which must end on its `?done=`
   landing. The link Secret must then hold the person's record, read through
   `pkg/auth/musterlink` with the lab's `store-key`, linked to the lab user's
   e-mail with a refresh token muster issued (never printed).
2. **Two replicas.** Deployment `klaus-gateway` is scaled to 2 replicas and
   both pods must be Ready within 3 minutes. The original replica count is
   restored on every exit path; the HelmRelease has no drift detection, so
   the scale holds until then.
3. **The rounds.** Five times: the person's record is rewritten through the
   package with its cached id_token expired (the refresh token and the rest
   kept), the part waits 40 s so both pods' process-local copies of the link
   (30 s) are read from the store again, then `@bot login` goes to both pods
   at the same instant, each through its own port-forward, each in a new
   thread. login probes the link with `TokenFor`, so both pods find an
   expired token and refresh. Each pod must answer "Signed in" within 2
   minutes (not the Sign in button, not "could not be refreshed"), and the
   record must hold a rotated refresh token and an id_token that has not
   expired. A round whose token did not rotate fails too: nothing raced. A
   failed round names each pod's answer and the gateway's failed
   `token_refresh` records for the person.
4. **muster's log.** muster's log since the part started must carry no
   refresh token reuse (`Refresh token reuse detected`,
   `refresh_token_reuse_detected`, `revoked_token_family_reuse_attempt`,
   `Attempted use of revoked token family`), and a last `@bot login` must
   still answer "Signed in".

Then the person's record is removed (the Secret's count is back where it
was) and the Deployment is back at its replicas.

On a klaus-gateway without the refresh lease (before
giantswarm/klaus-gateway#568) the part is expected to fail in its first
round: both pods present the same refresh token, muster revokes the family,
and at least one pod answers with the Sign in button. That failure is the
bug the part exists to show; there is no version gate.

## Shared routing store and delivery

`agentlab --lab <lab> klaus-gateway-test --part turns --gateway-binary <local-build>` runs two native gateway
processes against the real lab controller over A2A v1/gRPC. A pinned Valkey container shares their routing,
delivery checkpoints and leases; its published port is loopback-only, with 96 MiB and half a CPU. The Slack Web
API is the existing fake. OBO link records use the lab person's real Dex token in separate local stores.

The proof sends the same signed Slack event to both processes and checks it creates one controller task. A
`stop` through the other process must leave that real task canceled. After a graceful owner exit, the live
replica must deliver that task's output without a new user message. The crash case waits for a persisted
partial-delivery checkpoint, sends SIGKILL to the owner, and keeps the survivor's controller connection
unavailable until the controller reports the task completed. Reconnecting must deliver that task's result,
preserve its posted prefix exactly once and clear TaskID from the routing row after delivery is acknowledged.
Each handoff must preserve the exact set of controller task IDs recorded immediately before it.

Agent/template names, Slack channel/user, routing prefix, container and ports belong to this run. Cleanup
removes only those fixtures and Sessions, so it does not use the full proof's shared fixture names. `--run-dir`
keeps the gateway logs and stores for diagnosis. This part needs a native gateway binary supporting shared
Valkey routing and does not change the in-cluster gateway Deployment, the lab's Valkey or its link Secret.

## What the lab cannot prove

**A refresh in the main proof.** Steps 7 to 9 link the person the way a
sign-in leaves them linked (a record in the link store, written through the
gateway's own package, whose cached id_token is the lab user's Dex id_token
and whose expiry is that token's `exp`), and the gateway forwards it
unmodified: `TokenFor` serves a cached, unexpired id_token without calling
muster, the path a linked person's turn takes between refreshes. The proof
requires the token to have an hour left at the start (the gateway's
refresher would spend the placeholder refresh token five minutes before the
expiry) and fails on any `token_refresh` record. A real sign-in and
refreshes at muster are [the refresh race](#the-refresh-race)'s; that a
linked person is not asked to sign in again after a pod loss stays an
installation proof.

**Slack itself**: the fake answers what the gateway asks (`auth.test`,
`users.info`, `{"ok":true,"ts":…}` for the rest) and renders nothing, so how
Slack draws a stream, a card or the native stop button, the scopes the app
manifest grants and Slack's own event retries are verified on the first
installation that runs the release, per the agentlab-first exception.

**The bolt → Secret import** (`obo.storePath` with the Secret store, the
first start reading the file): the import needs the bolt file on a claim the
component no longer mounts; the lab proves the store the fleet ends up on.

**The egress policy** of the connectivity chart (the gateway's route to the
kube-apiserver for the Secret store, giantswarm/agent-platform#443): the lab
runs no Cilium and cannot see it.

## Decisions

`agentlab decisions-test` proves klaus-gateway's decisions and conversations: a service puts a
question to a person or a team through `POST /decisions`, and the answer calls
a muster tool as the person who gave it. The gateway runs on the host as in
`klaus-gateway-test`, with `--reviews-enabled` and the proof's ServiceAccount
(`agent-platform/agentlab-decisions`, created and deleted by the run) as the
one allowed caller; its token has the audience `klaus-gateway` and the gateway
verifies it with a TokenReview through the lab's kubeconfig. The gateway
trusts the lab CA (`SSL_CERT_FILE`), since every answer is a call to muster.

**A gateway binary on macOS.** The lab gives a host gateway the lab CA through
`SSL_CERT_FILE`. A Go program on macOS ignores that variable (unless its
module's `go` directive is 1.27 or later) and verifies against the system
trust store, so its muster calls fail with `x509: certificate signed by
unknown authority`. `klaus-gateway-test`, `decisions-test` and the Slack part
of `organizations-test` call muster through the gateway: on macOS they refuse
`--gateway-binary` before they start unless the lab CA is in the system trust
store (`agentlab trust`). The check is left out where agentlab cannot see
what the gateway sees: while `SSL_CERT_FILE` or `SSL_CERT_DIR` is set in
agentlab's own environment (agentlab then reads that variable in place of the
system trust store; a note says so), and on a lab with an externally
provisioned pair (`platform.tls`). There the binary runs as before. The image (`--gateway-image`) runs on Linux, where
`SSL_CERT_FILE` holds.

**The Slack part of `organizations-test` reads the API server.** The
gateway names an organization's tenant by the organization's name, which it
reads from the label `agent-platform.giantswarm.io/organization` on the
organization's namespace through the Kubernetes API; without that access it
writes `namespace <namespace>`. The proof gives its gateway the lab's
kubeconfig: as it is for the binary and for the image on the host network,
and with the API server at the control-plane node's port 6443 for the image
on the `kind` network (macOS). It is the lab's admin kubeconfig, more than
the gateway's ServiceAccount has on an installation (HACKS.md U52). The
proof's step S3 needs klaus-gateway 4.18.10 or later
(giantswarm/klaus-gateway#616, a thread's Session started by the
organization's name); without `--gateway-image` the lab takes the version
that the component's HelmRelease applied, or, with no such HelmRelease, the
newest release that the chart's range admits.

**An image for linux/amd64 only.** A dev image of klaus-gateway is built for
linux/amd64 alone. When the plain `docker pull` of `--gateway-image` finds no
manifest for the host's platform (an arm64 host), the proof pulls the image
again for linux/amd64, and Docker runs it under emulation. Any other pull
failure stops the proof with the pull's own error.

1. No token is 401; a person no member of the fake workspace has the email
   of is 422.
2. A team decision renders its question as a header and a Choose button per
   option, the recommended one primary; a click answers it, the message is
   rewritten to `Answered by <@…>`, and muster's log shows the forwarded
   id_token accepted and the tool call under the user's subject.
3. A decision for the user by email goes to a direct message (the fake names
   it D… as Slack does); the own-words button opens the modal, and its
   submission with an option and text is the answer.
4. A reply in a team decision's thread is the answer.
5. An answer tool muster does not have is refused: the refusal is the status
   line under the buttons and the decision stays open.
6. `POST /decisions/{id}/close` with `defaulted` removes the buttons; a
   click on the old message is told privately that it was not answered in
   time.
7. `POST /conversations` opens a conversation with the user: a direct message
   whose opening text is a markdown block with `<from> · reply in this
   thread` under it. The user's reply in its thread calls a muster tool as
   them (muster's log shows the forwarded id_token and the call under the
   user's subject), is marked delivered with a reaction and gets no note;
   `POST /conversations/{id}/messages` lands in the same thread, and an
   unknown conversation is 404.
8. A reply whose tool muster does not have gets a note in the thread:
   `Not delivered to <from>: <reason>`.

How Slack renders the message and the modal, and the `users:read.email`
scope a person's decision needs, are verified with the installation's Slack
app, per the agentlab-first exception.
