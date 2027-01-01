package lab

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authenticationv1 "k8s.io/api/authentication/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/agentlab/internal/config"
)

// a2a-entry-test is the proof of the A2A server's entry for outside
// applications (platform.klausGateway.a2aEntry, docs/a2a-entry.md), on the
// Dex configuration and values giantswarm-platform-manager renders: an
// application's own client_credentials token from the installation's Dex,
// and an outside issuer's user token, checked and exchanged by agentgateway,
// reaching klaus-gateway's A2A server and an agent's tool through muster;
// follow-ups by contextId and by taskId; the refusals; the request metadata
// that reaches the MCP server's tools/call and nothing else; and the
// permission matrix of giantswarm/giantswarm#39574, two organizations with
// one application each, through the entry and through agent-manager over
// muster.
const (
	// The fixtures the run writes and removes.
	a2aEntryRelayAgent  = "agentlab-a2a-entry-relay"
	a2aEntryRelayServer = "agentlab-a2a-entry"
	a2aEntryMCPService  = "agentlab-a2a-entry-mcp"
	a2aEntryMCPSuffix   = "a2a-entry-mcp"
	a2aEntryPongAgent   = "agentlab-a2a-pong"
	a2aEntryAppsBinding = "agentlab-a2a-entry-apps"
	a2aEntryShare       = "agentlab-a2a-entry-share"
	// The matrix's organizations; they stay between runs (HACKS.md U41).
	a2aEntryOrgA = "a2a-entry-a"
	a2aEntryOrgB = "a2a-entry-b"

	// a2aEntryMetaKey is the application's request metadata key, a2aEntryRPCTimeout
	// bounds one A2A request, a turn included.
	a2aEntryMetaKey    = "com.example/session"
	a2aEntryRPCTimeout = 4 * time.Minute
	// a2aEntryRevocation bounds how long a revoked share may still grant:
	// kagent's decision cache holds a SubjectAccessReview for 10s.
	a2aEntryRevocation = 45 * time.Second

	a2aEntryUnauthorized = -31403
	// a2aEntryTaskNotFound answers a caller's own agent asked for a task or a
	// conversation of somebody else: it tells nothing of either.
	a2aEntryTaskNotFound = -32001
	a2aEntryInvalidParam = -32602
	// a2aEntryUnsupported is A2A's UnsupportedOperationError, the answer to
	// a message for a task in a terminal state.
	a2aEntryUnsupported   = -32004
	a2aEntryTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange" // #nosec G101 -- a grant type's name
	a2aEntryIDTokenType   = "urn:ietf:params:oauth:token-type:id_token"       // #nosec G101 -- a token type's name
	// a2aTenantParam is the A2A request parameter that names the agent.
	a2aTenantParam = "tenant"
	// a2aMessageParam is the A2A request parameter that carries the message.
	a2aMessageParam = "message"
)

// A2AEntryTestOptions are the flags of `agentlab a2a-entry-test`.
type A2AEntryTestOptions struct {
	// ReadyTimeout bounds the fixture agents' boots.
	ReadyTimeout time.Duration
	// MCPBinary is a static linux agentlab binary for the stand-in MCP
	// server's container, "" for this one.
	MCPBinary string
}

// a2aEntryProof is one run's state.
type a2aEntryProof struct {
	cfg      *config.Config
	opts     A2AEntryTestOptions
	http     *http.Client
	stages   *proofStages
	mcp      *fakeContainer
	failures []string
	failed   []error
	tokens   map[string]string
	// ns is each organization's namespace, from its status.
	ns map[string]string
	// values is gpm's agent-platform values for the entry.
	values map[string]any
	// sessions is every Session the run started, each with the muster
	// session of the caller that owns it.
	sessions []*sessionSet
	// dexShortened is set while the lab Dex issues the token lifetime
	// stage's short tokens (a2aentrylifetime.go).
	dexShortened bool
}

// A2AEntryTest is the proof described at the top of this file.
func A2AEntryTest(cfg *config.Config, opts A2AEntryTestOptions) error {
	if err := useClusterKubeconfig(cfg); err != nil {
		return err
	}
	if !cfg.A2AEntryEnabled() {
		return fmt.Errorf("the A2A entry is off: set platform.klausGateway.a2aEntry (with platform.klausGateway and platform.organizations on, agent-platform %s or newer) in %s, then `agentlab platform`", config.A2AEntryChartFloor, config.File)
	}
	if opts.ReadyTimeout <= 0 {
		opts.ReadyTimeout = agentReadyTimeout
	}
	client, err := labHTTPClient(a2aEntryRPCTimeout)
	if err != nil {
		return err
	}
	entry, err := a2aEntryValuesFor(cfg, a2aEntryStaffConnectors(gitHubSignInValuesFor(cfg)))
	if err != nil {
		return err
	}
	p := &a2aEntryProof{cfg: cfg, opts: opts, http: client, stages: newProofStages(), tokens: map[string]string{}, ns: map[string]string{}, values: entry.PlatformValues}
	defer p.cleanup()
	if err := p.fixtures(); err != nil {
		return p.stages.close(err)
	}
	for _, s := range []struct {
		name, line string
		run        func()
	}{
		{"render refusals", "giantswarm-platform-manager refuses an application name with @ (the name is the application's email at kagent)", p.renderRefusals},
		{"cards", "The Agent Cards: the root card without a token names both issuers; an agent's card with a token, without one, for an unknown agent and organization", p.cards},
		{"refusals", "Tokens the edge refuses: none, the wrong audience, a client the entry does not accept, a ServiceAccount's; and Dex refuses client_credentials to a client that does not list it and a token exchange through a connector the client is not allowed; the kagent controller refuses the application's own token, which lacks its audience, and takes the exchanged one", p.refusals},
		{"turns", "Both issuers end to end: SendMessage, GetTask and a streamed turn, each with one tool call through muster", p.turns},
		{"request metadata", "Request metadata reaches the MCP server's tools/call and nothing else; the next request inherits none; MCP's reserved prefixes are refused", p.metadata},
		{"follow-ups", "The same messageId is one conversation; a follow-up continues by contextId and by taskId; a contextId that is not the task's is refused", p.followUps},
		{"matrix", "giantswarm/giantswarm#39574: own, other, guessed, shared and revoked, through the entry and through agent-manager over muster", p.matrix},
		{"token lifetime", fmt.Sprintf("klaus-gateway refuses an exchanged token with less than its minimum lifetime left: the lab Dex issues %s tokens for this stage only", a2aEntryShortExpiry), p.tokenLifetime},
	} {
		p.stages.begin(s.name, "%s", s.line)
		p.failures = nil
		s.run()
		if len(p.failures) > 0 {
			err := errors.New(strings.Join(p.failures, "; "))
			p.failed = append(p.failed, fmt.Errorf("%s: %w", s.name, err))
			p.stages.end(stageFail, err.Error())
		}
	}
	// Each stage is judged already: the last one passes unless it failed,
	// and the error names every failed stage once.
	p.stages.end(stagePass, "")
	p.stages.summarize()
	return errors.Join(p.failed...)
}

// check records a failed row of the stage under way, and notes each row.
func (p *a2aEntryProof) check(ok bool, format string, a ...any) {
	line := fmt.Sprintf(format, a...)
	if ok {
		note("ok   %s", line)
		return
	}
	note("FAIL %s", line)
	p.failures = append(p.failures, line)
}

// fixtures starts the stand-in MCP server and writes the agents, the
// organizations and the bindings the rows use.
func (p *a2aEntryProof) fixtures() error {
	p.stages.begin("fixtures", "The fixtures: the stand-in MCP server, the relay agent in %s, organizations %s and %s with an agent and an application each", defaultOrganization, a2aEntryOrgA, a2aEntryOrgB)
	binary, err := a2aEntryMCPBinary(p.opts.MCPBinary)
	if err != nil {
		return err
	}
	if err := restoreLeftoverDexExpiry(p.cfg); err != nil {
		return err
	}
	if err := p.resolveNamespaces(); err != nil {
		return err
	}
	p.mcp, err = startFakeContainer(p.cfg, binary, fakeContainerSpec{what: "the A2A entry's stand-in MCP server", suffix: a2aEntryMCPSuffix,
		command: a2aEntryMCPCommand, binaryFlag: "--mcp-binary", healthPath: a2aEntryMCPHealth})
	if err != nil {
		return err
	}
	if _, err := fakeServiceForPods(p.cfg, a2aEntryMCPService, "the stand-in MCP server", p.mcp.podIP, fakeContainerPort, fakeServicePort,
		fmt.Sprintf("http://%s.%s.svc%s", a2aEntryMCPService, platformNamespace, a2aEntryMCPHealth)); err != nil {
		return err
	}
	audience, err := musterActorAudience()
	if err != nil {
		return err
	}
	if err := applyFixture(p.a2aEntryRelayManifest(audience)); err != nil {
		return fmt.Errorf("the relay fixture: %w", err)
	}
	if err := applyFixture(a2aEntryPongManifest(kagentNamespace, kagentNamespace)); err != nil {
		return fmt.Errorf("the agent outside an organization: %w", err)
	}
	if err := bindOrganizationRole(p.nsOf(defaultOrganization), a2aEntryAppsBinding, organizationUserRole,
		[]rbacv1.Subject{appSubject(a2aEntryAppID), groupSubject(a2aEntryOutsidePrefix + a2aEntryAppsGroup)}); err != nil {
		return err
	}
	admins := []organizationAdmin{adminGroup(platformAdminsGroup)}
	for org, app := range map[string]string{a2aEntryOrgA: a2aEntryAppAID, a2aEntryOrgB: a2aEntryAppBID} {
		ns, err := ensureOrganization(org, "A2A entry "+org, admins)
		if err != nil {
			return err
		}
		p.ns[org] = ns
		if err := removeLeftoverFixtures(ns); err != nil {
			return err
		}
		if err := ensureOrganizationModel(p.cfg, ns); err != nil {
			return err
		}
		if err := bindOrganizationRole(ns, a2aEntryAppsBinding, organizationUserRole, []rbacv1.Subject{appSubject(app)}); err != nil {
			return err
		}
		if err := applyFixture(a2aEntryPongManifest(ns, org)); err != nil {
			return fmt.Errorf("the agent of %s: %w", org, err)
		}
	}
	for _, ref := range [][2]string{{p.nsOf(defaultOrganization), a2aEntryRelayAgent},
		{p.nsOf(a2aEntryOrgA), a2aEntryPongAgent}, {p.nsOf(a2aEntryOrgB), a2aEntryPongAgent}} {
		if err := waitKagentAgentReady(ref[0], ref[1], p.opts.ReadyTimeout); err != nil {
			return err
		}
	}
	note("the relay agent and both organizations' agents are Ready")
	return nil
}

// applyFixture applies one fixture manifest under its own deadline.
func applyFixture(manifest string) error {
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	_, err := applyManifests(ctx, []byte(manifest))
	return err
}

// removeLeftoverFixtures deletes the run-labelled RoleBindings an
// interrupted run left in an organization, the share among them: the
// organizations persist between runs, and a leftover share grants app A
// what the matrix expects refused.
func removeLeftoverFixtures(ns string) error {
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	if _, err := deleteLabelled(ctx, ns, a2aEntryLabel+"="+a2aEntryTestLabelValue, "rolebindings.rbac.authorization.k8s.io"); err != nil {
		return fmt.Errorf("removing an earlier run's RoleBindings in %s: %w", ns, err)
	}
	return nil
}

// cleanup removes what the run wrote; the organizations stay.
func (p *a2aEntryProof) cleanup() {
	if err := p.restoreDex(); err != nil {
		warn("cleanup: the lab Dex still issues %s tokens: %v; `agentlab reload` restores it", a2aEntryShortExpiry, err)
	}
	p.deleteSessions()
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	for _, ns := range []string{p.nsOf(defaultOrganization), p.nsOf(a2aEntryOrgA), p.nsOf(a2aEntryOrgB), platformNamespace, kagentNamespace} {
		if ns == "" {
			continue
		}
		if _, err := deleteLabelled(ctx, ns, a2aEntryLabel+"="+a2aEntryTestLabelValue, "agents.api.kagent.dev", "remotemcpservers.api.kagent.dev", "mcpservers.muster.giantswarm.io", "rolebindings.rbac.authorization.k8s.io"); err != nil {
			note("cleanup: %v", err)
		}
	}
	for _, ns := range []string{p.nsOf(defaultOrganization), p.nsOf(a2aEntryOrgA), p.nsOf(a2aEntryOrgB)} {
		if k, err := labKube(); err == nil && ns != "" {
			_ = k.clientset.RbacV1().RoleBindings(ns).Delete(ctx, a2aEntryAppsBinding, metav1.DeleteOptions{})
		}
	}
	if k, err := labKube(); err == nil {
		_ = removeFakeService(ctx, k, a2aEntryMCPService)
	}
	if p.mcp != nil {
		p.mcp.close()
	}
}

// a2aEntryTestLabelValue marks the run's own objects, apart from what
// `agentlab platform` applies for the entry.
const a2aEntryTestLabelValue = "a2a-entry-test"

func (p *a2aEntryProof) a2aEntryRelayManifest(musterAudience string) string {
	return fmt.Sprintf(`apiVersion: muster.giantswarm.io/v1alpha1
kind: MCPServer
metadata: {name: %[1]s, namespace: %[2]s, labels: {%[3]s: %[4]s}}
spec:
  type: streamable-http
  description: The A2A entry proof's stand-in MCP server.
  url: http://%[5]s.%[2]s.svc%[6]s
  autoStart: true
---
apiVersion: %[7]s
kind: RemoteMCPServer
metadata: {name: %[8]s, namespace: %[9]s, labels: {%[3]s: %[4]s}}
spec:
  protocol: STREAMABLE_HTTP
  url: %[10]s
  description: The A2A entry proof's stand-in MCP server, through muster.
  headersFrom: [{name: X-Muster-Toolset, value: "server:%[1]s"}]
  actorJwt: {audiences: [%[13]q], expirationSeconds: 900}
  timeout: 60s
  terminateOnClose: true
---
apiVersion: %[7]s
kind: Agent
metadata: {name: %[8]s, namespace: %[9]s, labels: {%[3]s: %[4]s}}
spec:
  harnessRef: {name: %[11]s}
  template:
    inline:
      description: The A2A entry proof's relay agent.
      modelConfig: {name: %[12]s}
      systemPrompt: Use call_tool to call the requested tool exactly once, then return its text without adding anything.
      tools: [{mcp: {server: {kind: RemoteMCPServer, name: %[8]s}}}]
`, a2aEntryRelayServer, platformNamespace, a2aEntryLabel, a2aEntryTestLabelValue, a2aEntryMCPService, a2aEntryMCPPath,
		kagentAPIVersion, a2aEntryRelayAgent, p.nsOf(defaultOrganization), musterInClusterURL, kagentHarness, organizationModel, musterAudience)
}

func a2aEntryPongManifest(ns, org string) string {
	return fmt.Sprintf(`apiVersion: %s
kind: Agent
metadata: {name: %s, namespace: %s, labels: {%s: %s}}
spec:
  harnessRef: {name: %s}
  template:
    inline:
      description: The A2A entry proof's agent of %s.
      modelConfig: {name: %s}
      systemPrompt: Answer every message with exactly the word pong and nothing else.
`, kagentAPIVersion, a2aEntryPongAgent, ns, a2aEntryLabel, a2aEntryTestLabelValue, kagentHarness, org, organizationModel)
}

// waitKagentAgentReady waits for a kagent Agent's Ready condition.
func waitKagentAgentReady(ns, name string, timeout time.Duration) error {
	gvr, err := gvrFor(agentResource)
	if err != nil {
		return err
	}
	var last string
	ok := waitFor(int(timeout/(5*time.Second)), 5*time.Second, func() bool {
		obj, err := getObject(context.Background(), gvr, ns, name)
		if err != nil {
			last = err.Error()
			return false
		}
		c := condition(obj, "Ready")
		last = fmt.Sprintf("%v: %v", c["status"], c["message"])
		return c["status"] == "True"
	})
	if !ok {
		return fmt.Errorf("agent %s/%s not Ready within %s: %s", ns, name, timeout, last)
	}
	return nil
}

// --- tokens ---------------------------------------------------------------

// appToken is a lab application's own client_credentials token, for the
// entry's audience unless audience is false. Cached per run.
func (p *a2aEntryProof) appToken(app a2aEntryApp, audience bool) (string, error) {
	key := fmt.Sprintf("app|%s|%v", app.ID, audience)
	if t, ok := p.tokens[key]; ok {
		return t, nil
	}
	scope := "openid profile"
	if audience {
		scope += " audience:server:client_id:" + gpmA2AApplicationAudience
	}
	t, err := p.tokenRequest(p.cfg.Issuer()+"/token", app.ID, app.Secret, url.Values{grantTypeParam: {"client_credentials"}, consentScopeParam: {scope}}, "id_token")
	if err != nil {
		return "", fmt.Errorf("%s's token from the lab issuer: %w", app.ID, err)
	}
	p.tokens[key] = t
	return t, nil
}

// userToken is an outside issuer's user's token, issued through the
// outside client app for the entry's audience. Cached per run.
func (p *a2aEntryProof) userToken(user a2aEntryUser, app a2aEntryApp) (string, error) {
	key := "user|" + user.Email + "|" + app.ID
	if t, ok := p.tokens[key]; ok {
		return t, nil
	}
	t, err := p.tokenRequest(p.outsideIssuer()+"/token", app.ID, app.Secret, url.Values{
		grantTypeParam: {"password"}, "username": {user.Email}, "password": {a2aEntryUserPassword},
		consentScopeParam: {"openid profile email groups audience:server:client_id:" + a2aEntryAudience},
	}, "id_token")
	if err != nil {
		return "", fmt.Errorf("%s's token from the outside issuer through %s: %w", user.Email, app.ID, err)
	}
	p.tokens[key] = t
	return t, nil
}

// platformToken is the token agentgateway would hand klaus-gateway for an
// application's token: the RFC 8693 exchange at the lab Dex as the exchange
// client, through the issuer's connector.
func (p *a2aEntryProof) platformToken(subject, connector string) (string, error) {
	return p.tokenRequest(p.cfg.Issuer()+"/token", a2aEntryExchangeClient, a2aEntryExchangeSecret, url.Values{
		grantTypeParam:         {a2aEntryTokenExchange},
		"subject_token":        {subject},
		"subject_token_type":   {a2aEntryIDTokenType},
		"requested_token_type": {a2aEntryIDTokenType},
		"connector_id":         {connector},
		consentScopeParam:      {"openid email profile groups " + p.exchangeAudienceScopes()},
	}, "access_token")
}

func (p *a2aEntryProof) tokenRequest(endpoint, id, secret string, form url.Values, field string) (string, error) {
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.http.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &out) != nil {
		return "", fmt.Errorf("HTTP %d: %.300s", resp.StatusCode, raw)
	}
	t, _ := out[field].(string)
	if t == "" {
		return "", fmt.Errorf("no %s in the answer", field)
	}
	return t, nil
}

func (p *a2aEntryProof) outsideIssuer() string { return p.cfg.GatewayURL(a2aEntryIdPPrefix) }

// mustApp returns the issuer's application by id.
func mustApp(apps []a2aEntryApp, id string) a2aEntryApp {
	for _, a := range apps {
		if a.ID == id {
			return a
		}
	}
	panic("no proof application " + id)
}

// --- A2A ------------------------------------------------------------------

// a2aReply is one JSON-RPC answer of the entry.
type a2aReply struct {
	status int
	body   []byte
	Result struct {
		Task *struct {
			ID        string `json:"id"`
			ContextID string `json:"contextId"`
			Status    struct {
				State string `json:"state"`
			} `json:"status"`
		} `json:"task"`
		Message *struct {
			ContextID string `json:"contextId"`
		} `json:"message"`
		ID     string `json:"id"`
		Status struct {
			State string `json:"state"`
		} `json:"status"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (r a2aReply) String() string {
	switch {
	case r.Error != nil:
		return fmt.Sprintf("HTTP %d, error %d %s", r.status, r.Error.Code, r.Error.Message)
	case r.Result.Task != nil:
		return fmt.Sprintf("HTTP %d, task %s", r.status, r.Result.Task.Status.State)
	default:
		return fmt.Sprintf("HTTP %d %.160s", r.status, r.body)
	}
}

func (r a2aReply) completed() bool {
	return r.Error == nil && r.Result.Task != nil && r.Result.Task.Status.State == taskStateCompleted
}

func (r a2aReply) code() int {
	if r.Error == nil {
		return 0
	}
	return r.Error.Code
}

func (p *a2aEntryProof) entryURL(path string) string {
	return "https://" + a2aEntryHost(p.cfg) + gatewayPortSuffix(p.cfg) + path
}

func gatewayPortSuffix(cfg *config.Config) string {
	if cfg.Platform.GatewayPort == 443 {
		return ""
	}
	return fmt.Sprintf(":%d", cfg.Platform.GatewayPort)
}

// a2aEntryRequest is one JSON-RPC request of the entry.
func a2aEntryRequest(method string, params map[string]any) []byte {
	body, _ := json.Marshal(map[string]any{jsonRPCKey: jsonRPCVersion, "id": "1", "method": method, "params": params})
	return body
}

// rpc sends one JSON-RPC request to the entry as token ("" for none).
func (p *a2aEntryProof) rpc(token, path, method string, params map[string]any) a2aReply {
	body := a2aEntryRequest(method, params)
	req, err := http.NewRequest(http.MethodPost, p.entryURL(path), strings.NewReader(string(body)))
	if err != nil {
		return a2aReply{body: []byte(err.Error())}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("A2A-Version", "1.0")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return a2aReply{body: []byte(err.Error())}
	}
	defer func() { _ = resp.Body.Close() }()
	r := a2aReply{status: resp.StatusCode}
	r.body, _ = io.ReadAll(resp.Body)
	_ = json.Unmarshal(r.body, &r)
	return r
}

func a2aEntryMessage(text, contextID string) map[string]any {
	m := map[string]any{"role": "ROLE_USER", "messageId": uuid.NewString(), "parts": []map[string]any{{"text": text}}}
	if contextID != "" {
		m["contextId"] = contextID
	}
	return m
}

func (p *a2aEntryProof) send(token, tenant, text, contextID string, metadata map[string]any) a2aReply {
	params := map[string]any{a2aMessageParam: a2aEntryMessage(text, contextID)}
	if metadata != nil {
		params[crMetadata] = metadata
	}
	return p.rpc(token, "/a2a/"+tenant, "SendMessage", params)
}

// stream sends a SendStreamingMessage and returns the content type, the
// number of events and the last event's state.
func (p *a2aEntryProof) stream(token, tenant, text string) (string, int, string, error) {
	body := a2aEntryRequest("SendStreamingMessage", map[string]any{a2aMessageParam: a2aEntryMessage(text, "")})
	req, err := http.NewRequest(http.MethodPost, p.entryURL("/a2a/"+tenant), strings.NewReader(string(body)))
	if err != nil {
		return "", 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("A2A-Version", "1.0")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := p.http.Do(req)
	if err != nil {
		return "", 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	events, last := 0, ""
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		events++
		var ev struct {
			Result struct {
				StatusUpdate *struct {
					Status struct {
						State string `json:"state"`
					} `json:"status"`
				} `json:"statusUpdate"`
				Task *struct {
					Status struct {
						State string `json:"state"`
					} `json:"status"`
				} `json:"task"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(data), &ev) == nil {
			switch {
			case ev.Result.StatusUpdate != nil:
				last = ev.Result.StatusUpdate.Status.State
			case ev.Result.Task != nil:
				last = ev.Result.Task.Status.State
			}
		}
	}
	return resp.Header.Get("Content-Type"), events, last, sc.Err()
}

// card reads an Agent Card with token ("" for none), its status and body.
func (p *a2aEntryProof) card(token, path string) (int, []byte) {
	req, err := http.NewRequest(http.MethodGet, p.entryURL(path), nil)
	if err != nil {
		return 0, nil
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func tenantOf(org, agent string) string { return org + "/" + agent }

func agentCardPath(tenant string) string { return "/a2a/" + tenant + "/.well-known/agent-card.json" }

// observations reads the stand-in's record from index from on.
func (p *a2aEntryProof) observations(from int) ([]a2aEntryObservation, error) {
	resp, err := p.mcp.client.Get(p.mcp.hostURL + a2aEntryMCPObservations)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var all []a2aEntryObservation
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		return nil, err
	}
	if from > len(all) {
		from = len(all)
	}
	return all[from:], nil
}

func (p *a2aEntryProof) observed() int {
	all, _ := p.observations(0)
	return len(all)
}

func toolCalls(obs []a2aEntryObservation) []a2aEntryObservation {
	var calls []a2aEntryObservation
	for _, o := range obs {
		if o.Method == mcpToolsCall {
			calls = append(calls, o)
		}
	}
	return calls
}

const a2aEntryToolPrompt = "Use call_tool to call x_" + a2aEntryRelayServer + "_" + a2aEntryMCPTool + " with empty arguments, exactly once, even if you called it before. Return its text."

// --- stages ---------------------------------------------------------------

func (p *a2aEntryProof) labApp(id string) (string, error) {
	return p.appToken(mustApp(a2aEntryLabApps, id), true)
}

func (p *a2aEntryProof) outsideUser(email string) (string, error) {
	return p.userToken(mustUser(email), mustApp(a2aEntryOutsideApps, a2aEntryAppID))
}

func mustUser(email string) a2aEntryUser {
	for _, u := range a2aEntryOutsideUsers {
		if u.Email == email {
			return u
		}
	}
	panic("no outside user " + email)
}

// issuerTokens is the a2a-app token of each issuer, by issuer name.
func (p *a2aEntryProof) issuerTokens() (map[string]string, bool) {
	lab, err := p.labApp(a2aEntryAppID)
	p.check(err == nil, "a2a-app's token from the lab issuer: %v", err)
	outside, err2 := p.outsideUser(a2aEntryOutsideUsers[0].Email)
	p.check(err2 == nil, "%s's token from the outside issuer: %v", a2aEntryOutsideUsers[0].Email, err2)
	return map[string]string{a2aEntryLabIssuerName: lab, a2aEntryOutsideIssuerName: outside}, err == nil && err2 == nil
}

func (p *a2aEntryProof) cards() {
	status, raw := p.card("", "/.well-known/agent-card.json")
	var root struct {
		SecuritySchemes map[string]any `json:"securitySchemes"`
	}
	_ = json.Unmarshal(raw, &root)
	p.check(status == http.StatusOK && root.SecuritySchemes[a2aEntryLabIssuerName] != nil && root.SecuritySchemes[a2aEntryOutsideIssuerName] != nil,
		"root card without a token: HTTP %d, schemes %v", status, slices.Sorted(maps.Keys(root.SecuritySchemes)))
	tokens, ok := p.issuerTokens()
	if !ok {
		return
	}
	relay := tenantOf(defaultOrganization, a2aEntryRelayAgent)
	gvr, err := gvrFor(agentResource)
	exists := false
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
		exists, err = objectExists(ctx, gvr, kagentNamespace, a2aEntryPongAgent)
		cancel()
	}
	p.check(exists, "the agent outside an organization, %s/%s, exists: %v", kagentNamespace, a2aEntryPongAgent, err)
	for issuer, token := range tokens {
		status, _ := p.card(token, agentCardPath(relay))
		p.check(status == http.StatusOK, "%s issuer: the relay agent's card with a token: HTTP %d, want 200", issuer, status)
	}
	for _, c := range []struct {
		what, path string
		token      string
		want       int
	}{
		{"without a token", agentCardPath(relay), "", http.StatusUnauthorized},
		{"for an unknown agent", agentCardPath(tenantOf(defaultOrganization, "no-such-agent")), tokens[a2aEntryLabIssuerName], http.StatusNotFound},
		{"for an unknown organization", agentCardPath(tenantOf("no-such-organization", a2aEntryRelayAgent)), tokens[a2aEntryLabIssuerName], http.StatusNotFound},
		{"for an agent outside an organization", agentCardPath(tenantOf(kagentNamespace, a2aEntryPongAgent)), tokens[a2aEntryLabIssuerName], http.StatusNotFound},
	} {
		status, _ := p.card(c.token, c.path)
		p.check(status == c.want, "an agent card %s: HTTP %d, want %d", c.what, status, c.want)
	}
}

func (p *a2aEntryProof) refusals() {
	getTask := map[string]any{"id": uuid.NewString(), a2aTenantParam: tenantOf(defaultOrganization, a2aEntryRelayAgent)}
	r := p.rpc("", "/a2a", "GetTask", getTask)
	p.check(r.status == http.StatusUnauthorized, "no token: %s, want HTTP 401", r)
	noAudience, err := p.appToken(mustApp(a2aEntryLabApps, a2aEntryAppID), false)
	if p.check(err == nil, "a2a-app's token without the entry's audience: %v", err); err == nil {
		r = p.rpc(noAudience, "/a2a", "GetTask", getTask)
		p.check(r.status == http.StatusUnauthorized, "a token without the entry's audience: %s, want HTTP 401", r)
	}
	// gpm trusts only the entry's applications for the application audience:
	// another client of the installation's Dex cannot get such a token.
	_, err = p.appToken(mustApp(a2aEntryLabApps, a2aEntryAppOtherID), true)
	p.check(err != nil, "a client that is not an application asks the installation's Dex for the application audience: %v, want refused", err)
	other, err := p.userToken(a2aEntryOutsideUsers[0], mustApp(a2aEntryOutsideApps, a2aEntryAppOtherID))
	if p.check(err == nil, "a token of the outside issuer through a client the entry does not accept: %v", err); err == nil {
		r = p.rpc(other, "/a2a", "GetTask", getTask)
		p.check(r.status == http.StatusForbidden, "a client the entry does not accept (outside issuer): %s, want HTTP 403", r)
	}
	// Dex's per-client grants and connectors: the exchange client lists only
	// token exchange, through the A2A connectors only.
	_, err = p.tokenRequest(p.cfg.Issuer()+"/token", a2aEntryExchangeClient, a2aEntryExchangeSecret,
		url.Values{grantTypeParam: {"client_credentials"}, consentScopeParam: {"openid"}}, "id_token")
	p.check(err != nil && strings.Contains(err.Error(), "unauthorized_client"), "client_credentials from a client that does not list it: %v, want unauthorized_client", err)
	subject, err := p.appToken(mustApp(a2aEntryLabApps, a2aEntryAppID), true)
	if p.check(err == nil, "a2a-app's token for the exchange refusal: %v", err); err == nil {
		_, err = p.platformToken(subject, gpmStaffConnector)
		p.check(err != nil && strings.Contains(err.Error(), "invalid_grant"), "a token exchange through a connector the client is not allowed: %v, want invalid_grant", err)
		p.kagentAudience(subject)
	}
	sa, err := serviceAccountToken(platformNamespace, "default")
	if p.check(err == nil, "a ServiceAccount token: %v", err); err == nil {
		r = p.rpc(sa, "/a2a", "GetTask", getTask)
		p.check(r.status == http.StatusUnauthorized, "a ServiceAccount token: %s, want HTTP 401", r)
	}
}

// kagentAudience proves the kagent controller's route takes only tokens meant
// for kagent: the application's own token, signed by the same issuer but
// without kagent's audience, is refused; the platform token the entry
// exchanges it for, which carries that audience, lists the agents.
func (p *a2aEntryProof) kagentAudience(appToken string) {
	got := kagentListAgentsCode(p.cfg, appToken)
	p.check(got == codes.Unauthenticated, "the kagent controller with the application's own token (no kagent audience): %s, want %s", got, codes.Unauthenticated)
	platform, err := p.platformToken(appToken, a2aEntryLabConnector)
	if p.check(err == nil, "a2a-app's platform token for the kagent controller: %v", err); err == nil {
		got = kagentListAgentsCode(p.cfg, platform)
		p.check(got == codes.OK, "the kagent controller with the platform token: %s, want %s", got, codes.OK)
	}
}

// kagentListAgentsCode is the gRPC status of the controller's ListAgents
// through the edge as the bearer of token.
func kagentListAgentsCode(cfg *config.Config, token string) codes.Code {
	api, err := dialKagentAPI(cfg, token)
	if err != nil {
		return status.Code(err)
	}
	defer api.close()
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	_, err = api.listAgents(ctx)
	return status.Code(err)
}

func (p *a2aEntryProof) turns() {
	tokens, ok := p.issuerTokens()
	if !ok {
		return
	}
	relay := tenantOf(defaultOrganization, a2aEntryRelayAgent)
	for _, issuer := range []string{a2aEntryLabIssuerName, a2aEntryOutsideIssuerName} {
		token := tokens[issuer]
		before := p.observed()
		r := p.send(token, relay, a2aEntryToolPrompt, "", nil)
		obs, _ := p.observations(before)
		p.check(r.completed() && len(toolCalls(obs)) == 1, "%s issuer: SendMessage %s with %d tool calls, want completed with 1", issuer, r, len(toolCalls(obs)))
		if r.Result.Task != nil {
			g := p.rpc(token, "/a2a", "GetTask", map[string]any{"id": r.Result.Task.ID, a2aTenantParam: relay})
			p.check(g.Error == nil && g.Result.Status.State == taskStateCompleted, "%s issuer: GetTask of the turn: %s", issuer, g)
		}
		before = p.observed()
		contentType, events, last, err := p.stream(token, relay, a2aEntryToolPrompt)
		obs, _ = p.observations(before)
		p.check(err == nil && strings.HasPrefix(contentType, "text/event-stream") && last == taskStateCompleted && len(toolCalls(obs)) == 1,
			"%s issuer: SendStreamingMessage %s, %d events, last state %s, %d tool calls (%v)", issuer, contentType, events, last, len(toolCalls(obs)), err)
	}
}

func (p *a2aEntryProof) metadata() {
	tokens, ok := p.issuerTokens()
	if !ok {
		return
	}
	relay := tenantOf(defaultOrganization, a2aEntryRelayAgent)
	for _, issuer := range []string{a2aEntryLabIssuerName, a2aEntryOutsideIssuerName} {
		token := tokens[issuer]
		marker := "a2a-entry-" + uuid.NewString()
		before := p.observed()
		r := p.send(token, relay, a2aEntryToolPrompt, "", map[string]any{a2aEntryMetaKey: marker})
		obs, _ := p.observations(before)
		calls := toolCalls(obs)
		p.check(r.completed() && len(calls) == 1 && calls[0].Meta[a2aEntryMetaKey] == marker,
			"%s issuer: the request's metadata in the tool call's _meta, unchanged: %s, calls %v", issuer, r, calls)
		for _, c := range calls {
			p.check(!strings.Contains(fmt.Sprint(c.Arguments), marker), "%s issuer: the tool call's arguments carry no request metadata (%v)", issuer, c.Arguments)
		}
		for _, o := range obs {
			if o.Method != mcpToolsCall {
				p.check(o.Meta[a2aEntryMetaKey] == nil, "%s issuer: %s carries no request metadata (%v)", issuer, o.Method, o.Meta)
			}
		}
		if r.Result.Task == nil {
			continue
		}
		before = p.observed()
		next := p.send(token, relay, a2aEntryToolPrompt, r.Result.Task.ContextID, nil)
		obs, _ = p.observations(before)
		calls = toolCalls(obs)
		p.check(next.completed() && len(calls) == 1 && calls[0].Meta == nil,
			"%s issuer: the next request in the conversation, without metadata: %s, calls %v, want one without application _meta", issuer, next, calls)
	}
	token := tokens[a2aEntryLabIssuerName]
	for _, key := range []string{"IO.ModelContextProtocol/x", "io.MCP/x", "io.modelcontextprotocol/related-task"} {
		r := p.send(token, relay, "Say hi.", "", map[string]any{key: "must-not-pass"})
		p.check(r.code() == a2aEntryInvalidParam, "SendMessage with the reserved key %s: %s, want %d", key, r, a2aEntryInvalidParam)
		r = p.rpc(token, "/a2a", "CancelTask", map[string]any{"id": uuid.NewString(), a2aTenantParam: relay, crMetadata: map[string]any{key: "must-not-pass"}})
		p.check(r.code() == a2aEntryInvalidParam, "CancelTask with the reserved key %s: %s, want %d", key, r, a2aEntryInvalidParam)
	}
}

// followUps: the same messageId is one conversation; a follow-up by
// contextId continues it; a message for the completed task by its taskId
// alone is refused, as for every task in a terminal state; a contextId that
// is not the task's is refused.
func (p *a2aEntryProof) followUps() {
	token, err := p.labApp(a2aEntryAppID)
	if !p.checkErr(err, "a2a-app's token") {
		return
	}
	relay := tenantOf(defaultOrganization, a2aEntryRelayAgent)
	message := a2aEntryMessage("Say hi.", "")
	first := p.rpc(token, "/a2a/"+relay, "SendMessage", map[string]any{a2aMessageParam: message})
	second := p.rpc(token, "/a2a/"+relay, "SendMessage", map[string]any{a2aMessageParam: message})
	p.check(first.Result.Task != nil && second.Result.Task != nil && first.Result.Task.ContextID == second.Result.Task.ContextID,
		"the same messageId twice: %s, then %s, one conversation", first, second)
	if first.Result.Task == nil {
		return
	}
	ctx, task := first.Result.Task.ContextID, first.Result.Task.ID
	byContext := p.send(token, relay, "Say hi again.", ctx, nil)
	p.check(byContext.completed() && byContext.Result.Task.ContextID == ctx, "a follow-up by contextId: %s, want the same conversation", byContext)
	m := a2aEntryMessage("Say hi once more.", "")
	m["taskId"] = task
	byTask := p.rpc(token, "/a2a/"+relay, "SendMessage", map[string]any{a2aMessageParam: m})
	p.check(byTask.code() == a2aEntryUnsupported,
		"a message for the completed task by taskId alone: %s, want %d, a task in a terminal state takes no message", byTask, a2aEntryUnsupported)
	other := p.send(token, relay, "Start another conversation.", "", nil)
	if p.check(other.Result.Task != nil, "a second conversation: %s", other); other.Result.Task != nil {
		m = a2aEntryMessage("Mix them.", other.Result.Task.ContextID)
		m["taskId"] = task
		mixed := p.rpc(token, "/a2a/"+relay, "SendMessage", map[string]any{a2aMessageParam: m})
		p.check(mixed.code() == a2aEntryInvalidParam, "a taskId with another conversation's contextId: %s, want %d (giantswarm/klaus-gateway#636)", mixed, a2aEntryInvalidParam)
	}
}

// renderRefusals: gpm refuses an application name with @, which kagent and
// the Kubernetes API would take for a person's email.
func (p *a2aEntryProof) renderRefusals() {
	apps := []a2aEntryApp{{ID: a2aEntryAppID, Name: "admin@lab.local", Secret: "unused", Allowed: true}}
	_, _, err := gpmRender(p.cfg, []string{gpmStaffConnector}, apps)
	p.check(err != nil && strings.Contains(err.Error(), "@"), "an application named admin@lab.local: %v, want refused at render", err)
}

// exchangeAudienceScopes is the exchange's audience scopes as the entry's
// values (gpm's render) request them.
func (p *a2aEntryProof) exchangeAudienceScopes() string {
	audiences, _ := lookupPath(p.values, a2aEntryExchangeAudiencesPath)
	var scopes []string
	for _, a := range asAnySlice(audiences) {
		scopes = append(scopes, fmt.Sprintf("audience:server:client_id:%v", a))
	}
	return strings.Join(scopes, " ")
}

func asAnySlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func (p *a2aEntryProof) checkErr(err error, what string) bool {
	p.check(err == nil, "%s: %v", what, err)
	return err == nil
}

// --- the permission matrix (giantswarm/giantswarm#39574) ------------------

// a2aEntryCaller is one application of the matrix: its token at the entry,
// its platform token for muster, and the organization it belongs to.
type a2aEntryCaller struct {
	name, entryToken, platformToken, org string
}

func (p *a2aEntryProof) matrixCallers() ([]a2aEntryCaller, bool) {
	var callers []a2aEntryCaller
	for _, c := range []struct {
		name, connector, org string
		token                func() (string, error)
	}{
		{"app A", a2aEntryLabConnector, a2aEntryOrgA, func() (string, error) { return p.labApp(a2aEntryAppAID) }},
		{"app B", a2aEntryLabConnector, a2aEntryOrgB, func() (string, error) { return p.labApp(a2aEntryAppBID) }},
		{"the outside issuer's user of organization A's group", a2aEntryOutsideConnector, "", func() (string, error) { return p.outsideUser(a2aEntryOutsideUsers[1].Email) }},
	} {
		entry, err := c.token()
		if !p.checkErr(err, c.name+"'s token") {
			return nil, false
		}
		platform, err := p.platformToken(entry, c.connector)
		if !p.checkErr(err, c.name+"'s platform token") {
			return nil, false
		}
		callers = append(callers, a2aEntryCaller{name: c.name, entryToken: entry, platformToken: platform, org: c.org})
	}
	return callers, true
}

// access is what one caller gets of one organization's agent on every
// surface: the card, a turn, agent-manager's listing and its start_session.
type a2aEntryAccess struct {
	card     int
	turn     a2aReply
	listed   bool
	listErr  string
	started  bool
	startErr string
}

func (a a2aEntryAccess) granted() bool {
	return a.card == http.StatusOK && a.turn.completed() && a.listed && a.started
}

func (a a2aEntryAccess) refused() bool {
	return a.card == http.StatusNotFound && a.turn.code() == a2aEntryUnauthorized && !a.listed && !a.started
}

func (a a2aEntryAccess) String() string {
	return fmt.Sprintf("card %d, turn %s, listed %v%s, started %v%s", a.card, a.turn, a.listed, suffixed(a.listErr), a.started, suffixed(a.startErr))
}

func suffixed(s string) string {
	if s == "" {
		return ""
	}
	return " (" + excerpt(s, 100) + ")"
}

func (p *a2aEntryProof) access(c a2aEntryCaller, org string) a2aEntryAccess {
	tenant := tenantOf(org, a2aEntryPongAgent)
	var a a2aEntryAccess
	a.card, _ = p.card(c.entryToken, agentCardPath(tenant))
	a.turn = p.send(c.entryToken, tenant, "ping", "", nil)
	ms, err := openMusterSession(p.cfg, c.platformToken, "a2a-entry-test")
	if err != nil {
		a.listErr, a.startErr = err.Error(), err.Error()
		return a
	}
	if text, err := ms.callServerTool(agentManagerToolPrefix+"list_agents", map[string]any{organizationArg: org}); err != nil {
		a.listErr = err.Error()
	} else {
		var listing struct {
			Agents []struct {
				Name string `json:"name"`
			} `json:"agents"`
		}
		_ = json.Unmarshal([]byte(text), &listing)
		for _, ag := range listing.Agents {
			a.listed = a.listed || ag.Name == a2aEntryPongAgent
		}
	}
	if text, err := ms.callServerTool(agentManagerToolPrefix+"start_session", map[string]any{organizationArg: org, nameKey: a2aEntryPongAgent, startSessionRequestIDArg: uuid.NewString()}); err != nil {
		a.startErr = err.Error()
	} else {
		a.started = true
		p.track(ms, startedSessionID(text))
	}
	return a
}

// startedSessionID is the Session id in start_session's answer.
func startedSessionID(text string) string {
	var started struct {
		Session struct {
			ID string `json:"id"`
		} `json:"session"`
	}
	_ = json.Unmarshal([]byte(text), &started)
	return started.Session.ID
}

// track records a Session the run started, deleted at cleanup as its owner.
func (p *a2aEntryProof) track(ms *musterSession, id string) {
	if id == "" {
		return
	}
	set := &sessionSet{manager: ms}
	set.add(id)
	p.sessions = append(p.sessions, set)
}

// deleteSessions deletes every Session the run started.
func (p *a2aEntryProof) deleteSessions() {
	for _, set := range p.sessions {
		if err := set.removeAllNow(); err != nil {
			note("cleanup: %v", err)
		}
	}
	p.sessions = nil
}

func (p *a2aEntryProof) matrix() {
	callers, ok := p.matrixCallers()
	if !ok {
		return
	}
	appA, appB, outsideA := callers[0], callers[1], callers[2]
	for _, c := range callers {
		for _, org := range []string{a2aEntryOrgA, a2aEntryOrgB} {
			a := p.access(c, org)
			if c.org == org {
				p.check(a.granted(), "%s, its own organization %s: %s, want granted on every surface", c.name, org, a)
			} else {
				p.check(a.refused(), "%s, organization %s: %s, want refused on every surface", c.name, org, a)
			}
		}
	}

	// Guessed identifiers: app B's task, conversation and Session.
	tenantB := tenantOf(a2aEntryOrgB, a2aEntryPongAgent)
	tenantA := tenantOf(a2aEntryOrgA, a2aEntryPongAgent)
	turnB := p.send(appB.entryToken, tenantB, "ping", "", nil)
	if p.check(turnB.Result.Task != nil, "app B's own turn: %s", turnB); turnB.Result.Task != nil {
		for tenant, want := range map[string]int{tenantB: a2aEntryUnauthorized, tenantA: a2aEntryTaskNotFound} {
			r := p.rpc(appA.entryToken, "/a2a", "GetTask", map[string]any{"id": turnB.Result.Task.ID, a2aTenantParam: tenant})
			p.check(r.code() == want, "app A's GetTask of app B's task on %s: %s, want %d", tenant, r, want)
		}
		r := p.send(appA.entryToken, tenantA, "ping", turnB.Result.Task.ContextID, nil)
		p.check(r.code() == a2aEntryTaskNotFound, "app A's message on its own agent in app B's conversation: %s, want %d", r, a2aEntryTaskNotFound)
	}
	p.guessedSession(appA, appB)

	// An explicit share: app A's group bound as agent-platform:user in B.
	nsB := p.nsOf(a2aEntryOrgB)
	if !p.checkErr(p.share(nsB, true), "the share of "+a2aEntryOrgB+" with "+a2aEntryOrgAGroup) {
		return
	}
	var shared a2aEntryAccess
	waitFor(int(a2aEntryRevocation/(3*time.Second)), 3*time.Second, func() bool { shared = p.access(appA, a2aEntryOrgB); return shared.granted() })
	p.check(shared.granted(), "app A, organization %s shared with its group: %s, want granted on every surface", a2aEntryOrgB, shared)
	outside := p.access(outsideA, a2aEntryOrgB)
	p.check(outside.refused(), "the outside issuer's user (group %s%s), the share names app A: %s, want refused", a2aEntryOutsidePrefix, a2aEntryOrgAGroup, outside)

	if !p.checkErr(p.share(nsB, false), "the revocation of the share") {
		return
	}
	revokedAt := time.Now()
	var revoked a2aEntryAccess
	waitFor(int(a2aEntryRevocation/(3*time.Second)), 3*time.Second, func() bool { revoked = p.access(appA, a2aEntryOrgB); return revoked.refused() })
	p.check(revoked.refused(), "app A, organization %s after the revocation (%s): %s, want refused on every surface", a2aEntryOrgB, time.Since(revokedAt).Round(time.Second), revoked)
}

// guessedSession: app A can neither read nor delete app B's Session.
func (p *a2aEntryProof) guessedSession(appA, appB a2aEntryCaller) {
	msB, err := openMusterSession(p.cfg, appB.platformToken, "a2a-entry-test")
	if !p.checkErr(err, "app B's muster session") {
		return
	}
	text, err := msB.callServerTool(agentManagerToolPrefix+"start_session", map[string]any{organizationArg: a2aEntryOrgB, nameKey: a2aEntryPongAgent, startSessionRequestIDArg: uuid.NewString()})
	if !p.checkErr(err, "app B's start_session") {
		return
	}
	id := startedSessionID(text)
	p.track(msB, id)
	if !p.check0(id != "", "app B's Session id in %.160s", text) {
		return
	}
	msA, err := openMusterSession(p.cfg, appA.platformToken, "a2a-entry-test")
	if !p.checkErr(err, "app A's muster session") {
		return
	}
	_, err = msA.callServerTool(agentManagerToolPrefix+"get_session", map[string]any{deleteSessionIDArg: id})
	p.check(err != nil, "app A's get_session of app B's Session: %v, want refused", err)
	_, err = msA.callServerTool(agentManagerToolPrefix+"delete_session", map[string]any{deleteSessionIDArg: id})
	p.check(err != nil, "app A's delete_session of app B's Session: %v, want refused", err)
	_, err = msB.callServerTool(agentManagerToolPrefix+"get_session", map[string]any{deleteSessionIDArg: id})
	p.check(err == nil, "app B's Session is still there: %v", err)
}

func (p *a2aEntryProof) check0(ok bool, format string, a ...any) bool {
	p.check(ok, format, a...)
	return ok
}

// share binds, or unbinds, app A as agent-platform:user in ns.
func (p *a2aEntryProof) share(ns string, on bool) error {
	if on {
		ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
		defer cancel()
		_, err := applyTyped(ctx, &rbacv1.RoleBinding{
			TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: organizationInventoryBindingKind},
			ObjectMeta: metav1.ObjectMeta{Name: a2aEntryShare, Namespace: ns, Labels: map[string]string{a2aEntryLabel: a2aEntryTestLabelValue}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: clusterRoleKind, Name: organizationUserRole},
			Subjects:   []rbacv1.Subject{appSubject(a2aEntryAppAID)},
		})
		return err
	}
	k, err := labKube()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	return k.clientset.RbacV1().RoleBindings(ns).Delete(ctx, a2aEntryShare, metav1.DeleteOptions{})
}

// serviceAccountToken is a short-lived token of a ServiceAccount.
func serviceAccountToken(ns, name string) (string, error) {
	k, err := labKube()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	expiry := int64(600)
	tr, err := k.clientset.CoreV1().ServiceAccounts(ns).CreateToken(ctx, name, &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &expiry}}, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	return tr.Status.Token, nil
}

// resolveNamespaces reads the default organization's namespace; the
// matrix's organizations add theirs as they are ensured.
func (p *a2aEntryProof) resolveNamespaces() error {
	ns, err := waitOrganizationReady(defaultOrganization)
	if err != nil {
		return err
	}
	p.ns[defaultOrganization] = ns
	return nil
}

// nsOf is an organization's namespace; "" before it is known.
func (p *a2aEntryProof) nsOf(org string) string { return p.ns[org] }

// a2aEntryMCPBinary is the static linux agentlab binary the stand-in's
// container runs: flag (--mcp-binary), else this one.
func a2aEntryMCPBinary(flag string) (string, error) {
	binary := flag
	if binary == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("locating this binary for the stand-in MCP server's container: %w (pass --mcp-binary)", err)
		}
		binary = exe
	}
	return binary, linuxStaticBinary(binary, "the stand-in MCP server", "--mcp-binary")
}

// appSubject is an application as the API server names it: the exchanged
// token's email is the application's name.
func appSubject(name string) rbacv1.Subject {
	return rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: apiserverUserPrefix + name}
}
