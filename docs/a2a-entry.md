# The A2A entry for outside applications

`platform.klausGateway.a2aEntry: true` turns on the A2A server's entry for an
application's backend (`klausGateway.agentgatewayRoute.a2aServer`, agent-platform
4.188.0-rc.1 or newer (the stable 4.187.0 renders nothing for the entry), with `platform.klausGateway` and `platform.organizations`
on; the configuration refuses the key on an earlier chart). The application sends a token to `https://agentgateway.<domain>/a2a`;
agentgateway checks it against one of two issuers, exchanges it at the lab Dex
(RFC 8693) for a platform token, and klaus-gateway's A2A server starts the Session
as that identity.

## Where the configuration comes from

The lab Dex's clients, connectors and grant types and the chart's values for the
entry are what giantswarm-platform-manager's agent-platform renderer
(`render/agentplatform`, the version in `go.mod`) renders for an installation. The
lab hands it a record shaped like the lab: a private installation on the 4 chart
line, usernames from email, the lab's two issuers and its applications
(`a2aentrygpm.go`). It takes the dex-app patch and these agent-platform values:
`klausGateway.agentgatewayRoute`, `klausGateway.a2aServer`,
`kagent.controller.auth.audiences` and `muster.muster.oauth.server.trustedAudiences`
(added to the lab's own list).

Three things differ from an installation, and nothing else:

| What | Installation | Lab |
|---|---|---|
| The installation's own issuer | `https://dex.<baseDomain>` | `https://dex.<domain>:<dexPort>/dex`, rewritten in every rendered value |
| The API server's audience | `dex-k8s-authenticator` | `kubernetes`, the lab API server's `--oidc-client-id`, rewritten in every rendered value |
| The exchange connectors' trust | publicly trusted certificates | the lab CA, added as `rootCAs` |

A change to gpm's render reaches the lab with the next gpm version in `go.mod`.

## What the lab sets up

| Piece | Where | What |
|---|---|---|
| Lab issuer | the lab Dex | gpm's applications `a2a-app`, `a2a-app-a`, `a2a-app-b` (`client_credentials`, audience `klaus-gateway-app`, the name is the identity); `a2a-app-other`, a client that is not an application |
| Outside issuer | Deployment `agentlab-a2a-idp` in the platform namespace, on the edge as `https://a2a-idp.<domain>` | a second Dex standing in for a customer's identity provider: users with an email and groups, tokens through the password grant for its clients `a2a-app` (accepted) and `a2a-app-other` (not) |
| Exchange client | Secret `agentlab-a2a-entry-exchange` | `klaus-gateway-exchange`'s secret, which gpm references |

Every secret is the lab's own (`a2aentry.go`) and guards nothing real. Turning the
key off removes the outside issuer, the Secret and the lab CA's copy in the Dex
namespace (`dex-a2a-entry-ca`) on the next `agentlab platform`, and the clients and
connectors on the next Dex render.

## The proof: `agentlab a2a-entry-test`

The run writes its own fixtures and removes them at the end: a stand-in MCP server
(this binary in a container on the kind network, `agentlab a2a-entry-mcp`, one
`observe` tool that records each request's `_meta` and arguments) registered with
muster, a relay agent in the default organization that calls it through muster, an
agent in the `kagent` namespace (outside any organization), and two organizations
`a2a-entry-a` and `a2a-entry-b` with one agent each. Every Session the run starts is
deleted at the end as its owner. The organizations stay between runs, since the lab
skips an organization's erasure (HACKS.md U41); a run first removes the RoleBindings
an interrupted earlier run left in them, the share included.

| Stage | What it proves |
|---|---|
| render refusals | gpm refuses an application named like an email (`admin@lab.local`) |
| cards | the root card answers without a token and names both issuers; an agent's card is 200 with a token, 401 without, 404 for an unknown agent, an unknown organization and the run's agent outside an organization, which exists |
| refusals | no token 401; a token without the entry's audience 401; a client that is not an application cannot get the application audience from the lab Dex; the outside issuer's token through a client the entry does not accept 403; a ServiceAccount token 401; Dex refuses `client_credentials` to the exchange client (`unauthorized_client`) and an exchange through a connector the client is not allowed (`invalid_grant`); the kagent controller refuses the application's own token, which lacks its audience (`Unauthenticated`), and lists the agents with the exchanged token |
| turns | an application's own token and an outside user's token: `SendMessage`, `GetTask` and `SendStreamingMessage`, each with exactly one tool call through muster |
| request metadata | request metadata reaches the MCP server's `tools/call` `_meta` unchanged, never other requests or the tool's arguments; the next request in the conversation carries none; MCP's reserved prefixes are refused with `-32602` on `SendMessage` and `CancelTask` |
| follow-ups | the same `messageId` is one conversation; a follow-up continues by `contextId`; a message for the completed task by its `taskId` alone is refused with `-32004`, as for any task in a terminal state; a `taskId` with another conversation's `contextId` is refused with `-32602` |
| matrix | giantswarm/giantswarm#39574 through the entry and through agent-manager over muster: each application reaches its own organization's agent (card, turn, `list_agents`, `start_session`) and is refused the other's; another application's task, conversation and Session are refused; a share (the application bound as `agent-platform:user` in the other organization) grants every surface and its removal refuses them again within 45 s; the outside issuer's user, whose group carries the connector's prefix, is never a member |
| token lifetime | klaus-gateway refuses a platform token with less than its minimum lifetime left (`a2aServer.minTokenLifetime`, 25m), the reason agentgateway's exchange runs without a cache: the lab Dex issues 10-minute tokens for this stage only, the exchange's token has at most 10 minutes left, and each issuer's token gets 502 on the agent's card and on `GetTask`; with Dex's default lifetime back, the same tokens reach the card again |

Applications are bound as users (`oidc:<application name>`): gpm gives an
application's token no groups. The summary names each stage PASS or FAIL with every
failed row; a failed stage does not stop the later ones. `--ready-timeout` bounds
each fixture agent's boot, `--mcp-binary` names another static agentlab binary for
the stand-in.

The token lifetime stage runs last and is the only one with the short tokens:
it renders the lab Dex with `expiry.idTokens` set and renders it again as
`agentlab reload` does once its rows are judged, a pod roll each way. The
restore also runs when the stage fails, at the run's cleanup, and on an
interrupt. A run killed before that leaves Dex issuing short tokens until the
next `a2a-entry-test`, `agentlab reload` or `agentlab platform`, each of which
renders it with the default again.

Not covered: request metadata in the model's requests, which needs a recorder
between the agent and its model.
