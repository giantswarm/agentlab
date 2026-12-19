package lab

import (
	"encoding/base64"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agentlab/internal/config"
)

// workflowIncidentTriage is a workflow selector the toolset fixtures share.
const workflowIncidentTriage = "workflow:incident-triage"

// The fixture pins Dex as its authorization server with the platform client,
// and ships the Secret that client is read from.
func TestOAuthFixtureRenderPinsDex(t *testing.T) {
	cfg := config.Default()
	out, err := renderTemplate(cfg, "oauth-fixture.yaml.tmpl", nil)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{
		"authorizationServer:",
		"issuer: " + cfg.MusterBaseURL(),
		"authorizationEndpoint: " + cfg.Issuer() + "/auth",
		"tokenEndpoint: " + cfg.Issuer() + "/token",
		"name: " + oauthFixtureServer + "-client",
		"scopes: openid profile email offline_access",
		"kind: Secret",
		"client-id: " + config.AgentPlatformClientID,
		"client-secret: " + config.AgentPlatformClientSecret,
		renderedNoForwardToken,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("rendered fixture lacks %q:\n%s", want, s)
		}
	}
}

// Dex lists muster's proxy callback on the platform client, next to the
// server-role callback and Backstage's handler.
func TestDexRenderRegistersProxyCallback(t *testing.T) {
	cfg := config.Default()
	out, err := renderTemplate(cfg, "dex.yaml.tmpl", nil)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{
		cfg.MusterBaseURL() + oauthProxyCallbackPath,
		cfg.MusterBaseURL() + "/oauth/callback",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("rendered Dex config lacks the redirect URI %q", want)
		}
	}
}

func TestToolNamesInReply(t *testing.T) {
	cases := []struct {
		reply string
		want  []string
	}{
		{"x_mcp-kubernetes_list\nx_mcp-kubernetes_get\nworkflow_lab-cluster-overview", []string{"workflow_lab-cluster-overview", "x_mcp-kubernetes_get", "x_mcp-kubernetes_list"}},
		{"Here are the tools:\n- `x_mcp-kubernetes_list`\n- `core_workflow_list`", []string{"core_workflow_list", "x_mcp-kubernetes_list"}},
		{"x_a_b, x_a_b, x_c_d", []string{"x_a_b", "x_c_d"}},
		{"NO_TOOLS", nil},
		{"I have no tools available.", nil},
	}
	for _, tc := range cases {
		if got := toolNamesInReply(tc.reply); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("toolNamesInReply(%q) = %v, want %v", tc.reply, got, tc.want)
		}
	}
}

// preset:read-only is the readOnlyHint predicate over the catalogue, kind
// included: an annotated core read belongs to it, an unannotated core write,
// a workflow without the derived hint and an un-annotated server tool do not.
func TestReadOnlySetMismatch(t *testing.T) {
	yes, no := true, false
	ro := &toolAnnotations{ReadOnlyHint: &yes}
	rw := &toolAnnotations{ReadOnlyHint: &no}
	kindTool, kindWorkflow, kindCore := "tool", "workflow", "core"
	list, writer, query, mutating := "x_k8s_list", "x_manager_delete", "workflow_query", "workflow_mutating"
	coreRead, coreWrite := "core_config_get", "core_workflow_delete"
	catalogue := []toolInfo{
		{Name: list, Kind: kindTool, Annotations: ro},
		{Name: writer, Kind: kindTool, Annotations: rw},
		{Name: "x_legacy_probe", Kind: kindTool},
		{Name: query, Kind: kindWorkflow, Annotations: ro},
		{Name: mutating, Kind: kindWorkflow},
		{Name: coreRead, Kind: kindCore, Annotations: ro},
		{Name: coreWrite, Kind: kindCore, Annotations: rw},
		{Name: "core_unannotated", Kind: kindCore},
	}
	var resolved []toolInfo
	for _, tool := range catalogue {
		if tool.Annotations.readOnly() {
			resolved = append(resolved, tool)
		}
	}
	if missing, extra := readOnlySetMismatch(catalogue, resolved); len(missing)+len(extra) != 0 {
		t.Fatalf("the annotated tools themselves mismatch: missing %v, extra %v", missing, extra)
	}
	if got, want := (&filterToolsResponse{Tools: resolved}).names(), []string{coreRead, query, list}; !reflect.DeepEqual(got, want) {
		t.Fatalf("resolved %v, want %v", got, want)
	}

	// The pre-5.13 rule (kind core never in the preset) would leave the
	// annotated read out; a preset carrying a write has an extra.
	missing, extra := readOnlySetMismatch(catalogue, []toolInfo{catalogue[0], catalogue[3], catalogue[6]})
	if !reflect.DeepEqual(missing, []string{coreRead}) || !reflect.DeepEqual(extra, []string{coreWrite}) {
		t.Errorf("missing %v, extra %v; want [%s] and [%s]", missing, extra, coreRead, coreWrite)
	}

	// A catalogue whose core tools carry no annotations puts none in the
	// preset — an empty share of core tools is then not a mismatch.
	bare := []toolInfo{catalogue[0], catalogue[3], {Name: coreRead, Kind: kindCore}, {Name: coreWrite, Kind: kindCore}}
	if missing, extra := readOnlySetMismatch(bare, bare[:2]); len(missing)+len(extra) != 0 {
		t.Errorf("bare core tools: missing %v, extra %v", missing, extra)
	}
}

// What the read-only agent reports is judged against the resolved set: a
// read-only core tool is fine, a catalogue tool outside the set is the
// missing header, a name the catalogue never had is noise.
func TestNamesOutside(t *testing.T) {
	coreRead, coreWrite, mutating, list, made := "core_config_get", "core_workflow_delete", "workflow_mutating", "x_k8s_list", "x_made_up"
	toolset := []string{coreRead, "workflow_query", list}
	catalogue := append([]string{coreWrite, mutating, "x_manager_delete"}, toolset...)
	outside, unknown := namesOutside([]string{coreRead, coreWrite, list, made, mutating}, toolset, catalogue)
	if !reflect.DeepEqual(outside, []string{coreWrite, mutating}) {
		t.Errorf("outside = %v", outside)
	}
	if !reflect.DeepEqual(unknown, []string{made}) {
		t.Errorf("unknown = %v", unknown)
	}
	if outside, unknown := namesOutside(toolset, toolset, catalogue); len(outside)+len(unknown) != 0 {
		t.Errorf("the toolset itself: outside %v, unknown %v", outside, unknown)
	}
}

func TestSessionIDInChallenge(t *testing.T) {
	state := base64.RawURLEncoding.EncodeToString([]byte(`{"session_id":"ext-0123abcd","user_id":"u","server_name":"lab-oauth-fixture"}`))
	got := sessionIDInChallenge("https://muster.127.0.0.1.nip.io/oauth/proxy/start?state=" + state)
	if got != "ext-0123abcd" {
		t.Errorf("sessionIDInChallenge = %q", got)
	}
	if got := sessionIDInChallenge("https://muster.127.0.0.1.nip.io/oauth/proxy/start"); got != "" {
		t.Errorf("no state must give no session id, got %q", got)
	}
}

// Before the sign-in, the fixture's toolset must point at the sign-in: the
// server under toolset_requiring_auth and its tool answering auth_required
// with the link; the old "outside the toolset" refusal fails the proof.
func TestJudgeSignedOutFixture(t *testing.T) {
	pending := &filterToolsResponse{ToolsetRequiringAuth: []pendingServer{{Name: oauthFixtureServer, ToolPrefix: "x_" + oauthFixtureServer + "_"}}}
	challenge := func(status, server, authURL string) *toolEnvelope {
		env := &toolEnvelope{IsError: true, StructuredContent: map[string]any{"status": status, serverKey: server, "authUrl": authURL}}
		env.Content = append(env.Content, struct {
			Text string `json:"text"`
		}{Text: "auth_required: server '" + server + "' requires authentication"})
		return env
	}
	link := "https://muster.127.0.0.1.nip.io" + oauthProxyStartPath + "?state=x"
	if err := judgeSignedOutFixture(pending, challenge(statusAuthRequired, oauthFixtureServer, link)); err != nil {
		t.Errorf("the sign-in answer must pass: %v", err)
	}
	refused := &toolEnvelope{IsError: true}
	refused.Content = append(refused.Content, struct {
		Text string `json:"text"`
	}{Text: `tool "` + fixtureSignedOutTool + `" is outside the toolset [` + toolsetFixtureSelector + `]`})
	for name, tc := range map[string]struct {
		r   *filterToolsResponse
		env *toolEnvelope
	}{
		"outside the toolset":      {pending, refused},
		"not listed as pending":    {&filterToolsResponse{}, challenge(statusAuthRequired, oauthFixtureServer, link)},
		"another server's sign-in": {pending, challenge(statusAuthRequired, "other", link)},
		"no sign-in link":          {pending, challenge(statusAuthRequired, oauthFixtureServer, "")},
		"a status other than auth": {pending, challenge("connected", oauthFixtureServer, link)},
	} {
		if err := judgeSignedOutFixture(tc.r, tc.env); err == nil {
			t.Errorf("%s must fail the proof", name)
		}
	}
}

// A streamed MCP answer may carry a notification frame before the response;
// the response frame is the one that counts.
func TestParseMCPResponsePicksTheResponseFrame(t *testing.T) {
	raw := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":1}}\n\n" +
		"event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}\n\n")
	res, err := parseMCPResponse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if innerText(res) != "ok" {
		t.Fatalf("picked the wrong frame: %v", res)
	}
	errRaw := []byte("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\ndata: {\"jsonrpc\":\"2.0\",\"id\":3,\"error\":{\"code\":-1,\"message\":\"boom\"}}\n")
	res, err = parseMCPResponse(errRaw)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res["error"]; !ok {
		t.Fatalf("error frame not picked: %v", res)
	}
	if _, err := parseMCPResponse([]byte("nothing here")); err == nil {
		t.Fatal("garbage must fail")
	}
}

// agentTemplateBinding seeds an agent's AgentTemplate binding one
// RemoteMCPServer ("" for a template without tools).
func agentTemplateBinding(name, server string) *unstructured.Unstructured {
	template := customObject(gvkAgentTemplate, kagentNamespace, name, nil)
	if server != "" {
		_ = unstructured.SetNestedSlice(template.Object, []any{map[string]any{
			"mcp": map[string]any{"server": map[string]any{fieldKind: remoteMCPServerKind, nameKey: server}},
		}}, "spec", "tools")
	}
	return template
}

// agentServer seeds an agent's own RemoteMCPServer the way the chart renders
// it — named after the agent, pointing at muster, discovery off, rendered by
// the agent's release — with the toolset header as a literal value ("" for a
// release that declares no toolset: no header at all).
func agentServer(agent, header string) *unstructured.Unstructured {
	rms := customObject(gvkRemoteMCPServer, kagentNamespace, agent, map[string]string{discoveryLabel: discoveryDisabledValue, fluxHelmReleaseNameLabel: agent})
	_ = unstructured.SetNestedField(rms.Object, testMusterURL, "spec", "url")
	if header != "" {
		_ = unstructured.SetNestedSlice(rms.Object, []any{map[string]any{nameKey: toolsetHeader, fieldValue: header}}, "spec", "headersFrom")
	}
	return rms
}

// TestToolsetHeaderOf: the header is read off the RemoteMCPServer the
// template binds — a literal value, a Secret key on an older one, none for a
// release without a toolset — and a template binding no server (chat-only)
// or a missing server is an error that says so.
func TestToolsetHeaderOf(t *testing.T) {
	secretServer := agentServer(toolsetsAgentFull, "")
	_ = unstructured.SetNestedSlice(secretServer.Object, []any{map[string]any{
		nameKey: toolsetHeader, "valueFrom": map[string]any{fieldTypeKey: "Secret", nameKey: "toolset-full", fieldKey: "toolset"},
	}}, "spec", "headersFrom")
	newFakeLab(t,
		agentTemplateBinding(toolsetsAgentReadOnly, toolsetsAgentReadOnly),
		agentServer(toolsetsAgentReadOnly, presetReadOnly),
		agentTemplateBinding(toolsetsAgentUnscoped, toolsetsAgentUnscoped),
		agentServer(toolsetsAgentUnscoped, ""),
		agentTemplateBinding(toolsetsAgentNone, ""),
		agentTemplateBinding(toolsetsAgentOAuth, toolsetsAgentOAuth),
		agentTemplateBinding(toolsetsAgentFull, toolsetsAgentFull),
		secretServer,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: kagentNamespace, Name: "toolset-full"}, Data: map[string][]byte{"toolset": []byte(presetFull)}},
	)
	for _, tc := range []struct {
		agent, want string
		found       bool
		wantErr     string
	}{
		{toolsetsAgentReadOnly, presetReadOnly, true, ""},
		{toolsetsAgentUnscoped, "", false, ""},
		{toolsetsAgentFull, presetFull, true, ""},
		{toolsetsAgentNone, "", false, "no MCP server binding"},
		{toolsetsAgentOAuth, "", false, "the bound RemoteMCPServer " + toolsetsAgentOAuth},
	} {
		template, err := waitAgentTemplate(tc.agent)
		if err != nil {
			t.Fatal(err)
		}
		header, found, err := toolsetHeaderOf(template)
		switch {
		case tc.wantErr != "":
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: header %q, err %v; want an error containing %q", tc.agent, header, err, tc.wantErr)
			}
		case err != nil || header != tc.want || found != tc.found:
			t.Errorf("%s: header %q found %v, err %v; want %q found %v", tc.agent, header, found, err, tc.want, tc.found)
		}
	}
}

// TestModelConfigSummary: the summary is the proof's jsonpath line —
// provider, model, the endpoint field the provider uses, the backend and
// managed-by labels — so the provider and label assertions read it as before.
func TestModelConfigSummary(t *testing.T) {
	mc := customObject(gvkModelConfig, kagentNamespace, "qwen", map[string]string{
		"model-manager.giantswarm.io/backend": "ollama", managedByLabel: modelManagerMCPServer})
	_ = unstructured.SetNestedField(mc.Object, config.ProviderOllama, "spec", "provider")
	_ = unstructured.SetNestedField(mc.Object, "qwen2.5:0.5b", "spec", "model")
	_ = unstructured.SetNestedField(mc.Object, "http://host:11434", "spec", "ollama", "host")
	if got, want := modelConfigSummary(mc), "Ollama qwen2.5:0.5b http://host:11434 backend=ollama managed-by=model-manager"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	bare := customObject(gvkModelConfig, kagentNamespace, "bare", nil)
	if got, want := modelConfigSummary(bare), "   backend= managed-by="; got != want {
		t.Errorf("bare summary = %q, want %q", got, want)
	}
	newFakeLab(t, mc)
	if !modelConfigExists("qwen") || modelConfigExists("absent") {
		t.Error("modelConfigExists disagrees with the store")
	}
}

// A tool answering auth_required, by its status or its text, asks for the
// person's sign-in; a result or another refusal does not.
func TestAnswersAuthRequired(t *testing.T) {
	answer := func(isError bool, text string, structured map[string]any) *toolEnvelope {
		env := &toolEnvelope{IsError: isError, StructuredContent: structured}
		env.Content = append(env.Content, struct {
			Text string `json:"text"`
		}{Text: text})
		return env
	}
	for name, tc := range map[string]struct {
		env  *toolEnvelope
		want bool
	}{
		"by its status":   {answer(true, "Authentication Required", map[string]any{crStatus: statusAuthRequired}), true},
		"by its text":     {answer(true, "auth_required: server 'k' requires authentication", nil), true},
		"a list answer":   {answer(false, `{"items":[]}`, nil), false},
		"another refusal": {answer(true, `tool "x" is outside the toolset [preset:none]`, nil), false},
	} {
		if got := answersAuthRequired(tc.env); got != tc.want {
			t.Errorf("%s: answersAuthRequired = %t, want %t", name, got, tc.want)
		}
	}
}

func TestPortalClientOf(t *testing.T) {
	dedicated := labConfig(true, true, false, false, false)
	dedicated.Platform.ChartVersion = "4.188.0-rc.2"
	got := portalClientOf(dedicated)
	require.Equal(t, config.BackstageClientID, got.id)
	require.Equal(t, config.BackstageClientSecret, got.secret)
	require.Contains(t, strings.Fields(got.scope), crossClientScopePrefix+config.AgentPlatformClientID)

	shared := labConfig(true, true, false, false, false)
	shared.Platform.ChartVersion = "4.188.0-rc.1"
	got = portalClientOf(shared)
	require.Equal(t, config.AgentPlatformClientID, got.id)
	require.Equal(t, musterLoginScopes, got.scope)
}
