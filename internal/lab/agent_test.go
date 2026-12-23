package lab

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gopkg.in/yaml.v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The fixtures of the agent helper's tests: a spec with everything set, and
// the names of the shapes waitAgentReady is asked about.
const (
	testAgentName   = "probe"
	testSkillURL    = "https://github.com/giantswarm/agent-skills"
	testSkillName   = "runbooks"
	testCommit      = "0123456789abcdef0123456789abcdef01234567"
	testHeadCommit  = "89abcdef0123456789abcdef0123456789abcdef"
	testMusterURL   = "http://muster.agent-platform.svc.cluster.local:8090/mcp"
	testIconURL     = "https://avatars.example.test/probe.svg"
	testDescription = "a probe"
	testDisplay     = "Probe"
	testNoHarness   = "nobody"
	helmReleaseKind = "HelmRelease"
	fieldText       = "text"
)

func testSpec() agentSpec {
	return agentSpec{
		ChartLine: 4,
		Name:      testAgentName, ModelConfig: testModelConfig, DisplayName: testDisplay, Description: testDescription,
		SystemMessage: "Reply with pong.", IconURL: testIconURL, Toolset: []string{presetReadOnly, workflowIncidentTriage},
		Skills: []agentSkill{{Name: testSkillName, Path: testSkillName, Git: &gitSkill{URL: testSkillURL, Commit: testCommit}}},
	}
}

// TestCreateAgentArgs: create_agent's arguments are the spec's set fields
// only — the toolset as given, the skills as the list agent-manager takes —
// and a spec for another Harness is refused (agent-manager places every agent
// on the platform Harness).
func TestCreateAgentArgs(t *testing.T) {
	spec := testSpec()
	args, err := createAgentArgs(spec)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		nameKey: testAgentName, modelConfigKey: testModelConfig, displayNameKey: testDisplay, descriptionKey: testDescription,
		systemMessageKey: "Reply with pong.", iconURLKey: testIconURL, toolsetKey: spec.Toolset, skillsKey: spec.Skills,
	}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %v, want %v", args, want)
	}
	bare, err := createAgentArgs(agentSpec{Name: testAgentName, ModelConfig: testModelConfig})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(bare, map[string]any{nameKey: testAgentName, modelConfigKey: testModelConfig}) {
		t.Errorf("a bare spec composes %v", bare)
	}
	other, err := createAgentArgs(agentSpec{Name: testAgentName, ModelConfig: testModelConfig, Harness: testOtherHarness})
	if err != nil || other[harnessKey] != testOtherHarness {
		t.Errorf("another Harness through agent-manager: %v, %v", other, err)
	}
	platform, err := createAgentArgs(agentSpec{Name: testAgentName, ModelConfig: testModelConfig, Harness: kagentHarness})
	if _, named := platform[harnessKey]; err != nil || named {
		t.Errorf("the platform Harness named explicitly composes %v, %v: agent-manager's default needs no argument", platform, err)
	}
}

// TestAgentPluginJSON: a plugin without a selection omits skills, the
// Claude-format shape; an empty selection is sent as [], which enables
// nothing; plugins reach create_agent only when the spec has some.
func TestAgentPluginJSON(t *testing.T) {
	git := &gitSkill{URL: pluginExampleURL, Commit: pluginExampleCommit}
	for _, tc := range []struct {
		plugin agentPlugin
		want   string
	}{
		{agentPlugin{Git: git, Path: claudePluginPath}, `{"path":"` + claudePluginPath + `","git":{"url":"` + pluginExampleURL + `","commit":"` + pluginExampleCommit + `"}}`},
		{agentPlugin{Git: git, Skills: []string{}}, `{"git":{"url":"` + pluginExampleURL + `","commit":"` + pluginExampleCommit + `"},"skills":[]}`},
		{agentPlugin{Git: git, Skills: []string{pluginExampleSkill}}, `{"git":{"url":"` + pluginExampleURL + `","commit":"` + pluginExampleCommit + `"},"skills":["` + pluginExampleSkill + `"]}`},
	} {
		got, err := json.Marshal(tc.plugin)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tc.want {
			t.Errorf("%+v marshals to %s, want %s", tc.plugin, got, tc.want)
		}
	}
	bare, err := createAgentArgs(agentSpec{Name: testAgentName, ModelConfig: testModelConfig})
	if _, sent := bare[pluginsKey]; err != nil || sent {
		t.Errorf("a spec without plugins composes %v, %v", bare, err)
	}
	plugins := []agentPlugin{{Git: git, Skills: []string{pluginExampleSkill}}}
	args, err := createAgentArgs(agentSpec{Name: testAgentName, ModelConfig: testModelConfig, Plugins: plugins})
	if err != nil || !reflect.DeepEqual(args[pluginsKey], plugins) {
		t.Errorf("plugins compose %v, %v", args[pluginsKey], err)
	}
}

// TestAgentManifests: the direct writer composes agent-manager's two
// objects — the shared OCIRepository of the chart at 1.x and the agent's
// HelmRelease as the tenant ServiceAccount on the chart values, skills pinned
// without a ref, the Harness the template is placed on; a spec without a
// toolset renders no toolset key.
func TestAgentManifests(t *testing.T) {
	var source map[string]any
	if err := yaml.Unmarshal([]byte(agentOCIRepositoryManifest(agentChartRange)), &source); err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: source}
	url, _, _ := unstructured.NestedString(source, "spec", "url")
	semver, _, _ := unstructured.NestedString(source, "spec", "ref", "semver")
	if u.GetAPIVersion() != fluxOCIRepositoryAPIVersion || u.GetKind() != kindOCIRepository || u.GetName() != agentChartOCIRepository || u.GetNamespace() != kagentNamespace || url != agentChartURL || semver != agentChartRange {
		t.Errorf("OCIRepository:\n%s", agentOCIRepositoryManifest(agentChartRange))
	}

	spec := testSpec()
	spec.Skills[0].Git.Ref = "main"
	var release map[string]any
	if err := yaml.Unmarshal([]byte(agentHelmReleaseManifest(spec)), &release); err != nil {
		t.Fatalf("%v\n%s", err, agentHelmReleaseManifest(spec))
	}
	u = &unstructured.Unstructured{Object: release}
	sa, _, _ := unstructured.NestedString(release, "spec", "serviceAccountName")
	chartRef, _, _ := unstructured.NestedStringMap(release, "spec", "chartRef")
	if u.GetAPIVersion() != fluxHelmReleaseAPIVersion || u.GetKind() != helmReleaseKind || u.GetName() != testAgentName || u.GetNamespace() != kagentNamespace ||
		u.GetLabels()[managedByLabel] != managedByAgentlabValue || sa != kagentFluxServiceAccount ||
		!reflect.DeepEqual(chartRef, map[string]string{fieldKind: kindOCIRepository, nameKey: agentChartOCIRepository, fieldNamespace: kagentNamespace}) {
		t.Errorf("HelmRelease head:\n%s", agentHelmReleaseManifest(spec))
	}
	values, _, _ := unstructured.NestedMap(release, "spec", "values")
	toolset, _, _ := unstructured.NestedStringSlice(values, toolsKey)
	harness, _, _ := unstructured.NestedString(values, "agent", "harness")
	displayName, _, _ := unstructured.NestedString(values, "agent", displayNameKey)
	iconURL, _, _ := unstructured.NestedString(values, "agent", iconURLKey)
	modelConfig, _, _ := unstructured.NestedString(values, modelConfigKey, nameKey)
	skills, _, _ := unstructured.NestedSlice(values, skillsKey)
	if !reflect.DeepEqual(toolset, spec.Toolset) || harness != kagentHarness || displayName != testDisplay || iconURL != testIconURL || modelConfig != testModelConfig || len(skills) != 1 {
		t.Errorf("values = %v", values)
	}
	skill, _ := skills[0].(map[string]any)
	if commit, _, _ := unstructured.NestedString(skill, "git", "commit"); commit != testCommit {
		t.Errorf("skill = %v", skill)
	}
	if _, hasRef, _ := unstructured.NestedString(skill, "git", "ref"); hasRef {
		t.Errorf("the chart takes no ref, got %v", skill)
	}
	if got := skillCommits(values); !reflect.DeepEqual(got, map[string]string{testSkillName: testCommit}) {
		t.Errorf("skillCommits = %v", got)
	}

	unscoped := agentValues(agentSpec{Name: testAgentName, ModelConfig: testModelConfig, Harness: testNoHarness})
	if _, declared := unscoped[toolsKey]; declared {
		t.Errorf("a spec without a toolset renders one: %v", unscoped)
	}
	if harness, _, _ := unstructured.NestedString(unscoped, "agent", "harness"); harness != testNoHarness {
		t.Errorf("agent.harness = %q, want the spec's", harness)
	}
	if _, hasSkills := unscoped[skillsKey]; hasSkills {
		t.Errorf("a spec without skills renders some: %v", unscoped)
	}
	if _, hasAuth := unscoped[skillsGitAuthSecretRefKey]; hasAuth {
		t.Errorf("a spec without a GitAuthSecret renders %s: %v", skillsGitAuthSecretRefKey, unscoped)
	}
}

// TestAgentValuesGitAuthSecret: a spec's GitAuthSecret is the chart's
// skillsGitAuthSecretRef.name, which the chart renders as every git
// source's credentialRef.
func TestAgentValuesGitAuthSecret(t *testing.T) {
	spec := testSpec()
	spec.GitAuthSecret = skillHostSecret
	values := jsonRoundTrip(agentValues(spec)).(map[string]any)
	if got, _, _ := unstructured.NestedString(values, skillsGitAuthSecretRefKey, nameKey); got != skillHostSecret {
		t.Errorf("%s.name = %q, want %s (values %v)", skillsGitAuthSecretRefKey, got, skillHostSecret, values)
	}
}

// helmRelease seeds an agent's HelmRelease with values (as the apiserver
// stores them: JSON types) and one Ready condition ("" for none).
func helmRelease(name string, values map[string]any, ready, reason, message string) *unstructured.Unstructured {
	hr := customObject(fluxHelmReleaseGVK, kagentNamespace, name, map[string]string{managedByLabel: agentManagerFieldManager})
	_ = unstructured.SetNestedField(hr.Object, kagentFluxServiceAccount, "spec", "serviceAccountName")
	_ = unstructured.SetNestedField(hr.Object, map[string]any{fieldKind: kindOCIRepository, nameKey: agentChartOCIRepository, fieldNamespace: kagentNamespace}, "spec", "chartRef")
	if values != nil {
		raw, _ := json.Marshal(values)
		var stored map[string]any
		_ = json.Unmarshal(raw, &stored)
		_ = unstructured.SetNestedField(hr.Object, stored, "spec", "values")
	}
	if ready != "" {
		_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{fieldType: condReady, fieldStatus: ready, fieldReason: reason, fieldMessage: message}}, fieldStatus, "conditions")
	}
	_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"chartVersion": "1.0.5+cb7655f077c0", fieldStatus: "deployed"}}, fieldStatus, "history")
	_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{managerField: agentManagerFieldManager, operationField: "Apply"}, map[string]any{managerField: "helm-controller", operationField: "Update", "subresource": fieldStatus}}, "metadata", "managedFields")
	return hr
}

// TestReadAgentRelease: the release is read the way the proofs assert it —
// who wrote it, the chart it renders from, values.tools (declared or not,
// refused when not a list of selectors), the skills' pins, one string value, the
// deployed chart version, the Ready condition — and a missing one is the
// apiserver's NotFound.
func TestReadAgentRelease(t *testing.T) {
	values := agentValues(testSpec())
	odd := helmRelease("odd", map[string]any{toolsKey: presetReadOnly}, "", "", "")
	newFakeLab(t,
		helmRelease(testAgentName, values, conditionTrue, "InstallSucceeded", "Helm install succeeded"),
		helmRelease("unscoped", agentValues(agentSpec{Name: "unscoped", ModelConfig: testModelConfig}), condFalse, helmInstallFailed, retriesExhausted),
		odd,
	)
	release, err := readAgentRelease(testAgentName)
	if err != nil {
		t.Fatal(err)
	}
	toolset, declared, err := release.toolset()
	if err != nil || !declared || !reflect.DeepEqual(toolset, []string{presetReadOnly, workflowIncidentTriage}) {
		t.Errorf("toolset = %v %v %v", toolset, declared, err)
	}
	if !reflect.DeepEqual(release.managers, []string{agentManagerFieldManager, "helm-controller"}) || release.Spec.ChartRef.Name != agentChartOCIRepository || release.Spec.ServiceAccountName != kagentFluxServiceAccount {
		t.Errorf("release head = %+v managers %v", release.Spec, release.managers)
	}
	if got := release.skillCommits(); !reflect.DeepEqual(got, map[string]string{testSkillName: testCommit}) {
		t.Errorf("skillCommits = %v", got)
	}
	if release.value("agent", "harness") != kagentHarness || release.value("agent", "nope") != "" || release.chartVersion() != "1.0.5+cb7655f077c0" {
		t.Errorf("value/chartVersion: %q %q", release.value("agent", "harness"), release.chartVersion())
	}
	if status, reason, _ := release.ready(); status != conditionTrue || reason != "InstallSucceeded" {
		t.Errorf("ready = %q %q", status, reason)
	}
	unscoped, err := readAgentRelease("unscoped")
	if err != nil {
		t.Fatal(err)
	}
	if toolset, declared, err := unscoped.toolset(); err != nil || declared || toolset != nil {
		t.Errorf("an unscoped release: %v %v %v", toolset, declared, err)
	}
	if status, reason, message := unscoped.ready(); status != condFalse || reason != helmInstallFailed || message != retriesExhausted {
		t.Errorf("a failed release: %q %q %q", status, reason, message)
	}
	oddRelease, err := readAgentRelease("odd")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := oddRelease.toolset(); err == nil || !strings.Contains(err.Error(), "values.tools is not a list") {
		t.Errorf("a scalar toolset: %v", err)
	}
	if _, err := readAgentRelease("absent"); !apierrors.IsNotFound(err) {
		t.Errorf("a missing release: %v", err)
	}
	if url, semver, _, err := agentChartSource(); err == nil || url != "" || semver != "" {
		t.Errorf("no OCIRepository seeded, got %q %q %v", url, semver, err)
	}
}

// unadmittedTemplate seeds a template kagent has reported on (observed
// generation caught up) with no Harness admitting it.
func unadmittedTemplate(name string) *unstructured.Unstructured {
	template := customObject(gvkAgentTemplate, kagentNamespace, name, nil)
	template.SetGeneration(1)
	return template
}

// unresolvedAgent seeds an Agent on a Harness that does not exist, the way
// the controller reports it: ResolvedRefs False, Ready False.
func unresolvedAgent(name, harness string) *unstructured.Unstructured {
	agent := agentObjectSeed(name, harness)
	_ = unstructured.SetNestedField(agent.Object, int64(1), fieldStatus, "observedGeneration")
	_ = unstructured.SetNestedSlice(agent.Object, []any{
		map[string]any{fieldType: conditionResolvedRefs, fieldStatus: condFalse, fieldReason: "HarnessNotFound", fieldMessage: `Harness "` + harness + `" not found`},
		map[string]any{fieldType: condReady, fieldStatus: condFalse, fieldReason: "Blocked", fieldMessage: "blocked by ResolvedRefs"},
	}, fieldStatus, fieldConditions)
	return agent
}

// TestWaitAgentReady: the one wait ends Ready on the platform Harness's
// desired revision; terminal — with the reason — for an Agent on a Harness
// that does not exist, one referencing another Harness, an Agent condition
// the controller will not retry, and a release Helm gave up on; and keeps
// waiting (naming what it saw last) while a revision compiles, while the
// release has not rendered yet, while the template's Agent is not rendered
// yet, while the Agent has no status yet, and while nothing is there.
func TestWaitAgentReady(t *testing.T) {
	// A new revision compiling: Ready still True on the last successful
	// revision, the desired one ahead of it.
	compiling := readyAgentObject("compiling", kagentHarness, conditionTrue, "ActorTemplate golden snapshot is ready")
	_ = unstructured.SetNestedField(compiling.Object, "abc123", fieldStatus, fieldDesiredRevision)
	blocked := bootAgent("blocked", condFalse, readyReasonPending, "waiting")
	_ = unstructured.SetNestedSlice(blocked.Object, []any{
		map[string]any{fieldType: conditionResolvedRefs, fieldStatus: condFalse, fieldReason: "ModelConfigNotFound", fieldMessage: `ModelConfig "nope" not found`},
		map[string]any{fieldType: condReady, fieldStatus: condFalse, fieldReason: readyReasonPending, fieldMessage: "waiting"},
	}, fieldStatus, fieldConditions)
	newFakeLab(t,
		readyTemplate(testReadyName), readyAgentObject(testReadyName, kagentHarness, conditionTrue, "ActorTemplate golden snapshot is ready"),
		helmRelease(testReadyName, agentValues(testSpec()), conditionTrue, "InstallSucceeded", ""),
		unadmittedTemplate("unadmitted"), unresolvedAgent("unadmitted", testNoHarness),
		unadmittedTemplate("unpaired"),
		unadmittedTemplate("unobserved"), agentObjectSeed("unobserved", kagentHarness),
		readyTemplate("elsewhere"), readyAgentObject("elsewhere", "claude", conditionTrue, "ready"),
		unadmittedTemplate("pending"), bootAgent("pending", condFalse, readyReasonPending, "waiting for the ActorTemplate golden snapshot"),
		unadmittedTemplate("compiling"), compiling,
		unadmittedTemplate("blocked"), blocked,
		helmRelease("refused", nil, condFalse, helmInstallFailed, "values don't meet the specifications of the schema(s)"),
		helmRelease("rendering", nil, conditionTrue, "InstallSucceeded", ""),
	)
	r, err := waitAgentReady(testReadyName, 4*time.Second)
	if err != nil || !r.ready || r.terminal || r.template == nil || r.release == nil {
		t.Fatalf("a ready agent: %+v %v", r, err)
	}
	for _, tc := range []struct {
		name     string
		terminal bool
		reason   string
	}{
		{"unadmitted", true, "ResolvedRefs=False HarnessNotFound"},
		{"unpaired", false, "no Agent unpaired pairs it"},
		{"unobserved", false, "has not reported on Agent unobserved yet"},
		{"elsewhere", true, `references Harness "claude"`},
		{"blocked", true, "ResolvedRefs=False ModelConfigNotFound"},
		{"refused", true, "InstallFailed"},
		{"pending", false, "Ready=\"False\""},
		{"compiling", false, "revision abc123 compiling"},
		{"rendering", false, "not rendered yet"},
		{"absent", false, "neither a HelmRelease nor an AgentTemplate"},
	} {
		r, err := waitAgentReady(tc.name, pollInterval)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if r.ready || r.terminal != tc.terminal || !strings.Contains(r.reason, tc.reason) {
			t.Errorf("%s: ready=%v terminal=%v (want %v) reason %q (want %q)", tc.name, r.ready, r.terminal, tc.terminal, r.reason, tc.reason)
		}
		failure := r.failure(tc.name, pollInterval)
		if !strings.Contains(failure.Error(), tc.reason) || !strings.Contains(failure.Error(), "kubectl -n "+kagentNamespace) {
			t.Errorf("%s: the failure does not carry the reason and the hint: %v", tc.name, failure)
		}
		if tc.terminal != strings.Contains(failure.Error(), "failed for good") {
			t.Errorf("%s: the failure's verdict does not match terminal=%v: %v", tc.name, tc.terminal, failure)
		}
	}
}

// TestRemoveAgent: the cleanup takes the HelmRelease, the AgentTemplate and
// the RemoteMCPServer of the agent's name alike — present ones go, a missing
// agent is no failure — and agentExists sees any of the three.
func TestRemoveAgent(t *testing.T) {
	f := newFakeLab(t,
		helmRelease(testAgentName, agentValues(testSpec()), conditionTrue, "", ""),
		agentTemplateBinding(testAgentName, testAgentName),
		agentObjectSeed(testAgentName, kagentHarness),
		agentServer(testAgentName, presetReadOnly),
		agentServer("orphan", ""),
	)
	if !agentExists(testAgentName) || !agentExists("orphan") || agentExists("absent") {
		t.Fatal("agentExists disagrees with the store")
	}
	if err := removeAgent(testAgentName); err != nil {
		t.Fatal(err)
	}
	if err := removeAgent("absent"); err != nil {
		t.Errorf("a missing agent: %v", err)
	}
	if _, err := f.dyn.Tracker().Get(fluxHelmReleaseGVR, kagentNamespace, testAgentName); !apierrors.IsNotFound(err) {
		t.Errorf("HelmRelease still there: %v", err)
	}
	if _, err := f.dyn.Tracker().Get(gvrAgentTemplates, kagentNamespace, testAgentName); !apierrors.IsNotFound(err) {
		t.Errorf("AgentTemplate still there: %v", err)
	}
	if _, err := f.dyn.Tracker().Get(gvrAgents, kagentNamespace, testAgentName); !apierrors.IsNotFound(err) {
		t.Errorf("Agent still there: %v", err)
	}
	if _, err := f.dyn.Tracker().Get(gvrRemoteMCPServers, kagentNamespace, testAgentName); !apierrors.IsNotFound(err) {
		t.Errorf("RemoteMCPServer still there: %v", err)
	}
	if agentExists(testAgentName) {
		t.Error("agentExists still true after the remove")
	}
	if err := waitAgentRemoved(testAgentName); err != nil {
		t.Error(err)
	}
}

// renderedTemplate seeds what the chart renders for a spec: the template
// with the provenance label, the annotations, the model, the prompt and the
// binding of the agent's own server.
func renderedTemplate(spec agentSpec, server string) *unstructured.Unstructured {
	template := agentTemplateBinding(spec.Name, server)
	template.SetLabels(map[string]string{fluxHelmReleaseNameLabel: spec.Name})
	template.SetAnnotations(map[string]string{displayNameAnnotation: spec.DisplayName, iconURLAnnotation: spec.IconURL})
	_ = unstructured.SetNestedField(template.Object, spec.ModelConfig, "spec", modelConfigKey, nameKey)
	_ = unstructured.SetNestedField(template.Object, spec.SystemMessage, "spec", "systemPrompt")
	return template
}

// renderedAgent seeds the Agent the chart renders for a spec: the template
// of the spec's name paired with the spec's Harness, the provenance label.
func renderedAgent(spec agentSpec) *unstructured.Unstructured {
	agent := agentObjectSeed(spec.Name, spec.harnessValue())
	agent.SetLabels(map[string]string{fluxHelmReleaseNameLabel: spec.Name})
	return agent
}

// TestAssertAgentRender: the render passes for a bound agent whose server
// points at muster with the header and discovery off, and for a chat-only
// agent with neither; it fails naming the Agent's Harness, a missing header,
// another list than the default on an unscoped release, and an Authorization header.
func TestAssertAgentRender(t *testing.T) {
	spec := testSpec()
	chatOnly := agentSpec{Name: "chat", ModelConfig: testModelConfig, DisplayName: "Chat", Toolset: []string{presetNone}}
	unscoped := agentSpec{ChartLine: 4, Name: "unscoped", ModelConfig: testModelConfig}
	authzSpec := agentSpec{Name: "authz", ModelConfig: testModelConfig, Toolset: []string{presetReadOnly}}
	server := agentServer(spec.Name, strings.Join(spec.Toolset, ","))
	authz := agentServer("authz", presetReadOnly)
	_ = unstructured.SetNestedSlice(authz.Object, []any{map[string]any{nameKey: toolsetHeader, fieldValue: presetReadOnly}, map[string]any{nameKey: "Authorization", fieldValue: "Bearer static"}}, "spec", "headersFrom")
	mispaired := spec
	mispaired.Name, mispaired.Harness = "mispaired", "claude"
	newFakeLab(t,
		renderedTemplate(spec, spec.Name), renderedAgent(spec), server,
		renderedTemplate(chatOnly, ""), renderedAgent(chatOnly),
		renderedTemplate(unscoped, unscoped.Name), renderedAgent(unscoped), agentServer(unscoped.Name, presetReadOnly),
		renderedTemplate(authzSpec, "authz"), renderedAgent(authzSpec), authz,
		renderedTemplate(mispaired, "mispaired"), renderedAgent(mispaired),
	)
	read := func(name string) (*agentTemplate, *agentObject) {
		t.Helper()
		template, err := readAgentTemplate(name)
		if err != nil {
			t.Fatal(err)
		}
		agent, err := readAgent(name)
		if err != nil {
			t.Fatal(err)
		}
		return template, agent
	}
	check := func(name string, spec agentSpec, musterURL string) error {
		template, agent := read(name)
		return assertAgentRender(template, agent, spec, musterURL)
	}
	if err := check(spec.Name, spec, testMusterURL); err != nil {
		t.Errorf("a bound agent: %v", err)
	}
	if err := check(chatOnly.Name, chatOnly, testMusterURL); err != nil {
		t.Errorf("a chat-only agent: %v", err)
	}
	if err := check(unscoped.Name, unscoped, testMusterURL); err == nil || !strings.Contains(err.Error(), presetDefault) {
		t.Errorf("another list than the chart's default on an unscoped release: %v", err)
	}
	if err := check("authz", authzSpec, testMusterURL); err == nil || !strings.Contains(err.Error(), "Authorization") {
		t.Errorf("an Authorization header: %v", err)
	}
	mis := spec
	mis.Name = "mispaired"
	if err := check("mispaired", mis, testMusterURL); err == nil || !strings.Contains(err.Error(), `references Harness "claude"`) {
		t.Errorf("the wrong Harness: %v", err)
	}
	if err := check(spec.Name, spec, "http://elsewhere/mcp"); err == nil || !strings.Contains(err.Error(), "points at") {
		t.Errorf("another muster URL: %v", err)
	}
}

// TestHelmReleaseWriter: the direct writer applies the OCIRepository once
// (the first agent of the namespace creates it, the next reuses it) and one
// HelmRelease per agent, and refuses a git skill without a commit.
func TestHelmReleaseWriter(t *testing.T) {
	f := newFakeLab(t)
	written, err := helmReleaseWriter{}.createAgent(testSpec())
	if err != nil {
		t.Fatal(err)
	}
	if !written.HelmRelease || !written.OCIRepository {
		t.Errorf("first agent: %+v, want both created", written)
	}
	source := f.stored(t, fluxOCIRepositoryGVR, kagentNamespace, agentChartOCIRepository)
	if semver, _, _ := unstructured.NestedString(source.Object, "spec", "ref", "semver"); semver != agentChartRange {
		t.Errorf("OCIRepository tracks %q", semver)
	}
	release := f.stored(t, fluxHelmReleaseGVR, kagentNamespace, testAgentName)
	if toolset, _, _ := unstructured.NestedStringSlice(release.Object, "spec", "values", toolsetKey); !reflect.DeepEqual(toolset, testSpec().Toolset) {
		t.Errorf("HelmRelease values.toolset on chart %s = %v", agentChartRange, toolset)
	}
	second := agentSpec{Name: "second", ModelConfig: testModelConfig, Toolset: []string{presetNone}}
	written, err = helmReleaseWriter{}.createAgent(second)
	if err != nil {
		t.Fatal(err)
	}
	if !written.HelmRelease || written.OCIRepository {
		t.Errorf("second agent: %+v, want the OCIRepository reused", written)
	}
	unpinned := testSpec()
	unpinned.Skills[0].Git = &gitSkill{URL: testSkillURL, Ref: "main"}
	if _, err := (helmReleaseWriter{}).createAgent(unpinned); err == nil || !strings.Contains(err.Error(), "names no commit") {
		t.Errorf("an unpinned skill: %v", err)
	}
	if got := (helmReleaseWriter{}).String(); !strings.Contains(got, "HelmRelease") {
		t.Errorf("String() = %q", got)
	}
}

// fakeMuster answers muster's call_tool for one agent-manager tool: it
// records the tool's arguments and hands back the given envelope text as the
// tool's result.
func fakeMuster(t *testing.T, tool string, result string, isError bool) (*httptest.Server, *map[string]any) {
	t.Helper()
	var captured map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var rpc struct {
			ID     int `json:"id"`
			Params struct {
				Name      string `json:"name"`
				Arguments struct {
					Name      string         `json:"name"`
					Arguments map[string]any `json:"arguments"`
				} `json:"arguments"`
			} `json:"params"`
		}
		if err := json.Unmarshal(body, &rpc); err != nil || rpc.Params.Name != "call_tool" || rpc.Params.Arguments.Name != tool {
			t.Errorf("unexpected muster request: %s", body)
		}
		captured = rpc.Params.Arguments.Arguments
		envelope, _ := json.Marshal(map[string]any{"isError": isError, "content": []map[string]any{{fieldType: fieldText, fieldText: result}}})
		answer := rpcAnswer(rpc.ID, map[string]any{mcpContentKey: mcpTextContent(string(envelope))})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(answer)
	}))
	t.Cleanup(srv.Close)
	return srv, &captured
}

// TestAgentManagerWriter: the platform path calls x_agent-manager_create_agent
// through muster's call_tool with the spec's arguments and reads the report
// back (who the write ran as, which objects were created); agent-manager's
// refusal is the error.
func TestAgentManagerWriter(t *testing.T) {
	report, _ := json.Marshal(map[string]any{"requestedBy": testDevUser, "created": map[string]bool{"helmRelease": true, "ociRepository": false}})
	srv, captured := fakeMuster(t, agentManagerToolPrefix+"create_agent", string(report), false)
	writer := agentManagerWriter{&musterSession{client: srv.Client(), url: srv.URL, token: testToken}}
	written, err := writer.createAgent(testSpec())
	if err != nil {
		t.Fatal(err)
	}
	if written.RequestedBy != testDevUser || !written.HelmRelease || written.OCIRepository {
		t.Errorf("written = %+v", written)
	}
	want, _ := createAgentArgs(testSpec())
	if !reflect.DeepEqual(jsonValue(t, *captured), jsonValue(t, want)) {
		t.Errorf("arguments = %v, want %v", *captured, want)
	}
	if !strings.Contains(writer.String(), "create_agent") {
		t.Errorf("String() = %q", writer)
	}
	refusing, _ := fakeMuster(t, agentManagerToolPrefix+"create_agent", "invalid_request: toolset is required", true)
	if _, err := (agentManagerWriter{&musterSession{client: refusing.Client(), url: refusing.URL, token: testToken}}).createAgent(testSpec()); err == nil || !strings.Contains(err.Error(), "toolset is required") {
		t.Errorf("a refusal: %v", err)
	}
}

// jsonValue is v as JSON decodes it — the shape on the wire, whatever Go
// types composed it.
func jsonValue(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPortalCreateAgentReport: the portal's backend has already looked
// through call_tool's envelope — a 200 is create_agent's report itself, a
// refusal is Backstage's error body — so the writer reads the payload
// directly and relays the refusal's message.
func TestPortalCreateAgentReport(t *testing.T) {
	report, _ := json.Marshal(map[string]any{"requestedBy": testDevUser, "created": map[string]bool{"helmRelease": true, "ociRepository": false}})
	written, err := portalCreateAgentReport(http.StatusOK, report)
	if err != nil {
		t.Fatal(err)
	}
	if written.RequestedBy != testDevUser || !written.HelmRelease || written.OCIRepository {
		t.Errorf("written = %+v", written)
	}

	refusal, _ := json.Marshal(map[string]any{"error": map[string]any{fieldMessage: "invalid_request: toolset is required"}, "response": map[string]any{"statusCode": 500}})
	if _, err := portalCreateAgentReport(http.StatusInternalServerError, refusal); err == nil || !strings.Contains(err.Error(), "answered 500: invalid_request: toolset is required") {
		t.Errorf("refusal error = %v", err)
	}
	if _, err := portalCreateAgentReport(http.StatusBadGateway, []byte("upstream unavailable")); err == nil || !strings.Contains(err.Error(), "answered 502: upstream unavailable") {
		t.Errorf("non-JSON refusal error = %v", err)
	}
	if _, err := portalCreateAgentReport(http.StatusOK, []byte("")); err == nil || !strings.Contains(err.Error(), "not the expected JSON") {
		t.Errorf("empty payload error = %v", err)
	}
}

// retryingAgent is an Agent whose Ready condition reports crashed golden
// boot attempt of kagent's six, as a parent quotes its Shared child's.
func retryingAgent(attempt int) *agentObject {
	return &agentObject{Status: agentStatus{Conditions: []templateCondition{{
		Type: conditionReady, Status: condFalseStatus, Reason: readyReasonRetrying,
		Message: fmt.Sprintf("Agent kagent/hm-c: golden boot %d of 6 failed (GoldenActorCrashed: exit status 1); starting it over", attempt),
	}}}}
}

func TestGoldenBootAttempt(t *testing.T) {
	if got := goldenBootAttempt(&retryingAgent(3).Status); got != 3 {
		t.Errorf("retrying = %d, want 3", got)
	}
	failed := &agentStatus{Conditions: []templateCondition{{
		Type: conditionReady, Status: condFalseStatus, Reason: "ActorTemplateFailed",
		Message: "golden boot 6 of 6 failed (GoldenActorCrashed: exit status 1); no retries left",
	}}}
	if got := goldenBootAttempt(failed); got != 0 {
		t.Errorf("failed = %d, want 0 (terminal, not a retry)", got)
	}
	pending := &agentStatus{Conditions: []templateCondition{{
		Type: conditionReady, Status: condFalseStatus, Reason: readyReasonPending, Message: "waiting for the ActorTemplate golden snapshot",
	}}}
	if got := goldenBootAttempt(pending); got != 0 {
		t.Errorf("pending = %d, want 0", got)
	}
}

// TestWaitReadinessGoldenBootBudget: a boot that crashes every time outlives
// the timeout while kagent reports new crashes, and ends on its failure.
func TestWaitReadinessGoldenBootBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 10 * time.Minute
		started := time.Now()
		// A crash every 4 minutes, failed for good after the sixth: 24
		// minutes, past the timeout.
		read := func() (agentReadiness, error) {
			attempt := int(time.Since(started)/(4*time.Minute)) + 1
			if attempt > 6 {
				return agentReadiness{terminal: true, reason: "Ready=False ActorTemplateFailed: golden boot 6 of 6 failed"}, nil
			}
			return agentReadiness{agent: retryingAgent(attempt)}, nil
		}
		r, err := waitReadiness(read, timeout)
		if err != nil || !r.terminal || !strings.Contains(r.reason, "6 of 6") {
			t.Fatalf("waitReadiness = %+v, %v; want the terminal failure", r, err)
		}
		if r.elapsed < 24*time.Minute {
			t.Errorf("elapsed %s, want past the sixth crash at 24m", r.elapsed)
		}
	})
}

// TestWaitReadinessStalledRetry: a crash kagent stops reporting progress on
// ends the wait one timeout after it was first seen.
func TestWaitReadinessStalledRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 10 * time.Minute
		started := time.Now()
		read := func() (agentReadiness, error) {
			if time.Since(started) < 3*time.Minute {
				return agentReadiness{reason: readyReasonPending}, nil
			}
			return agentReadiness{agent: retryingAgent(1)}, nil
		}
		r, err := waitReadiness(read, timeout)
		if err != nil || r.ready || r.terminal {
			t.Fatalf("waitReadiness = %+v, %v; want a timeout", r, err)
		}
		if r.elapsed < 13*time.Minute || r.elapsed > 13*time.Minute+2*pollInterval {
			t.Errorf("elapsed %s, want one timeout after the crash at 3m", r.elapsed)
		}
	})
}

func TestWaitReadinessTimeoutWithoutCrash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, err := waitReadiness(func() (agentReadiness, error) { return agentReadiness{reason: readyReasonPending}, nil }, time.Minute)
		if err != nil || r.ready || r.elapsed < time.Minute || r.elapsed > time.Minute+pollInterval {
			t.Errorf("waitReadiness = %+v, %v; want a timeout after 1m", r, err)
		}
	})
}
