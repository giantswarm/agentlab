# The A2A entry for outside applications

`platform.klausGateway.a2aEntry: true` turns on the A2A server's entry for an
application's backend (`klausGateway.agentgatewayRoute.a2aServer`, agent-platform
4.187.0-rc.12 or newer, with `platform.klausGateway` and `platform.organizations`
on). The application sends its own token to `https://a2a.<domain>`; agentgateway
checks it against one of two issuers, exchanges it at the lab Dex (RFC 8693) for a
platform token, and klaus-gateway's A2A server starts the Session as that
identity.

## What the lab sets up

`agentlab platform` (and `up`, `reload` for the Dex part) renders:

| Piece | Where | What |
|---|---|---|
| Lab issuer | the lab Dex | `client_credentials` turned on; the proof applications `a2a-app`, `a2a-app-a`, `a2a-app-b` and `a2a-app-other`, each with fixed groups |
| Outside issuer | Deployment `agentlab-a2a-idp` in the platform namespace, on the edge as `https://a2a-idp.<domain>` | a second Dex standing in for a customer's identity provider: `a2a-app`, `a2a-app-a`, `a2a-app-other`, `client_credentials` only |
| Exchange connectors | the lab Dex | `a2a-lab` and `a2a-outside`, token exchange only; the outside one prefixes its groups with `a2a-outside:` |
| Exchange client | the lab Dex, Secret `agentlab-a2a-entry-exchange` | `klaus-gateway-exchange`, trusted by the platform, Kubernetes and klaus-gateway audiences |
| Entry | the chart's values | both issuers, audience `a2a-audience`, `a2a-app-other` not accepted, exchange audiences `klaus-gateway`, `agent-platform`, `kubernetes` |

Every client secret is the lab's own (`a2aentry.go`) and guards nothing real.
Turning the key off removes the outside issuer and the Secret on the next
`agentlab platform`, and the clients and connectors on the next Dex render.

## The proof: `agentlab a2a-entry-test`

The run writes its own fixtures and removes them at the end: a stand-in MCP server
(this binary in a container on the kind network, `agentlab a2a-entry-mcp`, one
`observe` tool that records each request's `_meta`) registered with muster, a relay
agent in the default organization that calls it through muster, and two
organizations `a2a-entry-a` and `a2a-entry-b` with one agent each. The
organizations stay between runs, since the lab skips an organization's erasure
(HACKS.md U41).

| Stage | What it proves |
|---|---|
| cards | the root card answers without a token and names both issuers; an agent's card is 200 with a token, 401 without, 404 for an unknown agent, an unknown organization and an agent outside an organization |
| refusals | no token 401, a token without the entry's audience 401, a client the entry does not accept 403 (both issuers), a ServiceAccount token 401 |
| turns | both issuers: `SendMessage`, `GetTask` and `SendStreamingMessage`, each with exactly one tool call through muster |
| metadata | request metadata reaches the MCP server's `tools/call` `_meta` and no other request; the next request in the conversation carries none; MCP's reserved prefixes are refused with `-32602` on `SendMessage` and `CancelTask` |
| message id | the same `messageId` sent twice is one conversation |
| matrix | giantswarm/giantswarm#39574 through the entry and through agent-manager over muster: each application reaches its own organization's agent (card, turn, `list_agents`, `start_session`) and is refused the other's; another application's task, conversation and Session are refused; a share (the other organization's group bound as `agent-platform:user`) grants every surface and its removal refuses them again within 45 s; the outside issuer's application, whose group carries the prefix, is never a member |

The summary names each stage PASS or FAIL with every failed row; a failed stage does
not stop the later ones. `--ready-timeout` bounds each fixture agent's boot,
`--mcp-binary` names another static agentlab binary for the stand-in.

Not covered: the minimum lifetime of an exchanged token (it needs the lab Dex's
token expiry changed for the run), and applications that get their token by
`client_credentials` at the lab Dex as the identity the agent runs as, which waits
for per-client grant types in Dex (giantswarm/dex#106).
