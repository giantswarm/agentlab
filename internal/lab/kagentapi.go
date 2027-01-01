package lab

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	a2agrpc "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/giantswarm/agentlab/internal/config"
	ateapi "github.com/giantswarm/agentlab/internal/kagent/gen/api/ateapi/v1"
	apiv1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1"
)

// kagent API v2 on the wire, as the surfaces speak it.
//
// The controller serves one gRPC API — kagent.api.v1 for the control
// plane, lf.a2a.v1 for the turns — and no REST. Swarmgeist (klaus-gateway)
// and the Dev Portal's backend reach it as native gRPC over HTTP/2 through
// the agentgateway edge: the connectivity chart's GRPCRoute
// `kagent-controller` matches the five services, its AgentgatewayPolicy
// validates the person's Dex id_token (JWT Strict) and rewrites `x-user-id`
// from the token's email claim before the controller — in trusted-proxy mode
// — reads it; whatever `x-user-id` the caller sent is replaced. The proofs
// take the same path on the lab's TLS transport (the public hostname, the lab
// CA), so a turn proves the route and the policy as well as the controller.
//
// The metadata contract every call carries: `authorization: Bearer <Dex
// id_token>`, and on the A2A calls the human-in-the-loop extension requested
// (`A2A-Extensions`, gRPC metadata `a2a-extensions`) so a tool that needs
// approval pauses the task at input-required with a decidable request
// instead of a plain notice. An A2A call names the Agent as its tenant
// (`<namespace>/<name>`, the request's tenant field) and the Session that
// holds the conversation through the message's context id, which is the
// Session's id; a message without one starts a new Session of the Agent. The
// Harness re-emits the person's bearer on every MCP call, so muster logs the
// tool calls under the person. The messages are kagent's own protos
// (internal/kagent/gen, generated from the line's proto tree) and the A2A v1
// package the controller itself is built with.

const (
	// kagentHarness is the platform's Go ADK Harness: every Agent the proofs
	// create references it (spec.harnessRef) and every turn runs on it.
	kagentHarness = "kagent"
	// kagentTurnTimeout bounds one turn end to end: the session create, a
	// cold resume from the golden snapshot, the model's answer with its tool
	// calls, the session delete.
	kagentTurnTimeout = 180 * time.Second
	// agentRevisionTimeout bounds CreateSession's wait for an Agent whose
	// golden snapshot is still being taken (the controller answers
	// FailedPrecondition meanwhile; kagent's own e2e polls through it the
	// same way).
	agentRevisionTimeout = 60 * time.Second
	// sessionReadyTimeout bounds a freshly created session's way to READY:
	// the controller converges it synchronously, so the poll only covers a
	// create that was interrupted and retried.
	sessionReadyTimeout = 90 * time.Second
	// sessionSettleMaxBackoff caps the pause between two DeleteSession
	// attempts on a session that is not yet settled.
	sessionSettleMaxBackoff = 15 * time.Second
	// substratePageSize is common.proto's cap on a page; maxListPages bounds
	// the walk of a paged list whose page tokens never end.
	substratePageSize = 100
	maxListPages      = 100

	// The gRPC metadata of the contract (keys lower-case on the wire).
	authorizationMetadata = "authorization"
	// userIDHeader is the header the edge sets from the verified token's
	// email claim for the controller's trusted-proxy authenticator. The
	// identity proof forges it to show the edge replaces it.
	userIDHeader = "x-user-id"

	// hitlExtensionURI identifies kagent's human-in-the-loop A2A extension;
	// the payload types are the `type` field of the message metadata it
	// carries under that URI.
	hitlExtensionURI             = "https://kagent.dev/extensions/hitl/v1"
	hitlTypeToolApprovalRequest  = "tool_approval_request"
	hitlTypeToolApprovalResponse = "tool_approval_response"

	// The keys of the CR the controller hands back whole (StructuredObject)
	// and of the route objects' status, read as maps.
	crMetadata   = "metadata"
	crSpec       = "spec"
	crStatus     = "status"
	crConditions = "conditions"
	// The revision an Agent's new conversations start on, set once one
	// golden snapshot was ready and kept while a newer revision prepares.
	latestSuccessfulRevisionKey = "latestSuccessfulRevision"

	// A tool result's text parts as omp reports them: {content: [{type:
	// text, text}]}.
	toolResultContent = "content"
	toolResultText    = "text"

	// kagentControllerRoute and kagentControllerJWTPolicy are the
	// connectivity chart's route objects in front of the controller: the
	// GRPCRoute on the edge and the policy that validates the token and
	// rewrites x-user-id.
	kagentControllerRoute     = "kagent-controller"
	kagentControllerJWTPolicy = "kagent-controller-jwt"
	// a2aService is the A2A v1 service the route matches next to the kagent
	// ones (lf.a2a.v1.A2AService).
	a2aService = "lf.a2a.v1.A2AService"
)

// sessionSettleTimeout bounds deleteSession's retries on a session whose
// runtime cleanup or lifecycle work is still running (the controller answers
// FailedPrecondition meanwhile); sessionSettleBackoff is the first pause.
// Variables so the tests wait in milliseconds.
var (
	sessionSettleTimeout = 3 * time.Minute
	sessionSettleBackoff = time.Second
)

// notYetSettledMessage and suspensionUnsettledMessage are the controller's
// wordings when a Session operation cannot begin because the runtime work
// before it (cleanup, lifecycle work, a suspension) is still running.
const (
	notYetSettledMessage       = "not yet settled"
	suspensionUnsettledMessage = "suspension has not settled"
)

// unsettledAnswer says whether a refusal's text is one of the controller's
// not-yet-settled answers, which a client sends again once the work settles.
func unsettledAnswer(text string) bool {
	return strings.Contains(text, notYetSettledMessage) || strings.Contains(text, suspensionUnsettledMessage)
}

// sessionDeleteTimeout is the context a cleanup path gives deleteSession:
// the settle wait plus one call's margin.
var sessionDeleteTimeout = sessionSettleTimeout + 30*time.Second

// kagentAPI is one person's client of the controller through the edge: one
// gRPC connection, the person's token on every call, the surfaces' metadata
// on the A2A ones. Zero-value token: no `authorization` at all — the way the
// refusal proof calls.
type kagentAPI struct {
	a2a       *a2aclient.Client
	templates apiv1.AgentTemplateServiceClient
	agents    apiv1.AgentServiceClient
	sessions  apiv1.SessionServiceClient
	system    apiv1.SystemServiceClient
	conn      grpc.ClientConnInterface
	token     string
	// extra is metadata sent beside the token on every call — the identity
	// proof's forged x-user-id; nil for everyone else.
	extra metadata.MD
	// events, when set, receives every streamed A2A event as one JSON line.
	events    io.Writer
	closeConn func() error
}

// kagentTarget is the controller's gRPC endpoint through the edge, derived
// from the agentgateway hostname the platform publishes (the same base URL
// Backstage's app-config carries): host:port and whether the hop is TLS.
func kagentTarget(cfg *config.Config) (hostPort string, useTLS bool, err error) {
	return kagentTargetOf(cfg.AgentgatewayBaseURL())
}

// kagentTargetOf is kagentTarget for a base URL.
func kagentTargetOf(base string) (hostPort string, useTLS bool, err error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", false, fmt.Errorf("the agentgateway base URL %q is not a URL", base)
	}
	useTLS = u.Scheme == "https"
	port := u.Port()
	if port == "" {
		port = "80"
		if useTLS {
			port = "443"
		}
	}
	return u.Hostname() + ":" + port, useTLS, nil
}

// dialKagentAPI connects to the controller through the edge as the person
// whose Dex id_token is given ("" for nobody): native gRPC over HTTP/2 on the
// lab's TLS transport — the lab CA trusted, the public hostname dialled on
// loopback like every lab client (dialLab) — the way klaus-gateway's
// `a2a.url: grpcs://agentgateway.<domain>:443` does. The connection is made on
// the first call; close releases it.
func dialKagentAPI(cfg *config.Config, token string) (*kagentAPI, error) {
	return dialKagentAPIAt(cfg.AgentgatewayBaseURL(), token)
}

// dialKagentAPIAt is dialKagentAPI through the agentgateway at base, the
// lab's or another installation's.
func dialKagentAPIAt(base, token string, opts ...grpc.DialOption) (*kagentAPI, error) {
	hostPort, useTLS, err := kagentTargetOf(base)
	if err != nil {
		return nil, err
	}
	creds := insecure.NewCredentials()
	if useTLS {
		pool, err := labCertPool()
		if err != nil {
			return nil, err
		}
		creds = credentials.NewTLS(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})
	}
	// passthrough: the authority stays the public hostname (the TLS server
	// name and the route's host), the dialer takes it to loopback.
	opts = append(opts, grpc.WithTransportCredentials(creds), grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		return dialLab(ctx, "tcp", addr)
	}))
	conn, err := grpc.NewClient("passthrough:///"+hostPort, opts...)
	if err != nil {
		return nil, fmt.Errorf("dialling the kagent controller through %s: %w", hostPort, err)
	}
	api, err := newKagentAPI(conn, token)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	api.closeConn = conn.Close
	return api, nil
}

// dialKagentAPIAs is dialKagentAPIAt as a person whose token renews during
// the command: every call carries the ID token current when it starts.
func dialKagentAPIAs(base string, person *personToken) (*kagentAPI, error) {
	return dialKagentAPIAt(base, "", renewingBearer(person.idToken)...)
}

// newKagentAPI is the client on an existing connection (the tests hand in a
// bufconn to a fake controller).
func newKagentAPI(conn grpc.ClientConnInterface, token string) (*kagentAPI, error) {
	transport := a2agrpc.NewGRPCTransportFromClient(a2apb.NewA2AServiceClient(conn))
	// NewFromEndpoints does no I/O: the factory hands back the transport on
	// the shared connection, so the only error is a configuration mismatch.
	a2aClient, err := a2aclient.NewFromEndpoints(context.Background(),
		[]*a2a.AgentInterface{{URL: "grpc://" + kagentControllerRoute, ProtocolBinding: a2a.TransportProtocolGRPC, ProtocolVersion: a2a.Version}},
		a2aclient.WithDefaultsDisabled(),
		a2aclient.WithTransport(a2a.TransportProtocolGRPC, a2aclient.TransportFactoryFn(
			func(context.Context, *a2a.AgentCard, *a2a.AgentInterface) (a2aclient.Transport, error) {
				return transport, nil
			})),
	)
	if err != nil {
		return nil, fmt.Errorf("building the A2A client: %w", err)
	}
	return &kagentAPI{
		a2a:       a2aClient,
		templates: apiv1.NewAgentTemplateServiceClient(conn),
		agents:    apiv1.NewAgentServiceClient(conn),
		sessions:  apiv1.NewSessionServiceClient(conn),
		system:    apiv1.NewSystemServiceClient(conn),
		conn:      conn,
		token:     token,
		closeConn: func() error { return nil },
	}, nil
}

// close releases the connection.
func (a *kagentAPI) close() {
	_ = a.closeConn()
}

// callCtx attaches the person's bearer (and the extra metadata) to a kagent
// service call.
func (a *kagentAPI) callCtx(ctx context.Context) context.Context {
	md := metadata.Join(a.extra)
	if a.token != "" {
		md.Set(authorizationMetadata, "Bearer "+a.token)
	}
	return metadata.NewOutgoingContext(ctx, md)
}

// a2aCtx attaches the A2A service parameters of a call: the person's bearer,
// the HITL extension request (and the extra metadata). The gRPC transport
// carries them as metadata; the Agent and the Session are named in the
// request itself (agentTenant, the message's context id).
func (a *kagentAPI) a2aCtx(ctx context.Context) context.Context {
	params := a2aclient.ServiceParams{
		a2a.SvcParamExtensions: {hitlExtensionURI},
	}
	if a.token != "" {
		params[authorizationMetadata] = []string{"Bearer " + a.token}
	}
	for key, values := range a.extra {
		params[key] = values
	}
	return a2aclient.AttachServiceParams(ctx, params)
}

// agentTenant is the A2A tenant of an Agent, the way the controller's
// gateway routes a call: `<namespace>/<name>`.
func agentTenant(ref *apiv1.ResourceReference) string {
	return ref.GetNamespace() + "/" + ref.GetName()
}

// currentUser is SystemService/GetCurrentUser: the claims the controller
// attributes the call to — in trusted-proxy mode what the edge put into
// x-user-id from the verified token.
func (a *kagentAPI) currentUser(ctx context.Context) (map[string]any, error) {
	resp, err := a.system.GetCurrentUser(a.callCtx(ctx), &apiv1.GetCurrentUserRequest{})
	if err != nil {
		return nil, fmt.Errorf("GetCurrentUser: %w", err)
	}
	return resp.GetClaims().AsMap(), nil
}

// principalOf is the person the controller's claims name: the email claim,
// else the subject.
func principalOf(claims map[string]any) string {
	if email, _ := claims["email"].(string); email != "" {
		return email
	}
	sub, _ := claims["sub"].(string)
	return sub
}

// version is SystemService/GetVersion: the controller's own build identity.
func (a *kagentAPI) version(ctx context.Context) (*apiv1.GetVersionResponse, error) {
	resp, err := a.system.GetVersion(a.callCtx(ctx), &apiv1.GetVersionRequest{})
	if err != nil {
		return nil, fmt.Errorf("GetVersion: %w", err)
	}
	return resp, nil
}

// substrateState is the controller's view of Substrate for one namespace:
// the WorkerPools, every ActorTemplate with its phase and golden snapshot,
// every actor with its state and worker pod. ateAPIErrors are the reads the
// controller could not make of ate-api, which it answers beside the data
// rather than as a failed call. What the portal's Substrate page shows; the
// person needs get on Substrate.
type substrateState struct {
	pools        []substratePool
	templates    []substrateTemplate
	actors       []substrateActor
	ateAPIErrors []string
}

type substratePool struct {
	namespace, name string
	replicas        int
	image           string
}

// substrateTemplate's golden is the golden snapshot worded ("golden tag
// <atespace>/<name>", empty before one exists); failure is Substrate's error when the phase is Failed.
type substrateTemplate struct {
	namespace, name, phase, golden, failure string
}

type substrateActor struct {
	id, templateNamespace, templateName, state string
	workerNamespace, workerPod, workerIP       string
}

// substrateState reads Substrate through SystemService/GetSubstrateSummary
// (pools, templates) and ListSubstrateActors (every actor, all pages), in
// every atespace: an actor's atespace need not be its template's, so the
// filter is the caller's, on the template ref.
func (a *kagentAPI) substrateState(ctx context.Context, namespace string) (substrateState, error) {
	summary, err := a.system.GetSubstrateSummary(a.callCtx(ctx), &apiv1.GetSubstrateSummaryRequest{Namespace: namespace})
	if err != nil {
		return substrateState{}, fmt.Errorf("GetSubstrateSummary: %w", err)
	}
	var state substrateState
	for _, p := range summary.GetWorkerPools() {
		state.pools = append(state.pools, poolOf(p))
	}
	for _, t := range summary.GetActorTemplates() {
		state.templates = append(state.templates, templateOf(t))
	}
	if e := summary.GetAteApiError(); e != "" {
		state.ateAPIErrors = append(state.ateAPIErrors, e)
	}
	for page, err := range a.substrateActorPages(ctx, "") {
		if err != nil {
			return substrateState{}, err
		}
		if e := page.GetAteApiError(); e != "" {
			state.ateAPIErrors = append(state.ateAPIErrors, e)
			return state, nil
		}
		for _, actor := range page.GetActors() {
			state.actors = append(state.actors, actorOf(actor))
		}
	}
	return state, nil
}

func (a *kagentAPI) substrateActorPages(ctx context.Context, atespace string) iter.Seq2[*apiv1.ListSubstrateActorsResponse, error] {
	return func(yield func(*apiv1.ListSubstrateActorsResponse, error) bool) {
		token := ""
		for range maxListPages {
			page, err := a.system.ListSubstrateActors(a.callCtx(ctx), &apiv1.ListSubstrateActorsRequest{
				Atespace: atespace,
				Page:     &apiv1.PageRequest{Limit: substratePageSize, PageToken: token},
			})
			if err != nil {
				yield(nil, fmt.Errorf("ListSubstrateActors: %w", err))
				return
			}
			if !yield(page, nil) {
				return
			}
			next := page.GetPage().GetNextPageToken()
			if next == "" {
				return
			}
			if next == token {
				yield(nil, fmt.Errorf("ListSubstrateActors: the controller answered page token %q with itself", token))
				return
			}
			token = next
		}
		yield(nil, fmt.Errorf("ListSubstrateActors: still paging after %d pages", maxListPages))
	}
}

func (a *kagentAPI) readSubstrateActor(ctx context.Context, ref *ateapi.ObjectRef) (*ateapi.Actor, error) {
	for page, err := range a.substrateActorPages(ctx, ref.GetAtespace()) {
		if err != nil {
			return nil, err
		}
		if detail := page.GetAteApiError(); detail != "" {
			return nil, fmt.Errorf("ListSubstrateActors: %s", detail)
		}
		for _, actor := range page.GetActors() {
			if actor.GetMetadata().GetAtespace() == ref.GetAtespace() && actor.GetMetadata().GetName() == ref.GetName() {
				return actor, nil
			}
		}
	}
	return nil, status.Error(codes.NotFound, "actor absent from ListSubstrateActors")
}

// poolOf reads a WorkerPool's replicas and worker image off the CR the
// controller hands back whole.
func poolOf(p *apiv1.SubstrateWorkerPool) substratePool {
	spec, _ := p.GetResource().GetValue().AsMap()["spec"].(map[string]any)
	replicas, _ := spec["replicas"].(float64)
	image, _ := spec["workerImage"].(string)
	return substratePool{namespace: p.GetRef().GetNamespace(), name: p.GetRef().GetName(), replicas: int(replicas), image: image}
}

// templatePhaseFailed is the phase of an ActorTemplate whose golden snapshot
// reported an error.
const templatePhaseFailed = "Failed"

// templateOf words an ActorTemplate's golden snapshot status as a phase:
// Failed on an error, Ready once the golden tag is set, Pending before.
func templateOf(t *ateapi.ActorTemplate) substrateTemplate {
	template := substrateTemplate{namespace: t.GetMetadata().GetAtespace(), name: t.GetMetadata().GetName(), phase: "Pending"}
	golden := t.GetStatus().GetGoldenSnapshotStatus()
	if tag := golden.GetGoldenTag(); tag != nil {
		template.phase = conditionReady
		template.golden = "golden tag " + tag.GetAtespace() + "/" + tag.GetName()
	}
	if e := golden.GetErrorMessage(); e != "" {
		template.phase = templatePhaseFailed
		template.failure = e
	}
	return template
}

// actorOf reads an actor's template, state (actorStateWorded) and worker
// assignment, the worker pod's IP in the
// cluster's primary family.
func actorOf(actor *ateapi.Actor) substrateActor {
	worker := actor.GetStatus().GetWorkerAssignment()
	var workerIP string
	if ips := worker.GetWorkerPodIps(); len(ips) > 0 {
		workerIP = ips[0]
	}
	return substrateActor{
		id: actor.GetMetadata().GetName(), templateNamespace: actor.GetActorTemplate().GetAtespace(), templateName: actor.GetActorTemplate().GetName(),
		state:           actorStateWorded(actor.GetStatus().GetState()),
		workerNamespace: worker.GetWorkerNamespace(), workerPod: worker.GetWorkerPod(), workerIP: workerIP,
	}
}

// listTemplates is AgentTemplateService/ListAgentTemplates of the kagent
// namespace: the portable halves the Agents of the roster pair with a Harness.
func (a *kagentAPI) listTemplates(ctx context.Context) ([]*apiv1.AgentTemplate, error) {
	templates, err := a.listTemplatesIn(ctx, kagentNamespace)
	if err != nil {
		return nil, fmt.Errorf("in %s: %w", kagentNamespace, err)
	}
	return templates, nil
}

// listTemplatesIn is AgentTemplateService/ListAgentTemplates of one
// namespace, or of every namespace the caller may list when ns is empty —
// listAgentsIn's twin, as klaus-gateway and the portal ask for the roster.
func (a *kagentAPI) listTemplatesIn(ctx context.Context, ns string) ([]*apiv1.AgentTemplate, error) {
	templates, err := collectPages(func(page *apiv1.PageRequest) ([]*apiv1.AgentTemplate, *apiv1.PageResponse, error) {
		resp, err := a.templates.ListAgentTemplates(a.callCtx(ctx), &apiv1.ListAgentTemplatesRequest{Namespace: ns, Page: page})
		return resp.GetAgentTemplates(), resp.GetPage(), err
	})
	if err != nil {
		return nil, fmt.Errorf("ListAgentTemplates: %w", err)
	}
	return templates, nil
}

// collectPages is every item of a paged list call, listPageLimit items a page,
// read until the controller answers no next page token; a token answered with
// itself, or a walk past maxListPages, is an error.
func collectPages[T any](list func(*apiv1.PageRequest) ([]T, *apiv1.PageResponse, error)) ([]T, error) {
	var all []T
	token := ""
	for range maxListPages {
		items, page, err := list(&apiv1.PageRequest{Limit: listPageLimit, PageToken: token})
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		next := page.GetNextPageToken()
		if next == "" {
			return all, nil
		}
		if next == token {
			return nil, fmt.Errorf("the controller answered page token %q with itself", token)
		}
		token = next
	}
	return nil, fmt.Errorf("still paging after %d pages", maxListPages)
}

// listAgents is AgentService/ListAgents of the kagent namespace, the roster
// call: every runnable definition (an AgentTemplate paired with a Harness) a
// Session can be created of.
func (a *kagentAPI) listAgents(ctx context.Context) ([]*apiv1.Agent, error) {
	agents, err := a.listAgentsIn(ctx, kagentNamespace)
	if err != nil {
		return nil, fmt.Errorf("in %s: %w", kagentNamespace, err)
	}
	return agents, nil
}

// roster is the two lists a surface joins for its roster: the Agents of the
// kagent namespace and the AgentTemplates they reference.
func (a *kagentAPI) roster(ctx context.Context) ([]*apiv1.Agent, []*apiv1.AgentTemplate, error) {
	agents, err := a.listAgents(ctx)
	if err != nil {
		return nil, nil, err
	}
	templates, err := a.listTemplates(ctx)
	if err != nil {
		return nil, nil, err
	}
	return agents, templates, nil
}

// agentListing is what a surface reads off one listed Agent: the technical
// name, the AgentTemplate and the Harness it pairs (empty for one written
// inline), the display name and icon from the chart's annotations, and why
// the Agent cannot start a conversation (empty for a selectable one), the
// roster entry of klaus-gateway and the portal.
type agentListing struct {
	Name, Namespace, Template, Harness, DisplayName, IconURL, Description, Unavailable string
}

// ref is the reference of the listed Agent, in its own namespace: the Agent
// a Session of it is created of.
func (l agentListing) ref() *apiv1.ResourceReference {
	return &apiv1.ResourceReference{Namespace: l.Namespace, Name: l.Name}
}

// qualifiedName is the Agent as the roster names it: `<namespace>/<name>`.
func (l agentListing) qualifiedName() string {
	return l.Namespace + "/" + l.Name
}

// listingOf derives the roster entry from a listed Agent: the references
// from its spec, the annotations from its metadata (the AgentTemplate's when
// the Agent carries none — its spec.template.ref is a local reference, so the
// template of that name in the Agent's own namespace), the readiness from
// its status. An Agent is selectable once it has a
// latestSuccessfulRevision: kagent starts new conversations on that revision
// while a newer one prepares (Ready=False, ActorTemplatePending), as the
// kagent UI does; one without falls back to Ready=True.
func listingOf(agent *apiv1.Agent, templates map[templateKey]*apiv1.AgentTemplate) agentListing {
	resource := agent.GetResource().GetValue().AsMap()
	spec := nestedMap(resource, crSpec)
	l := agentListing{
		Name:      agent.GetRef().GetName(),
		Namespace: agent.GetRef().GetNamespace(),
		Template:  stringOf(nestedMap(nestedMap(spec, agentTemplateKey), templateRefKey)[nameKey]),
		Harness:   stringOf(nestedMap(spec, "harnessRef")[nameKey]),
	}
	annotations, _ := nestedMap(resource, crMetadata)["annotations"].(map[string]any)
	l.DisplayName = stringOf(annotations[displayNameAnnotation])
	l.IconURL = stringOf(annotations[iconURLAnnotation])
	if template := templates[templateKey{namespace: l.Namespace, name: l.Template}]; template != nil {
		l.Description = template.GetDescription()
		templateAnnotations := nestedMap(nestedMap(template.GetResource().GetValue().AsMap(), crMetadata), "annotations")
		if l.DisplayName == "" {
			l.DisplayName = stringOf(templateAnnotations[displayNameAnnotation])
		}
		if l.IconURL == "" {
			l.IconURL = stringOf(templateAnnotations[iconURLAnnotation])
		}
	}
	if l.Description == "" {
		l.Description = stringOf(nestedMap(spec, "template")[descriptionKey])
	}
	status := nestedMap(resource, crStatus)
	if stringOf(status[latestSuccessfulRevisionKey]) != "" {
		return l
	}
	conditions, _ := status[crConditions].([]any)
	if ready, reason := readyConditionOf(conditions); !ready {
		l.Unavailable = fmt.Sprintf("Agent %s has not compiled a ready revision: %s", l.Name, reason)
	}
	return l
}

// templateKey is a listed AgentTemplate's namespace and name.
type templateKey struct {
	namespace, name string
}

// templatesByRef indexes listed AgentTemplates by namespace and name, so a
// roster of several namespaces pairs each Agent with the template of its own
// namespace only.
func templatesByRef(templates []*apiv1.AgentTemplate) map[templateKey]*apiv1.AgentTemplate {
	byRef := make(map[templateKey]*apiv1.AgentTemplate, len(templates))
	for _, t := range templates {
		byRef[templateKey{namespace: t.GetRef().GetNamespace(), name: t.GetRef().GetName()}] = t
	}
	return byRef
}

// readyConditionOf reads the Ready condition of an Agent's
// status.conditions: true, or false with the reason.
func readyConditionOf(conditions []any) (bool, string) {
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok || stringOf(cond[fieldTypeKey]) != conditionReady {
			continue
		}
		if stringOf(cond[crStatus]) == conditionTrue {
			return true, ""
		}
		reason := stringOf(cond["message"])
		if reason == "" {
			reason = stringOf(cond["reason"])
		}
		return false, reason
	}
	return false, "no Ready condition reported yet"
}

func nestedMap(m map[string]any, key string) map[string]any {
	v, _ := m[key].(map[string]any)
	return v
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

// agentRef is the reference of an Agent of the kagent namespace.
func agentRef(name string) *apiv1.ResourceReference {
	return &apiv1.ResourceReference{Namespace: kagentNamespace, Name: name}
}

// createSession is createSessionOf for an Agent of the kagent namespace.
func (a *kagentAPI) createSession(ctx context.Context, agent, requestID string) (*apiv1.Session, error) {
	return a.createSessionOf(ctx, agentRef(agent), requestID)
}

// createSessionOf is SessionService/CreateSession for the person: one
// conversation of the Agent, keyed by requestID. The controller's create is
// idempotent per (creator, request_id), so a retried first turn gets the
// same session back. An Agent whose golden snapshot is still being taken
// answers FailedPrecondition; that is waited through, bounded. Returns once
// the session is READY (or SUSPENDED: a resumable conversation).
func (a *kagentAPI) createSessionOf(ctx context.Context, agent *apiv1.ResourceReference, requestID string) (*apiv1.Session, error) {
	return a.createSessionWith(ctx, &apiv1.CreateSessionRequest{Agent: agent, RequestId: requestID})
}

// createSessionWith is createSessionOf for a request of the caller's own,
// such as one that names a workspace volume and carries its grant.
func (a *kagentAPI) createSessionWith(ctx context.Context, req *apiv1.CreateSessionRequest) (*apiv1.Session, error) {
	agent := req.GetAgent()
	var resp *apiv1.CreateSessionResponse
	var err error
	created := waitFor(int(agentRevisionTimeout/pollInterval), pollInterval, func() bool {
		resp, err = a.sessions.CreateSession(a.callCtx(ctx), req)
		return status.Code(err) != codes.FailedPrecondition
	})
	if err != nil {
		return nil, fmt.Errorf("creating a Session of Agent %s: %w", agentTenant(agent), err)
	}
	if !created {
		return nil, fmt.Errorf("agent %s has no successful revision after %s (the controller keeps answering FailedPrecondition)", agent.GetName(), agentRevisionTimeout)
	}
	session := resp.GetSession()
	if session.GetId() == "" {
		return nil, fmt.Errorf("CreateSession of %s answered without an id", agent.GetName())
	}
	return a.awaitSessionReady(ctx, session)
}

// awaitSessionReady polls the session until it is READY or SUSPENDED (a
// conversation gives its worker back between turns; the next send resumes
// it), FAILED, or the deadline passes. The common case returns at once.
func (a *kagentAPI) awaitSessionReady(ctx context.Context, session *apiv1.Session) (*apiv1.Session, error) {
	deadline := time.Now().Add(sessionReadyTimeout)
	for {
		switch session.GetState() {
		case apiv1.RuntimeState_RUNTIME_STATE_READY, apiv1.RuntimeState_RUNTIME_STATE_SUSPENDED:
			return session, nil
		case apiv1.RuntimeState_RUNTIME_STATE_FAILED:
			return session, fmt.Errorf("session %s failed: %s %s", session.GetId(), session.GetFailure().GetReason(), session.GetFailure().GetMessage())
		case apiv1.RuntimeState_RUNTIME_STATE_DELETING, apiv1.RuntimeState_RUNTIME_STATE_DELETED:
			return session, fmt.Errorf("session %s is %s", session.GetId(), sessionState(session))
		}
		if time.Now().After(deadline) {
			return session, fmt.Errorf("session %s is still %s after %s", session.GetId(), sessionState(session), sessionReadyTimeout)
		}
		select {
		case <-ctx.Done():
			return session, ctx.Err()
		case <-time.After(pollInterval):
		}
		next, err := a.getSession(ctx, session.GetId())
		if err != nil {
			return session, err
		}
		session = next
	}
}

// sessionState is the state the way the evidence quotes it (READY, not
// RUNTIME_STATE_READY).
func sessionState(session *apiv1.Session) string {
	return strings.TrimPrefix(session.GetState().String(), "RUNTIME_STATE_")
}

// getSession is SessionService/GetSession.
func (a *kagentAPI) getSession(ctx context.Context, id string) (*apiv1.Session, error) {
	resp, err := a.sessions.GetSession(a.callCtx(ctx), &apiv1.GetSessionRequest{SessionId: id})
	if err != nil {
		return nil, fmt.Errorf("GetSession %s: %w", id, err)
	}
	return resp.GetSession(), nil
}

// listPageLimit is the largest page the controller's list calls validate
// (page.limit 0..100).
const listPageLimit = 100

// listSessions is SessionService/ListSessions for the person: the sessions
// the controller keeps for them (creator-scoped), every page.
func (a *kagentAPI) listSessions(ctx context.Context) ([]*apiv1.Session, error) {
	return a.listSessionsOf(ctx, nil)
}

// listSessionsOf is the listing narrowed to one Agent's conversations of the
// caller (nil: all of them), every page.
func (a *kagentAPI) listSessionsOf(ctx context.Context, agent *apiv1.ResourceReference) ([]*apiv1.Session, error) {
	var all []*apiv1.Session
	page := &apiv1.PageRequest{Limit: listPageLimit}
	for {
		resp, err := a.sessions.ListSessions(a.callCtx(ctx), &apiv1.ListSessionsRequest{Page: page, Agent: agent})
		if err != nil {
			return nil, fmt.Errorf("ListSessions: %w", err)
		}
		all = append(all, resp.GetSessions()...)
		if resp.GetPage().GetNextPageToken() == "" {
			return all, nil
		}
		page = &apiv1.PageRequest{Limit: listPageLimit, PageToken: resp.GetPage().GetNextPageToken()}
	}
}

// idleSuspendTimeout bounds the wait for kagent's idle settlement to
// suspend a session's actor after its last turn: the settlement starts at the
// turn's task boundary, the suspend writes the actor's snapshot.
var idleSuspendTimeout = 3 * time.Minute

// actorHostSuffix ends the A2A authority kagent records for a session's
// actor: <actor>.<atespace>.<suffix>.
const actorHostSuffix = ".actors.resources.substrate.ate.dev"

// sessionActor is the Substrate actor that runs the session, read off the A2A
// authority kagent records for it.
func sessionActor(session *apiv1.Session) (*ateapi.ObjectRef, error) {
	authority := session.GetA2AAuthority()
	name, ok := strings.CutSuffix(authority, actorHostSuffix)
	actor, atespace, dotted := strings.Cut(name, ".")
	if !ok || !dotted || actor == "" || atespace == "" || strings.Contains(atespace, ".") {
		return nil, fmt.Errorf("session %s names no Substrate actor: A2A authority %q", session.GetId(), authority)
	}
	return &ateapi.ObjectRef{Atespace: atespace, Name: actor}, nil
}

// awaitIdleSuspended waits for the Session's actor to settle into SUSPENDED
// and verifies that the Session can still be resumed.
func (a *kagentAPI) awaitIdleSuspended(ctx context.Context, id string) (*apiv1.Session, error) {
	session, err := a.getSession(ctx, id)
	if err != nil {
		return nil, err
	}
	ref, err := sessionActor(session)
	if err != nil {
		return session, err
	}
	actor, err := awaitActorState(ctx, a.readSubstrateActor, ref, ateapi.ActorState_ACTOR_STATE_SUSPENDED, idleSuspendTimeout, pollInterval)
	if err != nil {
		return session, fmt.Errorf("session %s: %w", id, err)
	}
	if session, err = a.getSession(ctx, id); err != nil {
		return nil, err
	}
	switch session.GetState() {
	case apiv1.RuntimeState_RUNTIME_STATE_READY, apiv1.RuntimeState_RUNTIME_STATE_SUSPENDED:
		note("session %s (%s): actor %s/%s is %s via kagent ListSubstrateActors", id, sessionState(session), ref.GetAtespace(), ref.GetName(), actorStateWorded(actor.GetStatus().GetState()))
		return session, nil
	}
	return session, fmt.Errorf("session %s is %s once its actor %s/%s is suspended, want READY", id, sessionState(session), ref.GetAtespace(), ref.GetName())
}

// awaitActorState polls the actor inventory until the actor is in the state, every
// interval, bounded by timeout; a crashed actor ends the wait. Returns the
// actor as last read.
func awaitActorState(ctx context.Context, read func(context.Context, *ateapi.ObjectRef) (*ateapi.Actor, error), ref *ateapi.ObjectRef, want ateapi.ActorState, timeout, interval time.Duration) (*ateapi.Actor, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	deadline := time.Now().Add(timeout)
	var actor *ateapi.Actor
	var readErr error
	for {
		actor, readErr = read(ctx, ref)
		switch status.Code(readErr) {
		case codes.PermissionDenied, codes.Unauthenticated, codes.Unimplemented:
			return nil, fmt.Errorf("reading actor %s/%s: %w", ref.GetAtespace(), ref.GetName(), readErr)
		}
		state := actor.GetStatus().GetState()
		switch {
		case readErr == nil && state == want:
			return actor, nil
		case readErr == nil && state == ateapi.ActorState_ACTOR_STATE_CRASHED:
			return actor, fmt.Errorf("actor %s/%s crashed: %s", ref.GetAtespace(), ref.GetName(), actor.GetStatus().GetCrash().GetMessage())
		}
		if !time.Now().Add(interval).Before(deadline) {
			last := actorStateWorded(state)
			if readErr != nil {
				last = readErr.Error()
			}
			return actor, fmt.Errorf("actor %s/%s is not %s after %s (last: %s)", ref.GetAtespace(), ref.GetName(), actorStateWorded(want), timeout, last)
		}
		select {
		case <-ctx.Done():
			return actor, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// actorStateWorded is an ActorState without its enum prefix: SUSPENDED.
func actorStateWorded(state ateapi.ActorState) string {
	return strings.TrimPrefix(state.String(), "ACTOR_STATE_")
}

// deleteSession is SessionService/DeleteSession; a session that is already
// gone is success. A session whose runtime cleanup or lifecycle work is still
// running answers FailedPrecondition, and a connection the gateway closed
// while it sat idle answers Unavailable: the delete is idempotent, so both
// are retried until sessionSettleTimeout.
func (a *kagentAPI) deleteSession(ctx context.Context, id string) error {
	return untilSettled(ctx, "DeleteSession", id, sessionSettleTimeout, deleteRetryable, func() error {
		_, err := a.sessions.DeleteSession(a.callCtx(ctx), &apiv1.DeleteSessionRequest{SessionId: id})
		if status.Code(err) == codes.NotFound {
			return nil
		}
		return err
	})
}

func isFailedPrecondition(err error) bool {
	return status.Code(err) == codes.FailedPrecondition
}

// deleteRetryable is a DeleteSession answer worth another attempt: the
// Session not yet settled, or the connection gone (Unavailable).
func deleteRetryable(err error) bool {
	return isFailedPrecondition(err) || status.Code(err) == codes.Unavailable
}

// untilSettled runs call on the session until it answers anything settling
// does not match, retrying with a pause growing from sessionSettleBackoff to
// sessionSettleMaxBackoff, bounded by timeout; the wait is noted once, with
// the answer that started it. The error names the method and the session,
// and, when the bound or the context ends the wait, the attempts and the
// last answer.
func untilSettled(ctx context.Context, method, id string, timeout time.Duration, settling func(error) bool, call func() error) error {
	deadline := time.Now().Add(timeout)
	pause := sessionSettleBackoff
	for attempt := 1; ; attempt++ {
		err := call()
		if err == nil {
			return nil
		}
		if !settling(err) {
			return fmt.Errorf("%s %s: %w", method, id, err)
		}
		if !time.Now().Add(pause).Before(deadline) {
			return fmt.Errorf("%s %s: no final answer within %s (%d attempts), last answer: %w", method, id, timeout, attempt, err)
		}
		if attempt == 1 {
			note("%s %s: %v; retrying for up to %s", method, id, err, timeout)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s %s: %w after %d attempts, last answer: %w", method, id, ctx.Err(), attempt, err)
		case <-time.After(pause):
		}
		pause = min(2*pause, sessionSettleMaxBackoff)
	}
}

// stream is lf.a2a.v1.A2AService/SendStreamingMessage on the session and
// yields the task's events as the SDK types. A message without a TaskID
// starts a new task in the session (its context id is the session's; the
// controller rejects any other value); one carrying the id of a paused task
// resumes it and names no context of its own.
func (a *kagentAPI) stream(ctx context.Context, session *apiv1.Session, msg *a2a.Message) iter.Seq2[a2a.Event, error] {
	if msg.TaskID == "" {
		msg.ContextID = session.GetContextId()
	}
	return a.a2a.SendStreamingMessage(a.a2aCtx(ctx), &a2a.SendMessageRequest{Tenant: agentTenant(session.GetAgent().GetRef()), Message: msg})
}

// getTask is A2AService/GetTask on the session's Agent.
func (a *kagentAPI) getTask(ctx context.Context, session *apiv1.Session, taskID a2a.TaskID) (*a2a.Task, error) {
	task, err := a.a2a.GetTask(a.a2aCtx(ctx), &a2a.GetTaskRequest{Tenant: agentTenant(session.GetAgent().GetRef()), ID: taskID})
	if err != nil {
		return nil, fmt.Errorf("GetTask %s: %w", taskID, err)
	}
	return task, nil
}

// fullTask is getTask with the task's whole history.
func (a *kagentAPI) fullTask(ctx context.Context, session *apiv1.Session, taskID a2a.TaskID) (*a2a.Task, error) {
	history := fullTaskHistory
	task, err := a.a2a.GetTask(a.a2aCtx(ctx), &a2a.GetTaskRequest{Tenant: agentTenant(session.GetAgent().GetRef()), ID: taskID, HistoryLength: &history})
	if err != nil {
		return nil, fmt.Errorf("GetTask %s: %w", taskID, err)
	}
	return task, nil
}

// fullTaskHistory is the history length fullTask asks for: more messages
// than a proof's turn produces.
const fullTaskHistory = 1000

// listTasks is A2AService/ListTasks narrowed to the session (its context
// id): its tasks, one page of up to 100 (a proof's session has a handful).
func (a *kagentAPI) listTasks(ctx context.Context, session *apiv1.Session) ([]*a2a.Task, error) {
	resp, err := a.a2a.ListTasks(a.a2aCtx(ctx), &a2a.ListTasksRequest{Tenant: agentTenant(session.GetAgent().GetRef()), ContextID: session.GetContextId(), PageSize: listPageLimit})
	if err != nil {
		return nil, fmt.Errorf("ListTasks: %w", err)
	}
	return resp.Tasks, nil
}

// cancelTask is A2AService/CancelTask on the session's Agent: the controller
// stops the task server-side and answers its final state.
func (a *kagentAPI) cancelTask(ctx context.Context, session *apiv1.Session, taskID a2a.TaskID) (*a2a.Task, error) {
	task, err := a.a2a.CancelTask(a.a2aCtx(ctx), &a2a.CancelTaskRequest{Tenant: agentTenant(session.GetAgent().GetRef()), ID: taskID})
	if err != nil {
		return nil, fmt.Errorf("CancelTask %s: %w", taskID, err)
	}
	return task, nil
}

// userMessage is one user turn: a text part, no context id (the controller's).
func userMessage(prompt string) *a2a.Message {
	return a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(prompt))
}

// turn is what one streamed A2A turn produced, folded from its events.
type turn struct {
	taskID    a2a.TaskID
	contextID string
	// states are the task states the stream reported, in order — SUBMITTED,
	// WORKING, …, the one the stream ended on.
	states []a2a.TaskState
	// artifacts are the artifacts' text so far, in the order first seen
	// (an appended chunk joins its artifact's text).
	artifactOrder []a2a.ArtifactID
	artifactText  map[a2a.ArtifactID]string
	// statusText is the text of the status message the stream ended on: the
	// agent's hint on a pause, its words on a failure; statusMeta is that
	// message's metadata. finalMeta is the metadata of the update or the
	// task that ended the turn (the task's usage, for one).
	statusText string
	statusMeta map[string]any
	finalMeta  map[string]any
	// notices are the texts of the status messages the turn reported while
	// working, in order: a runtime's word before the answer, such as the
	// workspace setup's.
	notices []string
	// tools are the results of the tools the turn ran, in order: the
	// harness's function_response artifacts, each once however often its
	// artifact is delivered (streamed, then on the task); toolsSeen holds
	// the results read.
	tools     []harnessToolResult
	toolsSeen map[harnessToolResult]bool
	// approval is the tool_approval_request the task paused on at
	// input-required, nil otherwise.
	approval *toolApprovalRequest
	// signIn is the url_elicitation_request the task paused on at
	// input-required: an MCP server's sign-in link, nil otherwise.
	signIn *urlElicitationRequest
	// message is set for a bare Message answer (no task).
	message *a2a.Message
	events  int
}

// state is the task state the stream ended on (unspecified before any).
func (t *turn) state() a2a.TaskState {
	if len(t.states) == 0 {
		return a2a.TaskStateUnspecified
	}
	return t.states[len(t.states)-1]
}

// text is the agent's answer: the artifacts' text parts in order, then the
// terminal status message's, or a bare Message's parts.
func (t *turn) text() string {
	if t.message != nil {
		return partsText(t.message.Parts)
	}
	texts := make([]string, 0, len(t.artifactOrder)+1)
	for _, id := range t.artifactOrder {
		if s := t.artifactText[id]; s != "" {
			texts = append(texts, s)
		}
	}
	if t.statusText != "" && !slices.Contains(texts, t.statusText) {
		texts = append(texts, t.statusText)
	}
	return strings.TrimSpace(strings.Join(texts, "\n"))
}

// observe folds one event in.
func (t *turn) observe(ev a2a.Event) {
	t.events++
	switch e := ev.(type) {
	case *a2a.Task:
		t.taskID, t.contextID = e.ID, e.ContextID
		for _, artifact := range e.Artifacts {
			t.addArtifact(artifact, false)
		}
		t.setStatus(e.Status)
		if e.Status.State.Terminal() {
			t.finalMeta = e.Metadata
		}
	case *a2a.TaskStatusUpdateEvent:
		t.taskID, t.contextID = e.TaskID, e.ContextID
		t.setStatus(e.Status)
		if e.Status.State.Terminal() {
			t.finalMeta = e.Metadata
		}
	case *a2a.TaskArtifactUpdateEvent:
		t.taskID, t.contextID = e.TaskID, e.ContextID
		t.addArtifact(e.Artifact, e.Append)
	case *a2a.Message:
		t.message = e
	}
}

// waitsForPerson reports whether a task is in one of A2A's interrupted states:
// kagent reports a tool approval at input-required and a URL elicitation at
// auth-required.
func waitsForPerson(state a2a.TaskState) bool {
	return state == a2a.TaskStateInputRequired || state == a2a.TaskStateAuthRequired
}

func (t *turn) setStatus(s a2a.TaskStatus) {
	t.states = append(t.states, s.State)
	t.approval, t.signIn = nil, nil
	switch {
	case waitsForPerson(s.State):
		t.approval = parseToolApprovalRequest(s.Message)
		t.signIn = parseURLElicitationRequest(s.Message)
		t.statusText = messageText(s.Message)
	case s.State.Terminal():
		t.statusText = messageText(s.Message)
		if s.Message != nil {
			t.statusMeta = s.Message.Metadata
		}
	default:
		if text := messageText(s.Message); text != "" {
			t.notices = append(t.notices, text)
		}
	}
}

func (t *turn) addArtifact(artifact *a2a.Artifact, appendChunk bool) {
	if artifact == nil {
		return
	}
	if t.artifactText == nil {
		t.artifactText = map[a2a.ArtifactID]string{}
	}
	if _, seen := t.artifactText[artifact.ID]; !seen {
		t.artifactOrder = append(t.artifactOrder, artifact.ID)
	}
	for _, r := range toolResults(artifact.Parts) {
		if t.toolsSeen[r] {
			continue
		}
		if t.toolsSeen == nil {
			t.toolsSeen = map[harnessToolResult]bool{}
		}
		t.toolsSeen[r] = true
		t.tools = append(t.tools, r)
	}
	text := partsText(artifact.Parts)
	if appendChunk {
		t.artifactText[artifact.ID] += text
		return
	}
	t.artifactText[artifact.ID] = text
}

// statesString is the states the way the evidence quotes them:
// `submitted → working → completed`.
func (t *turn) statesString() string {
	names := make([]string, 0, len(t.states))
	for _, s := range t.states {
		names = append(names, stateName(s))
	}
	return strings.Join(names, " → ")
}

// stateName is a task state the way the evidence quotes it (canceled, not
// TASK_STATE_CANCELED).
func stateName(s a2a.TaskState) string {
	return strings.ToLower(strings.TrimPrefix(string(s), "TASK_STATE_"))
}

// messageText is the text of a message's text parts, "" for no message.
func messageText(msg *a2a.Message) string {
	if msg == nil {
		return ""
	}
	return partsText(msg.Parts)
}

// partsText joins the text parts of a message or artifact (a data part — a
// tool call, a tool result — carries no text and is skipped).
func partsText(parts a2a.ContentParts) string {
	var texts []string
	for _, part := range parts {
		if text := part.Text(); text != "" {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "")
}

// harnessToolResult is one tool's result as the harness reports it: the tool's
// name (command_execution for a shell command, <server>.<tool> for an MCP
// tool on codex) and its output, a command's output or the result's JSON;
// id is the call's, "" where the harness gives none (codex numbers its
// items per turn, so an id alone does not tell two results apart).
type harnessToolResult struct {
	id, name, output string
}

// toolActivityTypeKeys are the part metadata a harness types its tool
// activity with (the kagent line's key, then upstream's);
// functionResponseType is a tool's result.
var toolActivityTypeKeys = []string{"kagent.dev/a2a/part-type", "kagent_type"}

const functionResponseType = "function_response"

// toolActivityType is the type a harness gave a part, "" for none.
func toolActivityType(part *a2a.Part) string {
	for _, key := range toolActivityTypeKeys {
		if kind := stringOf(part.Metadata[key]); kind != "" {
			return kind
		}
	}
	return ""
}

// toolResults reads the tool results among an artifact's parts: data parts
// typed function_response, carrying {id, name, response: {result}}.
func toolResults(parts a2a.ContentParts) []harnessToolResult {
	var results []harnessToolResult
	for _, part := range parts {
		if part == nil || toolActivityType(part) != functionResponseType {
			continue
		}
		data, ok := part.Data().(map[string]any)
		if !ok {
			continue
		}
		response, _ := data["response"].(map[string]any)
		results = append(results, harnessToolResult{id: stringOf(data["id"]), name: stringOf(data["name"]), output: toolOutput(response["result"])})
	}
	return results
}

// toolOutput words a tool's result: a shell command's output where the
// harness reports one (claude's result text, codex's output, or the text
// parts of omp's content), the result as JSON otherwise.
func toolOutput(result any) string {
	if text, ok := result.(string); ok {
		return text
	}
	if fields, ok := result.(map[string]any); ok {
		if output, ok := fields["output"].(string); ok {
			return output
		}
		if parts, ok := fields[toolResultContent].([]any); ok {
			var texts []string
			for _, part := range parts {
				if p, ok := part.(map[string]any); ok && p[fieldTypeKey] == toolResultText {
					if text, ok := p[toolResultText].(string); ok {
						texts = append(texts, text)
					}
				}
			}
			if len(texts) > 0 {
				return strings.Join(texts, "\n")
			}
		}
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return ""
	}
	return string(raw)
}

// toolOutputs joins the outputs of the turn's tools, one per line.
func (t *turn) toolOutputs() string {
	outputs := make([]string, 0, len(t.tools))
	for _, tool := range t.tools {
		outputs = append(outputs, tool.output)
	}
	return strings.Join(outputs, "\n")
}

// turn drives one streamed turn on the session to the end of its stream
// and folds what it said. The state it ended on is the caller's to judge: a
// completed task is an answer, input-required a pause the caller decides on.
func (a *kagentAPI) turn(ctx context.Context, session *apiv1.Session, msg *a2a.Message) (*turn, error) {
	t := &turn{}
	for ev, err := range a.stream(ctx, session, msg) {
		if err != nil {
			return t, fmt.Errorf("SendStreamingMessage on %s: %w", session.GetId(), err)
		}
		if a.events != nil {
			if line, err := json.Marshal(ev); err == nil {
				_, _ = fmt.Fprintf(a.events, "%s\n", line)
			}
		}
		t.observe(ev)
	}
	return t, nil
}

// usageExtensionURI is kagent's task usage A2A extension: the task's token
// usage over its whole lifetime, in the metadata of its terminal status
// update. Harnesses report no cost.
const usageExtensionURI = "https://kagent.dev/extensions/usage/v1"

// tokenCounts is the extension's tally: CachedInputTokens is part of
// InputTokens, OutputTokens excludes ReasoningTokens, TotalTokens is the
// provider's total where it reports one.
type tokenCounts struct {
	InputTokens       int64 `json:"inputTokens"`
	OutputTokens      int64 `json:"outputTokens"`
	ReasoningTokens   int64 `json:"reasoningTokens"`
	CachedInputTokens int64 `json:"cachedInputTokens"`
	TotalTokens       int64 `json:"totalTokens"`
}

// taskUsage is the extension's payload: the task's totals and each model's
// share of them.
type taskUsage struct {
	tokenCounts
	Models []modelUsage `json:"models,omitempty"`
}

type modelUsage struct {
	Model string `json:"model"`
	tokenCounts
}

// usageOf decodes the extension's payload from a terminal status update's
// metadata; false where there is none or it does not decode.
func usageOf(metadata map[string]any) (taskUsage, bool) {
	raw, ok := metadata[usageExtensionURI].(map[string]any)
	if !ok {
		return taskUsage{}, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return taskUsage{}, false
	}
	var usage taskUsage
	if err := json.Unmarshal(encoded, &usage); err != nil {
		return taskUsage{}, false
	}
	return usage, true
}

// hitlTool is one tool invocation awaiting the person's decision.
type hitlTool struct {
	ID     string         `json:"id"`
	CallID string         `json:"call_id"`
	Name   string         `json:"name"`
	Args   map[string]any `json:"args"`
}

// toolApprovalRequest is the HITL payload of a task paused at
// input-required on one or more tool calls that need approval.
type toolApprovalRequest struct {
	Type   string     `json:"type"`
	Hint   string     `json:"hint,omitempty"`
	Tools  []hitlTool `json:"tools"`
	Nested *struct {
		Tools []hitlTool `json:"tools"`
	} `json:"nested,omitempty"`
}

// decidedTools are the tools a decision covers: a nested child's when the
// request was propagated from a sub-agent, the request's own otherwise.
func (r *toolApprovalRequest) decidedTools() []hitlTool {
	if r.Nested != nil {
		return r.Nested.Tools
	}
	return r.Tools
}

// toolNames names the tools awaiting the decision.
func (r *toolApprovalRequest) toolNames() []string {
	var names []string
	for _, tool := range r.decidedTools() {
		names = append(names, tool.Name)
	}
	return names
}

// toolApproval is one decision, toolApprovalResponse the answer to a request:
// exactly one decision per requested tool.
type toolApproval struct {
	ID              string `json:"id"`
	Approved        bool   `json:"approved"`
	RejectionReason string `json:"rejection_reason,omitempty"`
}

type toolApprovalResponse struct {
	Type      string         `json:"type"`
	Approvals []toolApproval `json:"approvals"`
}

// parseToolApprovalRequest reads the tool_approval_request a paused task's
// status message carries under the extension URI in its metadata; nil for a
// message without one (a plain-text prompt, an ask_user question, a runtime
// that did not activate the extension).
func parseToolApprovalRequest(msg *a2a.Message) *toolApprovalRequest {
	if msg == nil || !slices.Contains(msg.Extensions, hitlExtensionURI) {
		return nil
	}
	raw, ok := msg.Metadata[hitlExtensionURI].(map[string]any)
	if !ok || stringOf(raw[fieldTypeKey]) != hitlTypeToolApprovalRequest {
		return nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var req toolApprovalRequest
	if err := json.Unmarshal(encoded, &req); err != nil || len(req.decidedTools()) == 0 {
		return nil
	}
	return &req
}

// urlElicitationRequest is the HITL payload of a task paused at
// input-required on an MCP server's URL elicitation: the person opens URL,
// such as muster's sign-in link, then the task resumes.
type urlElicitationRequest struct {
	ID      string `json:"id"`
	Server  string `json:"server"`
	Message string `json:"message"`
	URL     string `json:"url"`
}

// The URL elicitation's payload types and the actions that answer it.
const (
	hitlTypeURLElicitationRequest  = "url_elicitation_request"
	hitlTypeURLElicitationResponse = "url_elicitation_response"
	signInAccept                   = "accept"
	signInDecline                  = "decline"
)

// parseURLElicitationRequest reads the url_elicitation_request a status
// message carries under the HITL extension; nil without one.
func parseURLElicitationRequest(msg *a2a.Message) *urlElicitationRequest {
	if msg == nil || !slices.Contains(msg.Extensions, hitlExtensionURI) {
		return nil
	}
	raw, ok := msg.Metadata[hitlExtensionURI].(map[string]any)
	if !ok || stringOf(raw[fieldTypeKey]) != hitlTypeURLElicitationRequest {
		return nil
	}
	req := &urlElicitationRequest{ID: stringOf(raw["id"]), Server: stringOf(raw["server"]), Message: stringOf(raw["message"]), URL: stringOf(raw["url"])}
	if req.ID == "" || req.URL == "" {
		return nil
	}
	return req
}

// answerSignIn resumes a task paused on a url_elicitation_request with
// action (signInAccept: the person signed in; signInDecline) and folds the
// resumed stream. The text part is the transcript's line.
func (a *kagentAPI) answerSignIn(ctx context.Context, session *apiv1.Session, paused *turn, action string) (*turn, error) {
	if paused.signIn == nil {
		return nil, fmt.Errorf("task %s carries no url_elicitation_request to answer (state %s)", paused.taskID, stateName(paused.state()))
	}
	text := "I've signed in."
	if action != signInAccept {
		text = "Not now."
	}
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))
	msg.TaskID = paused.taskID
	msg.SetMeta(hitlExtensionURI, map[string]any{fieldTypeKey: hitlTypeURLElicitationResponse, "id": paused.signIn.ID, "action": action})
	msg.Extensions = append(msg.Extensions, hitlExtensionURI)
	return a.turn(ctx, session, msg)
}

// decisionMessage answers a paused task's tool_approval_request the way
// kagent's UI does: a user message on the paused task, the extension
// declared, under its URI one approval per requested tool — all approved,
// or all rejected with the reason — so the task resumes in place, and as
// its one text part the transcript line of the same choices ("Approved:
// <tool>", "Rejected: <tool>" with a "Reason:" line): the A2A server
// requires a part, and the conversation reads as what happened.
func decisionMessage(taskID a2a.TaskID, req *toolApprovalRequest, approve bool, reason string) (*a2a.Message, error) {
	response := toolApprovalResponse{Type: hitlTypeToolApprovalResponse}
	var lines []string
	for _, tool := range req.decidedTools() {
		approval := toolApproval{ID: tool.ID, Approved: approve}
		line := "Approved: " + tool.Name
		if !approve {
			approval.RejectionReason = reason
			line = "Rejected: " + tool.Name
			if reason != "" {
				line += "\nReason: " + reason
			}
		}
		response.Approvals = append(response.Approvals, approval)
		lines = append(lines, line)
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if err := json.Unmarshal(encoded, &raw); err != nil {
		return nil, err
	}
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(strings.Join(lines, "\n")))
	msg.TaskID = taskID
	msg.SetMeta(hitlExtensionURI, raw)
	msg.Extensions = append(msg.Extensions, hitlExtensionURI)
	return msg, nil
}

// decide resumes a task paused on a tool_approval_request with the decision
// and folds the resumed stream.
func (a *kagentAPI) decide(ctx context.Context, session *apiv1.Session, paused *turn, approve bool, reason string) (*turn, error) {
	if paused.approval == nil {
		return nil, fmt.Errorf("task %s carries no tool_approval_request to decide on (state %s)", paused.taskID, stateName(paused.state()))
	}
	msg, err := decisionMessage(paused.taskID, paused.approval, approve, reason)
	if err != nil {
		return nil, err
	}
	return a.turn(ctx, session, msg)
}

// isUnauthenticated reports whether the edge refused the call for want of a
// token: the gRPC status on a kagent service call, the A2A error the SDK
// maps it to on an A2A call.
func isUnauthenticated(err error) bool {
	return status.Code(err) == codes.Unauthenticated || errors.Is(err, a2a.ErrUnauthenticated)
}

// errTurnPaused says a shared proof's turn paused for a decision it does not
// take: its agents bind no tool that requires approval, so a pause is a
// finding.
var errTurnPaused = errors.New("the turn paused for the person")

// completedText is the answer of a turn that ended completed; any other end
// is an error naming the state and what the agent said.
func (t *turn) completedText() (string, error) {
	switch {
	case t.message != nil:
		return t.text(), nil
	case t.state() == a2a.TaskStateCompleted:
		return t.text(), nil
	case waitsForPerson(t.state()):
		tools := "no tools named"
		if t.approval != nil {
			tools = strings.Join(t.approval.toolNames(), ", ")
		}
		return "", fmt.Errorf("%w on task %s (%s): %s", errTurnPaused, t.taskID, tools, excerpt(t.statusText, 200))
	case len(t.states) == 0:
		return "", fmt.Errorf("the stream ended without a task or a message (%d events)", t.events)
	default:
		return "", fmt.Errorf("the task ended %s (%s): %s", stateName(t.state()), t.statesString(), excerpt(t.text(), 300))
	}
}

// agentTurnAs sends one turn to the agent as the person whose Dex id_token is
// given — the way Swarmgeist and the portal drive a message: a Session of the
// Agent created for the person and deleted afterwards, one
// SendStreamingMessage carrying the person's bearer and the HITL extension
// request, the answer consumed as a stream — and returns the agent's text.
// Shared steps of the proofs call this one; a turn that pauses for a
// decision is an error (their agents bind nothing that requires approval).
func agentTurnAs(cfg *config.Config, name, token, prompt string) (string, error) {
	reply, _, err := agentSessionTurnOf(cfg, "", agentRef(name), token, prompt)
	return reply, err
}

// agentSessionTurnOf is agentTurnAs for any Agent that also returns the id
// of the Session the turn ran in, which names its Substrate actor.
// organization names the organization whose agent it is (organizations-test),
// "" for an agent of the installation's own namespace.
func agentSessionTurnOf(cfg *config.Config, organization string, agent *apiv1.ResourceReference, token, prompt string) (reply, sessionID string, err error) {
	name := agent.GetName()
	api, err := dialKagentAPI(cfg, token)
	if err != nil {
		return "", "", err
	}
	defer api.close()
	ms, err := openMusterSession(cfg, token, "agentlab-turn")
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kagentTurnTimeout)
	defer cancel()
	sessions := &sessionSet{api: api, manager: ms}
	defer sessions.removeAll()
	session, err := startSessionOf(ctx, ms, api, sessions, organization, agent, uuid.NewString())
	if err != nil {
		return "", "", err
	}
	note("Session %s of %s through start_session (creator %s, %s)", session.GetId(), name, session.GetCreator(), sessionState(session))
	t, err := api.turn(ctx, session, userMessage(prompt))
	if err != nil {
		return "", session.GetId(), fmt.Errorf("A2A turn on %s: %w", name, err)
	}
	if reply, err = t.completedText(); err != nil {
		return "", session.GetId(), fmt.Errorf("A2A turn on %s: %w", name, err)
	}
	return reply, session.GetId(), nil
}

// removeSession deletes a session on the cleanup paths, bounded on its own
// context, and says when it could not.
func (a *kagentAPI) removeSession(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), sessionDeleteTimeout)
	defer cancel()
	if err := a.deleteSession(ctx, id); err != nil {
		note("deleting Session %s: %v", id, err)
	}
}
