package lab

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agentlab/internal/config"
)

// agentsTestAgent is the throwaway agent the proof creates, updates and
// deletes through agent-manager; agentsTestUnadmitted the template it places
// on no Harness (the direct writer, user story 14).
const (
	agentsTestAgent      = "agentlab-agents-test"
	agentsTestUnadmitted = agentsTestAgent + "-unadmitted"
	agentsTestViewer     = agentsTestAgent + "-viewer"
	// agentsTestNoHarness is the admission-label value nothing admits.
	agentsTestNoHarness = "agentlab-no-such-harness"
	// agentsTestIconURL is the avatar the proof declares, asserted as the
	// icon-url annotation on the render.
	agentsTestIconURL = "https://avatars.127.0.0.1.nip.io/agentlab-agents-test.svg"
)

// agentsTestToolset is the toolset the proof declares: the read-only preset,
// the smallest one that still gives the agent tools.
const agentsTestToolset = "preset:read-only"

// agentsTestReadyTimeout bounds the golden boot of the proof's agent: it
// carries a git skill, which the Go ADK fetches before it serves readyz.
const agentsTestReadyTimeout = 5 * time.Minute

// agentDescriptionValuePath is the changed path update_agent reports for a
// new description (the chart value).
const agentDescriptionValuePath = "agent.description"

// agentManagerServiceAccount is the ServiceAccount the umbrella's agent-manager
// Deployment runs with (fullnameOverride: agent-manager).
const agentManagerServiceAccount = "system:serviceaccount:" + platformNamespace + ":" + agentManagerMCPServer

// baselineServiceAccount is a ServiceAccount no binding names: what it may do
// is what every ServiceAccount may — discovery, the self-subject reviews, and
// whatever a cluster's bootstrap policy hands system:authenticated (the
// trust-bundle discovery once the ClusterTrustBundle gate is on). The
// agent-manager ServiceAccount's permissions of its own are what it holds
// beyond that.
const baselineServiceAccount = "system:serviceaccount:" + platformNamespace + ":agentlab-nobody"

// AgentsTest is the headless proof that agent-manager acts as the signed-in
// user and writes the Generic chart 1.x contract, through the platform path
// only (Dex id_token -> muster -> call_tool x_agent-manager_*). First, a
// golden whose skill comes from a private repository boots with the skill
// host fixture's credential (proveAgentsTestPrivateSkill). Then get_info
// reports identity caller on the 1.x chart and the platform Harness; the
// admin's create -> ready -> turn -> update -> refreshSkills -> plugins -> delete round
// trip succeeds with requestedBy set — the HelmRelease written by
// agent-manager (its field manager, values.tools the anchor, the skill
// pinned to a commit) next to the OCIRepository on the chart line agent-manager declares (its
// --agent-chart-semver), the installed chart on that line, the render an
// AgentTemplate carrying the display-name and icon-url annotations and its
// skill, the Agent pairing it with the platform Harness, Ready, the per-agent
// RemoteMCPServer carrying the toolset header; get_agent_status agrees with
// the Agent's status for ready and for an Agent on a Harness that does not
// exist; a
// viewers-group user's create is refused by the kind apiserver as
// User "oidc:viewer@lab.local" (the view role writes no HelmReleases); and the
// agent-manager ServiceAccount holds nothing beyond API discovery. Leaves
// nothing behind.
func AgentsTest(cfg *config.Config, email string, opts AgentsTestOptions) error {
	if err := useClusterKubeconfig(cfg); err != nil {
		return err
	}
	if !cfg.Platform.Enabled || !cfg.Platform.Agents {
		return fmt.Errorf("platform.agents is off in %s — enable it and run `agentlab platform` first", config.File)
	}
	user := cfg.FindUser(email)
	if user == nil {
		return fmt.Errorf("no user %q in %s", email, config.File)
	}
	if err := checkApiserverOIDC(cfg); err != nil {
		return err
	}
	fixture, err := SkillsFixture{}.resolve()
	if err != nil {
		return err
	}

	step("Logging in to Dex as %s", email)
	token, err := passwordGrant(cfg, config.AgentPlatformClientID, config.AgentPlatformClientSecret,
		user.Email, user.Password, musterLoginScopes)
	if err != nil {
		return err
	}
	note("got an id_token")

	step("MCP tools through muster (%s*)", agentManagerToolPrefix)
	session, err := openMusterSession(cfg, token, "agents-test")
	if err != nil {
		return err
	}
	tools, err := session.listTools()
	if err != nil {
		return err
	}
	var amTools []string
	for _, t := range tools {
		if strings.HasPrefix(t, agentManagerToolPrefix) {
			amTools = append(amTools, strings.TrimPrefix(t, agentManagerToolPrefix))
		}
	}
	if len(amTools) == 0 {
		return fmt.Errorf("muster aggregates no %s tools; check `kubectl -n %s get mcpservers.muster.giantswarm.io %s` and `agentlab logs muster`", agentManagerToolPrefix, platformNamespace, agentManagerMCPServer)
	}
	slices.Sort(amTools)
	note("%d tools: %s", len(amTools), strings.Join(amTools, ", "))

	chartLine, err := agentChartDeclared()
	if err != nil {
		return err
	}
	step("%sget_info — expecting identity caller on the agent chart %s (agent-manager's --agent-chart-semver) and Harness %s", agentManagerToolPrefix, chartLine, kagentHarness)
	info, err := readAgentManagerInfo(session)
	if err != nil {
		return err
	}
	if info.Identity != "caller" || !info.Capabilities["writesAsCaller"] {
		return fmt.Errorf("agent-manager reports identity=%q writesAsCaller=%v: it is not running with downstream OAuth (umbrella agent-manager.oauth.downstream)", info.Identity, info.Capabilities["writesAsCaller"])
	}
	if got := info.APIVersions.AgentTemplate; got != agentTemplateAPIVersion {
		return fmt.Errorf("agent-manager composes apiVersions.agentTemplate=%q, the platform's agents are %s AgentTemplates paired by an Agent — this agent-manager does not speak this kagent API", got, agentTemplateAPIVersion)
	}
	if info.Chart.OCIURL != agentChartURL {
		return fmt.Errorf("agent-manager tracks the agent chart %s, wanted %s", info.Chart.OCIURL, agentChartURL)
	}
	if err := checkAgentChartLine("get_info's chart", info.Chart.Semver, chartLine); err != nil {
		return err
	}
	if info.Harness.Name != kagentHarness {
		return fmt.Errorf("agent-manager places agents on Harness %q, the platform Harness is %s", info.Harness.Name, kagentHarness)
	}
	musterURL := firstNonEmpty(info.Muster.URL, defaultMusterMCPURL)
	note("version %s, identity %s, chart %s@%s (latest %s, schema %s from %s), Harness %s, muster.url %s, flux.serviceAccountName %q, default namespace %s",
		info.Version, info.Identity, info.Chart.OCIURL, info.Chart.Semver, firstNonEmpty(info.Chart.LatestVersion, "unread"), info.Chart.SchemaVersion, info.Chart.SchemaSource,
		info.Harness.Name, musterURL, info.Flux.ServiceAccountName, info.Namespaces.Default)

	step("%slist_model_configs", agentManagerToolPrefix)
	modelConfig, err := agentManagerModelConfig(session)
	if err != nil {
		return err
	}
	note("using ModelConfig %s", modelConfig)

	// Leftovers of an aborted run first, and everything this run creates on
	// every exit path.
	cleanup := func() {
		for _, name := range []string{agentsTestAgent, agentsTestUnadmitted, agentsTestViewer, agentsTestPrivate} {
			if !agentExists(name) {
				continue
			}
			note("cleanup: removing %s", name)
			if err := removeAgent(name); err != nil {
				note("cleanup: %v", err)
			}
		}
	}
	cleanup()
	defer cleanup()

	// A golden whose skill comes from a private repository needs no turn and
	// no agent-manager write: it goes first, so a later step cannot hide it.
	privateVerdict, err := proveAgentsTestPrivateSkill(cfg, modelConfig, opts)
	if err != nil {
		return err
	}

	step("%slist_skills — the head commit of %s (the commit refreshSkills re-pins to)", agentManagerToolPrefix, fixture.Repo)
	// agent-manager reads GitHub for this and for the create_agent pin
	// below; its window is this machine's (githubwindow.go) — printed, and
	// waited for once when exhausted.
	if err := awaitGitHubWindow("agent-manager's skill resolution", 1, false); err != nil {
		return err
	}
	head, err := agentManagerSkillHead(session, fixture)
	if err != nil {
		return err
	}
	note("%s @ %.12s lists skill %s (path %s)", fixture.Repo, head, fixture.name(), fixture.Skill)

	// Every agent declares a toolset (agent-manager refuses a create without
	// one, naming the shipped presets); agents-test is the platform path, so
	// it declares the read-only preset and asserts the refusal.
	spec := agentSpec{
		Name: agentsTestAgent, ModelConfig: modelConfig, DisplayName: agentsTestDisplayName, IconURL: agentsTestIconURL,
		Description:   "Throwaway agent of `agentlab agents-test`; deleted by the same run.",
		SystemMessage: skillsTestSystemPrompt,
		Skills:        []agentSkill{{Name: fixture.name(), Path: fixture.Skill, Git: &gitSkill{URL: fixture.Repo, Commit: fixture.Commit}}},
	}
	step("%screate_agent %s without a toolset — expecting the refusal naming the presets", agentManagerToolPrefix, agentsTestAgent)
	if _, err := (agentManagerWriter{session}).createAgent(spec); err == nil {
		return fmt.Errorf("create_agent without a toolset was accepted; agent-manager requires one")
	} else if !strings.Contains(err.Error(), toolsetKey) || !strings.Contains(err.Error(), presetNone) {
		return fmt.Errorf("the refusal does not name the toolset contract: %w", err)
	} else {
		note("refused: %s", excerpt(err.Error(), 200))
	}
	if agentExists(agentsTestAgent) {
		return fmt.Errorf("something of %s exists although the create was refused", agentsTestAgent)
	}

	step("%screate_agent %s as %s: toolset [%s], skill %s @ %.12s", agentManagerToolPrefix, agentsTestAgent, user.Email, agentsTestToolset, fixture.name(), fixture.Commit)
	spec.Toolset = []string{agentsTestToolset}
	written, err := (agentManagerWriter{session}).createAgent(spec)
	if err != nil {
		return err
	}
	if !written.HelmRelease {
		return fmt.Errorf("create_agent reported no HelmRelease written")
	}
	if written.RequestedBy != user.Email {
		return fmt.Errorf("create_agent carries requestedBy=%q, wanted %q: agent-manager did not learn the caller from the forwarded token", written.RequestedBy, user.Email)
	}
	note("HelmRelease written (OCIRepository created: %v), requestedBy=%s", written.OCIRepository, written.RequestedBy)

	step("The HelmRelease is agent-manager's write (field manager %s) on the chart at %s; its tool list is the anchor, the skill is pinned", agentManagerFieldManager, chartLine)
	release, err := readAgentRelease(agentsTestAgent)
	if err != nil {
		return err
	}
	if !slices.Contains(release.managers, agentManagerFieldManager) {
		return fmt.Errorf("HelmRelease %s has no %s field manager: %q", agentsTestAgent, agentManagerFieldManager, release.managers)
	}
	if release.Spec.ChartRef.Kind != kindOCIRepository || release.Spec.ChartRef.Name != agentChartOCIRepository {
		return fmt.Errorf("HelmRelease %s renders from chartRef %+v, wanted the OCIRepository %s of the namespace", agentsTestAgent, release.Spec.ChartRef, agentChartOCIRepository)
	}
	toolset, declared, err := release.toolset()
	if err != nil {
		return err
	}
	if !declared || !slices.Equal(toolset, spec.Toolset) {
		return fmt.Errorf("HelmRelease %s carries the tool list %v (declared %v), wanted %v", agentsTestAgent, toolset, declared, spec.Toolset)
	}
	if got := release.value("agent", "harness"); got != kagentHarness {
		return fmt.Errorf("HelmRelease %s carries values.agent.harness=%q, wanted %s (the Agent's harnessRef)", agentsTestAgent, got, kagentHarness)
	}
	if got := release.skillCommits()[fixture.name()]; got != fixture.Commit {
		return fmt.Errorf("HelmRelease %s pins skill %s at %q, wanted %s", agentsTestAgent, fixture.name(), got, fixture.Commit)
	}
	chartURL, chartRange, sourceManagers, err := agentChartSource()
	if err != nil {
		return fmt.Errorf("the namespace's OCIRepository %s: %w", agentChartOCIRepository, err)
	}
	if chartURL != agentChartURL {
		return fmt.Errorf("OCIRepository %s tracks %s, wanted %s", agentChartOCIRepository, chartURL, agentChartURL)
	}
	if err := checkAgentChartLine("OCIRepository "+agentChartOCIRepository, chartRange, chartLine); err != nil {
		return err
	}
	logCtx, cancelLogs := context.WithTimeout(context.Background(), 60*time.Second)
	events, _ := podLogs(logCtx, platformNamespace, "deploy/"+agentManagerMCPServer, agentManagerMCPServer, 5*time.Minute)
	cancelLogs()
	claims, err := decodeJWTClaims(token)
	if err != nil {
		return err
	}
	issuer, subject := stringAt(claims, "iss"), stringAt(claims, claimSubject)
	if !managerLogNamesUser(events, user.Email, issuer, subject) {
		return fmt.Errorf("agent-manager's log carries no line naming %s (user.issuer=%s user.subject=%s, or caller=%s) for the create", user.Email, issuer, subject, user.Email)
	}
	note("HelmRelease managers %q, chartRef OCIRepository/%s, serviceAccountName %q, tool list %v, agent.harness %s, skill %s @ %.12s; OCIRepository %s -> %s @ %s (managers %q); agent-manager logged the write as %s",
		release.managers, release.Spec.ChartRef.Name, release.Spec.ServiceAccountName, toolset, kagentHarness, fixture.name(), fixture.Commit, agentChartOCIRepository, chartURL, chartRange, sourceManagers, user.Email)

	step("The render: AgentTemplate %s with the display-name and icon-url annotations, Agent %s pairing it with Harness %s, its RemoteMCPServer %s carrying %s", agentsTestAgent, agentsTestAgent, kagentHarness, agentsTestAgent, toolsetHeader)
	template, agent, err := waitAgentRender(agentsTestAgent)
	if err != nil {
		return err
	}
	if err := assertAgentRender(template, agent, spec, musterURL); err != nil {
		return err
	}
	skill := template.skill(fixture.name())
	if skill == nil || skill.Source.Git == nil || skill.Source.Git.URL != fixture.Repo || skill.Source.Git.Commit != fixture.Commit || skill.Source.Path != fixture.Skill {
		return fmt.Errorf("AgentTemplate %s carries skill %s as %+v, wanted {git: {%s, %s}, path %s}", agentsTestAgent, fixture.name(), skill, fixture.Repo, fixture.Commit, fixture.Skill)
	}
	note("Agent harnessRef %s, %s=%q, %s=%s, ModelConfig %s, skill %s @ %.12s; RemoteMCPServer %s -> %s with %s=%s, %s=%s; all rendered by HelmRelease %s",
		kagentHarness, displayNameAnnotation, agentsTestDisplayName, iconURLAnnotation, agentsTestIconURL, modelConfig, fixture.name(), fixture.Commit,
		agentsTestAgent, musterURL, toolsetHeader, agentsTestToolset, discoveryLabel, discoveryDisabledValue, agentsTestAgent)

	step("Waiting for %s to be Ready on Harness %s (the golden boot fetches the skill)", agentsTestAgent, kagentHarness)
	readiness, err := waitAgentReady(agentsTestAgent, agentsTestReadyTimeout)
	if err != nil {
		return err
	}
	if !readiness.ready {
		return readiness.failure(agentsTestAgent, agentsTestReadyTimeout)
	}
	if readiness.release == nil {
		return fmt.Errorf("%s is Ready without a HelmRelease read", agentsTestAgent)
	}
	installed := readiness.release.chartVersion()
	if err := checkAgentChartLine("HelmRelease "+agentsTestAgent+" installed", installed, chartLine); err != nil {
		return err
	}
	harness := readiness.agent.Status
	note("installed agent chart %s on the declared line %s", installed, chartLine)
	note("Ready after %s: revision %.12s%s", readiness.elapsed.Round(time.Second), harness.LatestSuccessfulRevision, warningsNote(harness.Warnings))

	if !cfg.LegacyChart() {
		step("%s's actor keeps at least %d of Substrate's %d environment variables free", agentsTestAgent, actorEnvReserve, actorEnvLimit)
		envCtx, cancelEnv := context.WithTimeout(context.Background(), kubeReadTimeout)
		counts, err := proveActorEnvBudget(envCtx, agentsTestAgent)
		cancelEnv()
		if err != nil {
			return err
		}
		note("%s%s", counts, actorEnvTelemetryNote(cfg.OTLPGatewayEnabled()))
	}

	step("%sget_agent_status agrees with the Agent's status: ready on revision %.12s", agentManagerToolPrefix, harness.LatestSuccessfulRevision)
	status, err := waitAgentVerdict(session, agentsTestAgent, verdictReady)
	if err != nil {
		return err
	}
	if on, ready := status.readyOn(); !strings.Contains(status.Summary, harness.LatestSuccessfulRevision) || on != kagentHarness || !ready {
		return fmt.Errorf("get_agent_status says %s — %s (Ready=%v on Harness %q), which is not the cluster's Ready revision %s on Harness %s", status.Verdict, status.Summary, ready, on, harness.LatestSuccessfulRevision, kagentHarness)
	}
	note("%s: %s", status.Verdict, excerpt(status.Summary, 160))

	step("%sget_agent reports the contract back", agentManagerToolPrefix)
	got, err := readAgentManagerAgent(session, agentsTestAgent)
	if err != nil {
		return err
	}
	if !slices.Equal(got.Toolset, spec.Toolset) || got.ImplicitFullAccess {
		return fmt.Errorf("get_agent reports toolset=%v implicitFullAccess=%v, wanted %v/false", got.Toolset, got.ImplicitFullAccess, spec.Toolset)
	}
	if len(got.Tools) != 1 || got.Tools[0].Server != agentsTestAgent {
		return fmt.Errorf("get_agent reports tools=%+v, wanted the one binding of RemoteMCPServer %s", got.Tools, agentsTestAgent)
	}
	if got.Ready == nil || !*got.Ready || got.harness() != kagentHarness {
		return fmt.Errorf("get_agent reports ready=%v on Harness %q (harnesses %+v), wanted Ready on %s", got.Ready, got.Harness, got.Harnesses, kagentHarness)
	}
	if len(got.Skills) != 1 || got.Skills[0].Git == nil || got.Skills[0].Git.Commit != fixture.Commit {
		return fmt.Errorf("get_agent reports skills=%+v, wanted %s pinned at %s", got.Skills, fixture.name(), fixture.Commit)
	}
	if got.Managed != "helmrelease" || got.HelmRelease == nil {
		return fmt.Errorf("get_agent reports managed=%q helmRelease=%+v, wanted helmrelease", got.Managed, got.HelmRelease)
	}
	if err := checkAgentChartLine("get_agent's helmRelease", got.HelmRelease.ChartVersion, chartLine); err != nil {
		return err
	}
	note("toolset %v on Harness %s (ready), binding %s, skill %s @ %.12s, managed %s, chart %s", got.Toolset, kagentHarness, got.Tools[0].Server, got.Skills[0].Name, got.Skills[0].Git.Commit, got.Managed, got.HelmRelease.ChartVersion)

	step("One turn through the edge as %s: the agent names its skill and answers from the skill's text", user.Email)
	reply, err := firstTurnAs(cfg, agentsTestAgent, token, fixture.prompt())
	if err != nil {
		return err
	}
	if err := skillReplyProves(reply, fixture.name(), fixture.Expect); err != nil {
		return fmt.Errorf("the skill was not in effect on the turn: %w", err)
	}
	note("answered: %s", excerpt(reply, 200))

	step("%supdate_agent as %s: a new description", agentManagerToolPrefix, user.Email)
	updated, err := agentManagerUpdate(session, map[string]any{nameKey: agentsTestAgent, descriptionKey: "Updated by agentlab agents-test."})
	if err != nil {
		return err
	}
	if updated.RequestedBy != user.Email || !slices.Contains(updated.Changed, agentDescriptionValuePath) {
		return fmt.Errorf("update_agent: requestedBy=%q changed=%v, wanted %s changed by %s", updated.RequestedBy, updated.Changed, agentDescriptionValuePath, user.Email)
	}
	note("changed %v, requestedBy=%s", updated.Changed, updated.RequestedBy)

	refreshVerdict, err := proveAgentsTestRefreshSkills(session, fixture, head)
	if err != nil {
		return err
	}
	if err := proveAgentsTestPlugins(cfg, session, token); err != nil {
		return err
	}

	// The user's identity, not a ServiceAccount: a viewer (the view
	// ClusterRole, no HelmRelease writes anywhere) is refused by the kind
	// apiserver under the user's own name. A shared ServiceAccount would let
	// both users through alike.
	viewer := cfg.FindUserInGroup("viewers")
	if viewer == nil {
		note("skipping the viewer proof: %s has no viewers-group user", config.File)
	} else {
		step("%screate_agent as %s — expecting the apiserver's Forbidden for User \"oidc:%s\"", agentManagerToolPrefix, viewer.Email, viewer.Email)
		viewerToken, err := passwordGrant(cfg, config.AgentPlatformClientID, config.AgentPlatformClientSecret,
			viewer.Email, viewer.Password, musterLoginScopes)
		if err != nil {
			return err
		}
		viewerSession, err := openMusterSession(cfg, viewerToken, "agents-test-viewer")
		if err != nil {
			return err
		}
		_, err = (agentManagerWriter{viewerSession}).createAgent(agentSpec{Name: agentsTestViewer, ModelConfig: modelConfig, Toolset: []string{agentsTestToolset}})
		switch {
		case err == nil:
			return fmt.Errorf("%s created an agent through agent-manager although the view role cannot write HelmReleases — agent-manager is not acting as the caller (ServiceAccount fallback?)", viewer.Email)
		case !strings.Contains(strings.ToLower(err.Error()), "forbidden"):
			return fmt.Errorf("%s: wanted the apiserver's Forbidden, got: %w", viewer.Email, err)
		case !strings.Contains(err.Error(), `User "oidc:`+viewer.Email+`"`):
			return fmt.Errorf("%s: Forbidden, but not under the user's own name (the apiserver saw someone else): %w", viewer.Email, err)
		}
		note("%s: %s", viewer.Email, excerpt(err.Error(), 200))
		if agentExists(agentsTestViewer) {
			return fmt.Errorf("something of %s exists although the create was refused", agentsTestViewer)
		}
	}

	step("The agent-manager ServiceAccount holds no RBAC of its own beyond what the lab's switches grant — skills.mintGitAuthSecret the skills-Secret Role, agentPlatformOrganizations.enabled namespace and organization discovery (read-only), defaultAgentModel.agent that Agent and the ModelConfigs' list, muster.toolApproval get on the HelmReleases, tenants.organizations.enabled the legacy tenant reconciler's ClusterRole, the chart-source Role on the agent chart's OCIRepository always (auth can-i --list --as=%s, against a ServiceAccount no binding names)", agentManagerServiceAccount)
	rules, err := serviceAccountRules(agentManagerServiceAccount, kagentNamespace)
	if err != nil {
		return err
	}
	baseline, err := serviceAccountRules(baselineServiceAccount, kagentNamespace)
	if err != nil {
		return err
	}
	values, err := platformValuesWith(cfg, nil)
	if err != nil {
		return err
	}
	args, err := agentManagerArgs()
	if err != nil {
		return err
	}
	multiTenant := multiTenantArg(args)
	if switchedOn, _ := nestedValue(values, "tenants", "organizations", valuesEnabled).(bool); switchedOn && !multiTenant {
		note("tenants.organizations.enabled is on, but agent-manager runs without --multi-tenant=true: the installed chart does not turn the tenant reconciler on, so its ClusterRole is not allowed")
	}
	grants := append(agentManagerGrants(values, multiTenant), defaultModelAgentGrants(defaultModelAgentArg(args))...)
	grants = append(grants, toolApprovalGrants(args)...)
	granted, err := rulesBeyondGrants(rulesBeyond(rules, baseline), grants)
	if err != nil {
		return err
	}
	if len(granted) > 0 {
		return fmt.Errorf("the agent-manager ServiceAccount still holds permissions in %s beyond every ServiceAccount's%s:\n%s", kagentNamespace, grantsClause(grants), strings.Join(granted, "\n"))
	}
	note("nothing beyond what every ServiceAccount holds (%d rows: discovery, self-subject reviews%s)%s", len(baseline), bootstrapExtras(baseline), grantsClause(grants))

	step("An Agent on a Harness that does not exist: HelmRelease %s with agent.harness %s applied directly — get_agent_status says failed with the reason", agentsTestUnadmitted, agentsTestNoHarness)
	unadmittedSpec := agentSpec{
		Name: agentsTestUnadmitted, ModelConfig: modelConfig, Toolset: []string{presetNone}, Harness: agentsTestNoHarness,
		Description: "Throwaway agent of `agentlab agents-test` on a Harness that does not exist; deleted by the same run.",
	}
	if _, err := (helmReleaseWriter{}).createAgent(unadmittedSpec); err != nil {
		return err
	}
	unadmitted, err := waitAgentReady(agentsTestUnadmitted, 2*time.Minute)
	if err != nil {
		return err
	}
	if unadmitted.ready || !unadmitted.terminal || !strings.Contains(unadmitted.reason, agentsTestNoHarness) {
		return fmt.Errorf("the Agent on Harness %q: ready=%v terminal=%v (%s); wanted the terminal verdict from the Agent's status (the Harness reference unresolved, or the Agent pinned to another Harness)", agentsTestNoHarness, unadmitted.ready, unadmitted.terminal, unadmitted.reason)
	}
	failed, err := waitAgentVerdict(session, agentsTestUnadmitted, verdictFailed)
	if err != nil {
		return err
	}
	if !strings.Contains(failed.Summary, agentsTestNoHarness) {
		return fmt.Errorf("get_agent_status says %s — %s; wanted the reason naming the missing Harness %s", failed.Verdict, failed.Summary, agentsTestNoHarness)
	}
	note("cluster: %s", unadmitted.reason)
	note("get_agent_status: %s — %s", failed.Verdict, excerpt(failed.Summary, 240))
	if err := removeAgent(agentsTestUnadmitted); err != nil {
		return err
	}

	step("%sdelete_agent %s as %s — the HelmRelease goes and the render with it", agentManagerToolPrefix, agentsTestAgent, user.Email)
	var deleted struct {
		RequestedBy          string `json:"requestedBy"`
		HelmReleaseDeleted   bool   `json:"helmReleaseDeleted"`
		OCIRepositoryDeleted bool   `json:"ociRepositoryDeleted"`
		OCIRepositoryKept    string `json:"ociRepositoryKept"`
	}
	if err := session.callServerJSON(agentManagerToolPrefix+"delete_agent", map[string]any{nameKey: agentsTestAgent}, &deleted); err != nil {
		return err
	}
	if !deleted.HelmReleaseDeleted || deleted.RequestedBy != user.Email {
		return fmt.Errorf("delete_agent: helmReleaseDeleted=%v requestedBy=%q, wanted the release deleted by %s", deleted.HelmReleaseDeleted, deleted.RequestedBy, user.Email)
	}
	if !deleted.OCIRepositoryDeleted && deleted.OCIRepositoryKept == "" {
		return fmt.Errorf("delete_agent neither deleted the OCIRepository %s nor said why it stays", agentChartOCIRepository)
	}
	if err := waitAgentRemoved(agentsTestAgent); err != nil {
		return err
	}
	if err := waitAgentUnlisted(session, agentsTestAgent); err != nil {
		return err
	}
	source := "OCIRepository " + agentChartOCIRepository + " deleted"
	if !deleted.OCIRepositoryDeleted {
		source = "OCIRepository " + agentChartOCIRepository + " kept (" + deleted.OCIRepositoryKept + ")"
	}
	note("HelmRelease, AgentTemplate and RemoteMCPServer %s are gone, %s, requestedBy=%s; list_agents agrees", agentsTestAgent, source, deleted.RequestedBy)

	fmt.Println()
	fmt.Printf("PASS: muster aggregates %s* and agent-manager reports identity caller on the agent chart %s (Harness %s)\n", agentManagerToolPrefix, chartLine, kagentHarness)
	fmt.Printf("PASS: create_agent without a toolset is refused naming the presets; with [%s] %s created -> Ready on Harness %s -> a turn as the person -> updated -> deleted %s through call_tool, every write requestedBy=%s and logged as the person\n", agentsTestToolset, user.Email, kagentHarness, agentsTestAgent, user.Email)
	fmt.Printf("PASS: the HelmRelease carries the %s field manager, the tool list [%s], agent.harness %s and the skill %s pinned to a commit next to OCIRepository %s at %s; its render is the AgentTemplate with %s and %s and the skill entry, the Agent referencing Harness %s, and RemoteMCPServer %s carrying %s=%s (%s=%s); delete_agent removes the release and the render\n",
		agentManagerFieldManager, agentsTestToolset, kagentHarness, fixture.name(), agentChartOCIRepository, chartLine, displayNameAnnotation, iconURLAnnotation, kagentHarness, agentsTestAgent, toolsetHeader, agentsTestToolset, discoveryLabel, discoveryDisabledValue)
	fmt.Printf("PASS: get_agent_status agrees with the Agent's status — ready on revision %.12s, and failed with the reason for an Agent on Harness %q\n", harness.LatestSuccessfulRevision, agentsTestNoHarness)
	fmt.Println(refreshVerdict)
	fmt.Printf("PASS: on Harness %s, %s @ %.12s bound by update_agent with %s selected lists that skill on a new revision, and with the selection empty no longer\n", kagentHarness, pluginExampleURL, pluginExampleCommit, pluginExampleSkill)
	if viewer != nil {
		fmt.Printf("PASS: %s's create is Forbidden by the apiserver as User \"oidc:%s\" (user RBAC, not the ServiceAccount's)\n", viewer.Email, viewer.Email)
	}
	fmt.Printf("PASS: %s holds no permissions beyond discovery%s\n", agentManagerServiceAccount, grantsClause(grants))
	fmt.Println(privateVerdict)
	return nil
}

// defaultMusterMCPURL is the agent chart's default muster.url: the platform's
// in-cluster muster, what an agent-manager with no muster.url of its own
// leaves in place.
const defaultMusterMCPURL = "http://muster.agent-platform.svc.cluster.local:8090/mcp"

// waitAgentRender waits for the two kagent objects an agent's release
// renders, the AgentTemplate and the Agent of its name, and returns them.
func waitAgentRender(name string) (*agentTemplate, *agentObject, error) {
	template, err := waitAgentTemplate(name)
	if err != nil {
		return nil, nil, err
	}
	var agent *agentObject
	var lastErr error
	found := waitFor(int(time.Minute/pollInterval), pollInterval, func() bool {
		agent, lastErr = readAgent(name)
		return lastErr == nil
	})
	if !found {
		return nil, nil, fmt.Errorf("no Agent %s within 1 min of its AgentTemplate (the HelmRelease's render): %w;\ncheck `kubectl -n %s get %s %s -o yaml`", name, lastErr, kagentNamespace, agentResource, name)
	}
	return template, agent, nil
}

// assertAgentRender checks the three objects the chart renders for a spec:
// the AgentTemplate (the annotations, the model, the prompt, the provenance
// label), the Agent (pairing that template with the spec's Harness by
// reference, the provenance label) and, unless the spec is chat-only, the
// agent's RemoteMCPServer (muster's URL, the toolset header, discovery off)
// bound as the template's tools.
func assertAgentRender(t *agentTemplate, agent *agentObject, spec agentSpec, musterURL string) error {
	name := spec.Name
	if got := agent.harnessName(); got != spec.harnessValue() {
		return fmt.Errorf("agent %s references Harness %q, wanted %q (agent.harness)", name, got, spec.harnessValue())
	}
	if !agent.rendersTemplate(name) {
		return fmt.Errorf("agent %s references AgentTemplate %q, wanted %s or its template inline", name, agent.templateName(), name)
	}
	if got := agent.Metadata.Labels[fluxHelmReleaseNameLabel]; got != name {
		return fmt.Errorf("agent %s carries %s=%q, wanted %s (rendered by the agent's HelmRelease)", name, fluxHelmReleaseNameLabel, got, name)
	}
	if got := t.Metadata.Labels[fluxHelmReleaseNameLabel]; got != name {
		return fmt.Errorf("AgentTemplate %s carries %s=%q, wanted %s (rendered by the agent's HelmRelease)", name, fluxHelmReleaseNameLabel, got, name)
	}
	if got := t.Metadata.Annotations[displayNameAnnotation]; got != spec.DisplayName {
		return fmt.Errorf("AgentTemplate %s carries %s=%q, wanted %q", name, displayNameAnnotation, got, spec.DisplayName)
	}
	if got := t.Metadata.Annotations[iconURLAnnotation]; got != spec.IconURL {
		return fmt.Errorf("AgentTemplate %s carries %s=%q, wanted %q", name, iconURLAnnotation, got, spec.IconURL)
	}
	if t.Spec.ModelConfig == nil || t.Spec.ModelConfig.Name != spec.ModelConfig {
		return fmt.Errorf("AgentTemplate %s names ModelConfig %v, wanted %s", name, t.Spec.ModelConfig, spec.ModelConfig)
	}
	if spec.SystemMessage != "" && strings.TrimSpace(t.Spec.SystemPrompt) != strings.TrimSpace(spec.SystemMessage) {
		return fmt.Errorf("AgentTemplate %s carries systemPrompt %q, wanted %q", name, excerpt(t.Spec.SystemPrompt, 80), excerpt(spec.SystemMessage, 80))
	}
	chatOnly := len(spec.Toolset) == 1 && spec.Toolset[0] == presetNone
	if chatOnly {
		if bound := t.mcpServer(); bound != "" {
			return fmt.Errorf("AgentTemplate %s (toolset [%s]) binds RemoteMCPServer %q, wanted no MCP binding at all", name, presetNone, bound)
		}
		if _, err := readKagentObject(remoteMCPServerResource, name); !apierrors.IsNotFound(err) {
			return fmt.Errorf("RemoteMCPServer %s exists (or cannot be read: %v) although the toolset is [%s]: the chart renders none for a chat-only agent", name, err, presetNone)
		}
		return nil
	}
	if bound := t.mcpServer(); bound != name {
		return fmt.Errorf("AgentTemplate %s binds RemoteMCPServer %q, wanted its own %s", name, bound, name)
	}
	rms, err := readKagentObject(remoteMCPServerResource, name)
	if err != nil {
		return fmt.Errorf("the agent's RemoteMCPServer %s: %w", name, err)
	}
	if got, _, _ := unstructured.NestedString(rms.Object, "spec", "url"); got != musterURL {
		return fmt.Errorf("RemoteMCPServer %s points at %q, wanted muster at %s", name, got, musterURL)
	}
	if got := rms.GetLabels()[discoveryLabel]; got != discoveryDisabledValue {
		return fmt.Errorf("RemoteMCPServer %s carries %s=%q, wanted %s (muster is an OAuth resource server; the controller holds no user token)", name, discoveryLabel, got, discoveryDisabledValue)
	}
	if got := rms.GetLabels()[fluxHelmReleaseNameLabel]; got != name {
		return fmt.Errorf("RemoteMCPServer %s carries %s=%q, wanted %s", name, fluxHelmReleaseNameLabel, got, name)
	}
	header, found, err := remoteMCPServerHeader(rms, toolsetHeader)
	if err != nil {
		return err
	}
	if _, authz, _ := remoteMCPServerHeader(rms, "Authorization"); authz {
		return fmt.Errorf("RemoteMCPServer %s carries an Authorization header: a static one would override the person's forwarded token", name)
	}
	want := strings.Join(spec.Toolset, ",")
	if spec.Toolset == nil && !spec.ChartLine.hasDefaultTools() {
		if found {
			return fmt.Errorf("RemoteMCPServer %s carries %s=%q although the release declares no toolset (implicit full access renders no header)", name, toolsetHeader, header)
		}
		return nil
	}
	if spec.Toolset == nil {
		want = presetDefault
	}
	if !found || header != want {
		return fmt.Errorf("RemoteMCPServer %s carries %s=%q (present %v), wanted %q", name, toolsetHeader, header, found, want)
	}
	return nil
}

// agentManagerInfo is get_info as the proofs read it.
type agentManagerInfo struct {
	Version      string          `json:"version"`
	Identity     string          `json:"identity"`
	Capabilities map[string]bool `json:"capabilities"`
	Chart        struct {
		OCIURL        string `json:"ociUrl"`
		Semver        string `json:"semver"`
		LatestVersion string `json:"latestVersion"`
		SchemaVersion string `json:"schemaVersion"`
		SchemaSource  string `json:"schemaSource"`
	} `json:"chart"`
	APIVersions struct {
		AgentTemplate string `json:"agentTemplate"`
	} `json:"apiVersions"`
	Flux struct {
		ServiceAccountName string `json:"serviceAccountName"`
	} `json:"flux"`
	Harness struct {
		Name string `json:"name"`
	} `json:"harness"`
	Muster struct {
		URL string `json:"url"`
	} `json:"muster"`
	Namespaces struct {
		Default string `json:"default"`
		// Managed are the namespaces the caller may create agents in
		// (agent-manager checks each with a SelfSubjectAccessReview): the
		// tenants of the portal's create flow.
		Managed []string `json:"managed"`
	} `json:"namespaces"`
}

func readAgentManagerInfo(s *musterSession) (*agentManagerInfo, error) {
	var info agentManagerInfo
	if err := s.callServerJSON(agentManagerToolPrefix+"get_info", nil, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// listedSkill is one skill of list_skills' answer: its frontmatter name and
// its directory within the repository.
type listedSkill struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// agentManagerSkillHead is list_skills for the fixture's repository: the head
// commit of its default branch, which the repository must list the fixture's
// skill under.
func agentManagerSkillHead(s *musterSession, fixture SkillsFixture) (string, error) {
	var listed struct {
		Repositories []struct {
			RepoURL string        `json:"repoUrl"`
			Ref     string        `json:"ref"`
			Commit  string        `json:"commit"`
			Error   string        `json:"error"`
			Skills  []listedSkill `json:"skills"`
		} `json:"repositories"`
	}
	if err := s.callServerJSON(agentManagerToolPrefix+"list_skills", map[string]any{"repository": fixture.Repo}, &listed); err != nil {
		return "", err
	}
	for _, repo := range listed.Repositories {
		if strings.TrimSuffix(repo.RepoURL, "/") != strings.TrimSuffix(fixture.Repo, "/") {
			continue
		}
		if repo.Error != "" {
			return "", fmt.Errorf("list_skills could not read %s: %s", fixture.Repo, repo.Error)
		}
		if !fullCommitID.MatchString(repo.Commit) {
			return "", fmt.Errorf("list_skills reports %q as %s's head, not a full commit id", repo.Commit, fixture.Repo)
		}
		if !slices.ContainsFunc(repo.Skills, func(s listedSkill) bool { return strings.Trim(s.Path, "/") == fixture.Skill }) {
			return "", fmt.Errorf("list_skills lists no skill at %s in %s @ %.12s", fixture.Skill, fixture.Repo, repo.Commit)
		}
		return repo.Commit, nil
	}
	return "", fmt.Errorf("list_skills lists nothing for %s (is it among agent-manager's skills repositories?)", fixture.Repo)
}

// agentManagerAgent is get_agent as the proofs read it.
type agentManagerAgent struct {
	Name               string   `json:"name"`
	Toolset            []string `json:"toolset"`
	ImplicitFullAccess bool     `json:"implicitFullAccess"`
	Ready              *bool    `json:"ready"`
	Managed            string   `json:"managed"`
	Tools              []struct {
		Server string `json:"server"`
	} `json:"tools"`
	// Harness is the Harness that runs the agent (agent-manager on the
	// Agent API); Harnesses the per-Harness report of the AgentTemplate API.
	Harness   string `json:"harness"`
	Harnesses []struct {
		Harness string `json:"harness"`
		Ready   *bool  `json:"ready"`
	} `json:"harnesses"`
	Skills      []agentSkill `json:"skills"`
	HelmRelease *struct {
		Name         string `json:"name"`
		ChartVersion string `json:"chartVersion"`
	} `json:"helmRelease"`
}

func readAgentManagerAgent(s *musterSession, name string) (*agentManagerAgent, error) {
	var got agentManagerAgent
	if err := s.callServerJSON(agentManagerToolPrefix+"get_agent", map[string]any{nameKey: name}, &got); err != nil {
		return nil, err
	}
	return &got, nil
}

// harness is the one Harness get_agent reports the agent on, in either
// agent-manager shape; "" for none or several.
func (a *agentManagerAgent) harness() string {
	if a.Harness != "" {
		return a.Harness
	}
	if len(a.Harnesses) == 1 {
		return a.Harnesses[0].Harness
	}
	return ""
}

// agentManagerUpdateResult is an agent update's result: the values after, the
// changed paths, who the write ran as.
type agentManagerUpdateResult struct {
	RequestedBy string         `json:"requestedBy"`
	Changed     []string       `json:"changed"`
	After       map[string]any `json:"after"`
}

func agentManagerUpdate(s *musterSession, args map[string]any) (*agentManagerUpdateResult, error) {
	var updated agentManagerUpdateResult
	if err := s.callServerJSON(agentManagerToolPrefix+"update_agent", args, &updated); err != nil {
		return nil, err
	}
	return &updated, nil
}

func agentManagerUpdateAccess(session *musterSession, arguments map[string]any) (*agentManagerUpdateResult, error) {
	var updated agentManagerUpdateResult
	if err := session.callServerJSON(agentManagerToolPrefix+"update_agent_access", arguments, &updated); err != nil {
		return nil, err
	}
	return &updated, nil
}

// agentManagerArgs reads the arguments of agent-manager's Deployment, from
// which multiTenantArg and defaultModelAgentArg read the switches the chart
// passes.
func agentManagerArgs() ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	deploy, err := getObject(ctx, gvrDeployments, platformNamespace, agentManagerMCPServer)
	if err != nil {
		return nil, fmt.Errorf("the agent-manager Deployment in %s: %w", platformNamespace, err)
	}
	containers, _, _ := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
	var args []string
	for _, c := range containers {
		container, _ := c.(map[string]any)
		a, _, _ := unstructured.NestedStringSlice(container, "args")
		args = append(args, a...)
	}
	return args, nil
}

// defaultModelAgentArg reads --default-model-agent off the arguments: the
// Agent whose empty modelConfig agent-manager fills with the namespace's
// default model (the chart's defaultAgentModel.agent); "" without it.
func defaultModelAgentArg(args []string) string {
	agent := ""
	for _, arg := range args {
		if name, value, ok := strings.Cut(strings.TrimPrefix(arg, "--"), "="); ok && name == "default-model-agent" {
			agent = value
		}
	}
	return agent
}

// defaultModelAgentGrants are the rows of agent-manager's Role
// <fullname>-default-agent-model (templates/default-agent-model-rbac.yaml),
// which the chart renders with defaultAgentModel.agent: get and patch that
// one Agent, list the ModelConfigs for their default mark. None without an
// agent.
func defaultModelAgentGrants(agent string) []saGrant {
	if agent == "" {
		return nil
	}
	by := "defaultAgentModel.agent: fill " + agent + "'s empty modelConfig with the default model"
	return []saGrant{
		{resource: kagentAgentsResource, names: []string{agent}, verbs: []string{verbGet, verbPatch}, by: by},
		{resource: kagentModelConfigsResource, verbs: []string{verbList}, by: by},
	}
}

// The kagent resources of defaultModelAgentGrants, as ruleRows words them.
const (
	kagentAgentsResource       = "agents.api.kagent.dev"
	kagentModelConfigsResource = "modelconfigs.api.kagent.dev"
)

// toolApprovalFlag is the argument agent-manager's chart passes only with tool
// approval on (muster.toolApproval, agent-manager 4.1.0 on).
const toolApprovalFlag = "--muster-approval-sender-token-file="

// toolApprovalGrants is the row of agent-manager's Role
// <fullname>-approval-settings (templates/tool-approval-rbac.yaml), which the
// chart renders in every managed namespace with tool approval on: get on the
// HelmReleases. agent-manager reads an agent's approval settings in the
// agent's release before it starts a Session whose starter may not read that
// release, and refuses the start without them. None without the flag.
func toolApprovalGrants(args []string) []saGrant {
	if !slices.ContainsFunc(args, func(arg string) bool { return strings.HasPrefix(arg, toolApprovalFlag) }) {
		return nil
	}
	return []saGrant{{resource: fluxHelmReleaseResource, verbs: []string{verbGet}, by: "muster.toolApproval: read an agent's approval settings in its release"}}
}

// multiTenantArg reads --multi-tenant off the arguments as the chart writes
// them (--name=value; a bare boolean flag is true).
func multiTenantArg(args []string) bool {
	on := false
	for _, arg := range args {
		name, value, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		if name != "multi-tenant" {
			continue
		}
		parsed, _ := strconv.ParseBool(value)
		on = !hasValue || parsed
	}
	return on
}

// agentManagerStatus is get_agent_status as the proofs read it.
type agentManagerStatus struct {
	Verdict string `json:"verdict"`
	Summary string `json:"summary"`
	// Agent is the Agent object's status (agent-manager on the Agent API);
	// Template the per-Harness report of the AgentTemplate API.
	Agent *struct {
		Harness string `json:"harness"`
		Ready   *bool  `json:"ready"`
	} `json:"agent"`
	Template struct {
		Harnesses []struct {
			Harness string `json:"harness"`
			Ready   *bool  `json:"ready"`
		} `json:"harnesses"`
	} `json:"template"`
}

// readyOn is the Harness get_agent_status reports the agent on and whether
// it reports it Ready there, in either agent-manager shape.
func (s *agentManagerStatus) readyOn() (harness string, ready bool) {
	if s.Agent != nil {
		return s.Agent.Harness, s.Agent.Ready != nil && *s.Agent.Ready
	}
	if len(s.Template.Harnesses) == 0 {
		return "", false
	}
	h := s.Template.Harnesses[0]
	return h.Harness, h.Ready != nil && *h.Ready
}

// waitAgentVerdict polls get_agent_status until the verdict is the wanted
// one, bounded; the deadline reports the last verdict and summary.
func waitAgentVerdict(s *musterSession, name, want string) (*agentManagerStatus, error) {
	var status agentManagerStatus
	reached := waitFor(20, 3*time.Second, func() bool {
		status = agentManagerStatus{}
		if err := s.callServerJSON(agentManagerToolPrefix+"get_agent_status", map[string]any{nameKey: name}, &status); err != nil {
			return false
		}
		return status.Verdict == want
	})
	if !reached {
		return nil, fmt.Errorf("get_agent_status for %s never said %s (last: %s — %s)", name, want, status.Verdict, status.Summary)
	}
	return &status, nil
}

// serviceAccountRules is `kubectl auth can-i --list --as=<principal> -n <ns>`:
// the rules the apiserver grants the impersonated principal in the namespace,
// one row per resource the way the CLI prints them.
func serviceAccountRules(principal, ns string) ([]string, error) {
	as, err := asUserConfig(principal)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	status, err := canIList(ctx, as, ns)
	if err != nil {
		return nil, err
	}
	return ruleRows(status), nil
}

// rulesBeyond drops from rows every row of baseline — what a ServiceAccount no
// binding names may do on this cluster — and the CLI's header row, and returns
// the rest: permissions of the principal's own.
func rulesBeyond(rows, baseline []string) []string {
	var granted []string
	for _, row := range rows {
		fields := strings.Fields(row)
		if len(fields) == 0 || fields[0] == "Resources" || slices.Contains(baseline, row) {
			continue
		}
		granted = append(granted, row)
	}
	return granted
}

// mintedSkillsSecretNames is, with agent-manager.skills.mintGitAuthSecret in
// the rendered values, the Secrets the agent-manager chart mints and lets its
// ServiceAccount get and update (templates/skills-token.yaml): the current
// name, the name before the tenant-credential- prefix, then every
// skills.previousGitAuthSecretNames entry not already among them. Without
// minting, nil: the ServiceAccount holds no Role at all.
func mintedSkillsSecretNames(values map[string]any) []string {
	if mint, _ := nestedValue(values, agentManagerMCPServer, skillsKey, skillsMintValue).(bool); !mint {
		return nil
	}
	fullname := nestedString(values, agentManagerMCPServer, "fullnameOverride")
	if fullname == "" {
		fullname = agentManagerMCPServer
	}
	names := []string{"tenant-credential-" + fullname + "-skills-token", fullname + "-skills-token"}
	previous, _ := nestedValue(values, agentManagerMCPServer, skillsKey, "previousGitAuthSecretNames").([]any)
	for _, p := range previous {
		if name, ok := p.(string); ok && name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// skillsMintValue is agent-manager's skills value that turns minting on.
const skillsMintValue = "mintGitAuthSecret"

// mintGrantVerbs are the verbs of the skills-Secret Role minting grants.
var mintGrantVerbs = []string{"get", "update"}

// Verbs shared by the namespace discovery grant and RBAC assertions.
const (
	verbCreate = "create"
	verbGet    = "get"
	verbList   = "list"
	verbPatch  = "patch"
)

// chartSourceGrant is the chart-source Role's row: the agent chart's shared
// OCIRepository by name, get and update like the skills-Secret Role.
var chartSourceGrant = saGrant{resource: fluxOCIRepositoryResource, names: []string{agentChartOCIRepository}, verbs: mintGrantVerbs, optional: true, by: "agent-manager's chart-source Role"}

// approvalSettingsGrant is the approval-settings Role's row: agent-manager
// reads an agent's release to decide a tool call's approval.
var approvalSettingsGrant = saGrant{resource: fluxHelmReleaseResource, verbs: []string{verbGet}, optional: true, by: "agent-manager's approval-settings Role"}

// organizationDiscoveryGrants are the rows of agent-manager's ClusterRole
// agent-manager-namespaces (templates/tenants-rbac.yaml), which the chart
// renders with tenants.enabled — the meta chart's
// agentPlatformOrganizations.enabled, the Deployment's --multi-tenant=true —
// and never with the organizations off. Both are read-only, as RBAC cannot
// narrow a list by label or by the caller; every organization operation
// itself runs as the caller:
//   - namespaces get/list: agent-manager finds the organization namespaces
//     by their label agent-platform.giantswarm.io/organization
//     (internal/organizations/namespaces.go);
//   - organizations.security.giantswarm.io get/list: list_organizations reads the
//     organizations and answers only those the caller's access reviews allow
//     (agent-manager 2.24.0 on, since
//     https://github.com/giantswarm/agent-manager/pull/361; optional, as an
//     earlier release in the chart's range renders namespaces alone).
var organizationDiscoveryGrants = []saGrant{
	{resource: "namespaces", verbs: []string{verbGet, verbList}, by: "agentPlatformOrganizations.enabled: find the organization namespaces by label"},
	{resource: organizationResource, verbs: []string{verbGet, verbList}, optional: true, by: "agentPlatformOrganizations.enabled: list_organizations reads the organizations"},
}

// tenantFluxClusterRole is the ClusterRole the tenant reconciler binds in
// each tenant, the one name its `bind` grant carries (agent-manager's
// tenantFluxClusterRole helper).
const tenantFluxClusterRole = "agent-platform-tenant-flux"

// tenantsGrantRows are the rows of the tenant reconciler's ClusterRole
// (agent-manager's templates/tenants-rbac.yaml) as the rules review words
// them, but the default ModelConfig's key (tenantsModelKeyRow) and the
// network policy kind (tenantsPolicyRow), which follow the values.
const tenantsGrantRows = `namespaces  []  []  [get list watch]
agents.api.kagent.dev  []  []  [list watch]
helmreleases.helm.toolkit.fluxcd.io  []  []  [list watch]
harnesses.api.kagent.dev  []  []  [get list watch create update delete]
modelconfigs.api.kagent.dev  []  []  [get list watch create update delete]
workerpools.ate.dev  []  []  [get list watch create update delete]
ocirepositories.source.toolkit.fluxcd.io  []  []  [get list watch create update]
serviceaccounts  []  []  [get list watch create delete]
rolebindings.rbac.authorization.k8s.io  []  []  [get list watch create update delete]
clusterroles.rbac.authorization.k8s.io  []  [` + tenantFluxClusterRole + `]  [bind]
secrets  []  []  [create]`

// tenantsModelKeyRow is the tenants' grant on the default ModelConfig's key
// Secret, by its name.
const tenantsModelKeyRow = "secrets  []  [%s]  [get list watch update delete]"

// tenantsPolicyRow is the tenants' grant on the workers' network policy
// kind; tenantsPolicyKinds the kind of each networkPolicy.flavor.
const tenantsPolicyRow = "%s  []  []  [get list watch create update]"

var tenantsPolicyKinds = map[string]string{"kubernetes": "networkpolicies.networking.k8s.io", "cilium": "ciliumnetworkpolicies.cilium.io"}

// providersDefaultKey is the kagent.providers key naming the default
// provider, whose apiKeySecretRef is the default ModelConfig's key.
const providersDefaultKey = "default"

// tenantsGrant is a required grant of tenants.organizations.enabled from
// its row.
func tenantsGrant(row string) saGrant {
	resource, names, verbs, _ := parseRuleRow(row)
	return saGrant{resource: resource, names: names, verbs: verbs, by: "tenants.organizations.enabled"}
}

// saGrant is one row a platform switch makes the agent-manager
// ServiceAccount hold: a resource (as ruleRows words it), the resource names
// it is narrowed to (none: every name) and its verbs. A required grant must
// be there in full; an optional one may be missing (a row the chart renders
// only on conditions the lab's values do not settle). by names the switch.
type saGrant struct {
	resource string
	names    []string
	verbs    []string
	optional bool
	by       string
}

// String words the grant like a ruleRows row.
func (g saGrant) String() string {
	return fmt.Sprintf("%s  []  %v  %v", g.resource, g.names, g.verbs)
}

// agentManagerGrants is what the switches in the lab's rendered values make
// the agent-manager ServiceAccount hold in the kagent namespace
// according to the enabled mode:
//   - agentPlatformOrganizations.enabled, with --multi-tenant: get and list
//     namespaces and Organizations for organization discovery
//     (organizationDiscoveryGrants). Organization operations themselves run
//     as the caller; no reconciler writes or Secret reads belong to the
//     ServiceAccount. With the organizations off the chart renders neither;
//   - agent-manager.skills.mintGitAuthSecret: the skills-Secret Role
//     (templates/skills-token.yaml), secrets get and update by the minted
//     names;
//   - tenants.organizations.enabled, where agent-manager runs with
//     --multi-tenant (a chart that does not pass the switch on renders no
//     reconciler and no ClusterRole): the tenant reconciler's ClusterRole
//     (agent-manager's templates/tenants-rbac.yaml) with the default
//     ModelConfig's key Secret the meta chart derives from
//     kagent.providers.<default>.apiKeySecretRef, and, with networkPolicy
//     enabled, the workers' policy kind of networkPolicy.flavor (either kind
//     for `auto`, which the cluster resolves; optional, as the chart renders
//     it only with Agent Substrate on).
//
// Always allowed, never required: the chart-source Role (agent-manager's
// templates/chart-source-rbac.yaml), get and update on the agent chart's
// OCIRepository by name, which a chart with downstream OAuth renders for the
// source's convergence on start; and the approval-settings Role (its
// templates/tool-approval-rbac.yaml), get on the HelmReleases.
func agentManagerGrants(values map[string]any, multiTenant bool) []saGrant {
	grants := []saGrant{chartSourceGrant, approvalSettingsGrant}
	if minted := mintedSkillsSecretNames(values); minted != nil {
		grants = append(grants, saGrant{resource: gvrSecrets.Resource, names: minted, verbs: mintGrantVerbs, by: "agent-manager." + skillsKey + "." + skillsMintValue})
	}
	if organizations, ok := values["agentPlatformOrganizations"].(map[string]any); ok {
		if enabled, _ := organizations[valuesEnabled].(bool); enabled && multiTenant {
			grants = append(grants, organizationDiscoveryGrants...)
		}
		return grants
	}
	if enabled, _ := nestedValue(values, "tenants", "organizations", valuesEnabled).(bool); !enabled || !multiTenant {
		return grants
	}
	for _, row := range strings.Split(tenantsGrantRows, "\n") {
		grants = append(grants, tenantsGrant(row))
	}
	providers, _ := nestedValue(values, "kagent", "providers").(map[string]any)
	if key := nestedString(providers, nestedString(providers, providersDefaultKey), "apiKeySecretRef"); key != "" {
		grants = append(grants, tenantsGrant(fmt.Sprintf(tenantsModelKeyRow, key)))
	}
	if enabled, _ := nestedValue(values, "networkPolicy", valuesEnabled).(bool); enabled {
		flavor := nestedString(values, "networkPolicy", "flavor")
		for _, f := range slices.Sorted(maps.Keys(tenantsPolicyKinds)) {
			if flavor == f || flavor == "" || flavor == "auto" {
				g := tenantsGrant(fmt.Sprintf(tenantsPolicyRow, tenantsPolicyKinds[f]))
				g.optional = true
				grants = append(grants, g)
			}
		}
	}
	return grants
}

// rulesBeyondGrants drops from granted the rows the switches' grants cover
// and returns the rest. A row is covered by a grant on the same resource
// whose verbs include the row's and whose names include the row's (a grant
// on every name covers only a row on every name). Each required grant must
// be there in full, its names and verbs spread over the rows that match it:
// a missing one is an error, as agent-manager then cannot do the switch's
// work. A row on more names, more verbs or any other resource stays granted.
func rulesBeyondGrants(granted []string, grants []saGrant) ([]string, error) {
	if len(grants) == 0 {
		return granted, nil
	}
	names := make([][]string, len(grants))
	verbs := make([][]string, len(grants))
	var rest []string
	for _, row := range granted {
		resource, rowNames, rowVerbs, ok := parseRuleRow(row)
		covered := false
		for i, g := range grants {
			if !ok || resource != g.resource || (len(g.names) == 0) != (len(rowNames) == 0) || !subsetOf(rowNames, g.names) || !subsetOf(rowVerbs, g.verbs) {
				continue
			}
			covered = true
			names[i] = append(names[i], rowNames...)
			verbs[i] = append(verbs[i], rowVerbs...)
		}
		if !covered {
			rest = append(rest, row)
		}
	}
	var missing []string
	for i, g := range grants {
		if !g.optional && (!subsetOf(g.names, names[i]) || !subsetOf(g.verbs, verbs[i])) {
			missing = append(missing, fmt.Sprintf("%s (%s), held: %v %v", g, g.by, names[i], verbs[i]))
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("the agent-manager ServiceAccount lacks in %s what the lab's switches grant it, so agent-manager cannot do their work:\n%s", kagentNamespace, strings.Join(missing, "\n"))
	}
	return rest, nil
}

// parseRuleRow splits a resource row of ruleRows ("<resource>  []  [<names>]
// [<verbs>]") into its resource, resource names and verbs; ok is false for a
// non-resource row.
func parseRuleRow(row string) (resource string, names, verbs []string, ok bool) {
	cols := strings.Split(row, "  ")
	if len(cols) != 4 {
		return "", nil, nil, false
	}
	list := func(col string) []string { return strings.Fields(strings.Trim(col, "[]")) }
	return cols[0], list(cols[2]), list(cols[3]), true
}

// subsetOf says whether every element of sub is in set.
func subsetOf(sub, set []string) bool {
	for _, s := range sub {
		if !slices.Contains(set, s) {
			return false
		}
	}
	return true
}

// grantsClause names the switches whose grants the check allows, for its
// lines; "" without any.
func grantsClause(grants []saGrant) string {
	var by []string
	for _, g := range grants {
		if !slices.Contains(by, g.by) {
			by = append(by, g.by)
		}
	}
	if len(by) == 0 {
		return ""
	}
	return fmt.Sprintf(" and exactly the grants of %s (%d rows)", strings.Join(by, " and "), len(grants))
}

// bootstrapExtras names the resource rows of the baseline beyond the
// self-subject reviews — what the cluster's bootstrap policy hands every
// principal (the ClusterTrustBundle discovery on a 1.36 cluster with the gate
// on) — for the note.
func bootstrapExtras(baseline []string) string {
	var extras []string
	for _, row := range baseline {
		fields := strings.Fields(row)
		if len(fields) > 0 && !strings.HasPrefix(fields[0], "selfsubject") && !strings.HasPrefix(fields[0], "[") {
			extras = append(extras, fields[0])
		}
	}
	if len(extras) == 0 {
		return ""
	}
	return ", " + strings.Join(extras, ", ")
}

// waitAgentUnlisted polls list_agents until name is no longer listed.
func waitAgentUnlisted(session *musterSession, name string) error {
	gone := waitFor(30, 3*time.Second, func() bool {
		var list struct {
			Agents []struct {
				Name string `json:"name"`
			} `json:"agents"`
		}
		if err := session.callServerJSON(agentManagerToolPrefix+"list_agents", nil, &list); err != nil {
			return false
		}
		for _, a := range list.Agents {
			if a.Name == name {
				return false
			}
		}
		return true
	})
	if !gone {
		return fmt.Errorf("%s is still listed after the delete", name)
	}
	return nil
}

// callServerJSON runs an aggregated server tool and decodes its JSON payload.
func (s *musterSession) callServerJSON(name string, args map[string]any, into any) error {
	text, err := s.callServerTool(name, args)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(text), into); err != nil {
		return fmt.Errorf("%s: payload is not the expected JSON: %w\n%.300s", name, err, text)
	}
	return nil
}

// proveAgentsTestRefreshSkills is update_agent_access with refreshSkills: the skill
// re-pins to its repository's head and the agent boots that revision.
// agent-manager resolves the head through GitHub at that moment, so without a
// credential in its Deployment the step would prove GitHub's anonymous rate
// limit, which this machine shares and spends, rather than the product: it is
// skipped with a verdict that says so, as backstage-test's E4/E5 are.
func proveAgentsTestRefreshSkills(session *musterSession, fixture SkillsFixture, head string) (string, error) {
	authenticated, err := agentManagerGitHubAuthenticated()
	if err != nil {
		return "", err
	}
	if !authenticated {
		step("%supdate_agent_access refreshSkills: skipped, agent-manager calls GitHub without a token", agentManagerToolPrefix)
		note("deployment %s/%s carries no GitHub credential (%s): refreshSkills would resolve %s's head on the anonymous window this machine shares", platformNamespace, agentManagerMCPServer, strings.Join(agentManagerGitHubEnv, ", "), fixture.Repo)
		return "SKIP: update_agent_access{refreshSkills} — agent-manager calls GitHub unauthenticated, on GitHub's anonymous rate limit (60 requests an hour, shared by this machine); record the skills GitHub App (`agentlab configure --github-app-installation-id <id>` for the workspaces GitHub App's installation, or with --github-app-id and --github-app-private-key-source another App) or githubToken.source, then `agentlab platform`, to prove it", nil
	}
	step("%supdate_agent_access refreshSkills — the skill re-pins to %s's head %.12s", agentManagerToolPrefix, fixture.Repo, head)
	refreshed, err := agentManagerUpdateAccess(session, map[string]any{nameKey: agentsTestAgent, refreshSkillsKey: true})
	if err != nil {
		return "", err
	}
	if got := skillCommits(refreshed.After)[fixture.name()]; got != head {
		return "", fmt.Errorf("update_agent_access refreshSkills pinned %s at %q, wanted the head %s", fixture.name(), got, head)
	}
	skillsChanged := slices.ContainsFunc(refreshed.Changed, func(p string) bool { return strings.HasPrefix(p, skillsKey) })
	if moved := head != fixture.Commit; moved != skillsChanged {
		return "", fmt.Errorf("update_agent_access refreshSkills reported changed=%v although the head %.12s %s the pin %.12s", refreshed.Changed, head, map[bool]string{true: "differs from", false: "equals"}[moved], fixture.Commit)
	}
	release, err := readAgentRelease(agentsTestAgent)
	if err != nil {
		return "", err
	}
	if got := release.skillCommits()[fixture.name()]; got != head {
		return "", fmt.Errorf("HelmRelease %s pins skill %s at %q after refreshSkills, wanted %s", agentsTestAgent, fixture.name(), got, head)
	}
	repinned := waitFor(int(time.Minute/pollInterval), pollInterval, func() bool {
		t, err := readAgentTemplate(agentsTestAgent)
		if err != nil {
			return false
		}
		s := t.skill(fixture.name())
		return s != nil && s.Source.Git != nil && s.Source.Git.Commit == head
	})
	if !repinned {
		return "", fmt.Errorf("AgentTemplate %s does not carry the re-pinned commit %.12s a minute after refreshSkills", agentsTestAgent, head)
	}
	if head == fixture.Commit {
		note("the head is the pin: nothing changed (changed %v), the commit stays %.12s", refreshed.Changed, head)
	} else {
		note("re-pinned %.12s -> %.12s (changed %v); waiting for the new revision's golden boot", fixture.Commit, head, refreshed.Changed)
		readiness, err := waitAgentReady(agentsTestAgent, agentsTestReadyTimeout)
		if err != nil {
			return "", err
		}
		if !readiness.ready {
			return "", readiness.failure(agentsTestAgent, agentsTestReadyTimeout)
		}
		note("Ready again after %s: revision %.12s", readiness.elapsed.Round(time.Second), readiness.agent.Status.LatestSuccessfulRevision)
	}
	return fmt.Sprintf("PASS: update_agent{refreshSkills} re-pins %s to %s's head %.12s", fixture.name(), fixture.Repo, head), nil
}
