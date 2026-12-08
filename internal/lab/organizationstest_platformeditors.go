package lab

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/agentlab/internal/config"
)

// The platform editors part of organizations-test
// (giantswarm/agent-manager#611, giantswarm/agent-platform#1630): with
// platform.platformEditors the lab group platform-editors is the platform
// team, and the chart gives agent-manager exactly that group as its platform
// editors (--platform-editors). Then only they write agents in the platform
// namespaces (--kagent-namespace and --managed-namespaces), and the lab's
// admin, a cluster-admin outside the group, is refused every write there by
// agent-manager (forbidden, naming the organization and its public
// namespace as the places to write), nothing written, while get_info leaves
// those namespaces out of namespaces.managed for them. The editor creates,
// changes and deletes a platform agent; the admin still writes in an
// organization and its public namespace. Without platform.platformEditors
// the part proves the other side: agent-manager runs without platform
// editors, and the admin writes in the platform namespace as before.
const (
	organizationPlatformEditorsPart = "platform-editors"
	// platformEditorsAgent is the editor's platform agent, which the admin is
	// refused to change and delete; the admin's own agent on a lab without
	// platform editors.
	platformEditorsAgent = "agentlab-platform-editors"
	// platformEditorsRefusedAgent is the admin's refused create; it never
	// exists.
	platformEditorsRefusedAgent = "agentlab-platform-editors-refused"
	// platformEditorsOrgAgent is the admin's agent in agentlab-b and in its
	// public namespace.
	platformEditorsOrgAgent = "agentlab-platform-editors-org"
	// The agent-manager flags the part reads.
	flagPlatformEditors   = "platform-editors"
	flagKagentNamespace   = "kagent-namespace"
	flagManagedNamespaces = "managed-namespaces"
	// platformEditorsRefusal is what agent-manager's refusal says, and what
	// tells it from the API server's forbidden
	// (internal/agents/platform_editors.go).
	platformEditorsRefusal = "only the platform editors may"
	// The places the refusal names to write instead.
	refusalNamesOrganization = "your team's organization"
	refusalNamesPublic       = "public namespace (public: true)"
	// platformEditorsClient is the part's muster client name.
	platformEditorsClient = "organizations-test-platform-editors"
	// capabilityCommit is get_info's capability of mode commit.
	capabilityCommit = "commit"
	// ociRepositoriesResource is Flux's OCIRepository, agentChartSourceName the
	// name of the agent chart's OCIRepository in a namespace of agents (the
	// last segment of agent-manager's --agent-chart-oci-url).
	ociRepositoriesResource = "ocirepositories.source.toolkit.fluxcd.io"
	agentChartSourceName    = "agent"
)

// platformEditorSubject is one subject of --platform-editors.
type platformEditorSubject struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// parsePlatformEditors reads agent-manager's --platform-editors, a JSON list
// of RBAC subjects; empty is none.
func parsePlatformEditors(raw string) ([]platformEditorSubject, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []platformEditorSubject
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("agent-manager's --%s %q is not a JSON list of subjects: %w", flagPlatformEditors, raw, err)
	}
	return out, nil
}

// editorMatches reports whether the lab person u, as the API server
// authenticates them (oidc: prefixes), is one of the subjects.
func editorMatches(editors []platformEditorSubject, u *config.User) bool {
	return slices.ContainsFunc(editors, func(e platformEditorSubject) bool {
		switch e.Kind {
		case "User":
			return e.Name == apiserverUserPrefix+u.Email
		case "Group":
			return slices.ContainsFunc(u.Groups, func(g string) bool { return e.Name == apiserverUserPrefix+g })
		}
		return false
	})
}

// platformNamespacesOf are agent-manager's platform namespaces, read from
// its flags: --kagent-namespace, then --managed-namespaces.
func platformNamespacesOf(flags map[string]string) []string {
	out := []string{orDefaultString(flags[flagKagentNamespace], kagentNamespace)}
	for _, ns := range strings.Split(flags[flagManagedNamespaces], ",") {
		if ns = strings.TrimSpace(ns); ns != "" && !slices.Contains(out, ns) {
			out = append(out, ns)
		}
	}
	return out
}

func orDefaultString(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// platformEditorsSetup is what the part's configuration and agent-manager's
// flags say: whether the gate is to be proven (gated) or its absence, and an
// error when the two disagree.
func platformEditorsSetup(configured bool, editors []platformEditorSubject, editor, admin *config.User) (gated bool, err error) {
	switch {
	case configured && editor == nil:
		return false, fmt.Errorf("platform.platformEditors is on, but no user in %s carries the group %s: `agentlab configure --platform-editors` adds %s, then `agentlab reload`", config.File, config.GroupPlatformEditors, config.PlatformEditorUser.Email)
	case configured && len(editors) == 0:
		return false, fmt.Errorf("platform.platformEditors is on, but agent-manager runs without --%s: the chart gives agent-manager its platformEditors from tenants.platform.editors and tenants.platformTeam only from agent-platform.agentManager.platformEditorsFloor (giantswarm/agent-platform#1630), with an agent-manager that takes them (giantswarm/agent-manager#611); install a chart and an agent-manager that do (platform.chartPath, a platform.valuesFiles overlay), then `agentlab platform`", flagPlatformEditors)
	case configured && !editorMatches(editors, editor):
		return false, fmt.Errorf("agent-manager's platform editors %+v leave out %s (group %s), whom platform.platformEditors makes one", editors, editor.Email, config.GroupPlatformEditors)
	case configured && editorMatches(editors, admin):
		return false, fmt.Errorf("agent-manager's platform editors %+v include %s, the cluster-admin the part needs outside them", editors, admin.Email)
	case !configured && len(editors) > 0:
		return false, fmt.Errorf("platform.platformEditors is off, but agent-manager runs with the platform editors %+v (the chart's tenants.platform.editors and tenants.platformTeam from its floor): `agentlab configure --platform-editors` makes the lab's group %s the editors, so the part proves the gate", editors, config.GroupPlatformEditors)
	}
	return configured, nil
}

// platformEditorsRefusalProblem words what is wrong with a refused write
// in the platform namespaces, "" when nothing is: agent-manager's forbidden,
// its own refusal (not the API server's), naming the organization and its
// public namespace as the places to write.
func platformEditorsRefusalProblem(env *toolEnvelope) string {
	if _, err := refusedAs(env, codeForbidden, platformEditorsRefusal); err != nil {
		return err.Error()
	}
	text := envelopeText(env)
	var missing []string
	for _, want := range []string{refusalNamesOrganization, refusalNamesPublic} {
		if !strings.Contains(text, want) {
			missing = append(missing, fmt.Sprintf("%q", want))
		}
	}
	if len(missing) > 0 {
		return fmt.Sprintf("the refusal %q does not name %s", excerpt(text, 300), strings.Join(missing, " and "))
	}
	return ""
}

// managedProblem words what is wrong with get_info's namespaces.managed,
// "" when nothing is: every platform namespace listed when listed is true,
// none when it is false.
func managedProblem(managed, platform []string, listed bool) string {
	var wrong []string
	for _, ns := range platform {
		if slices.Contains(managed, ns) != listed {
			wrong = append(wrong, ns)
		}
	}
	switch {
	case len(wrong) == 0:
		return ""
	case listed:
		return fmt.Sprintf("namespaces.managed %v leaves out %v", managed, wrong)
	}
	return fmt.Sprintf("namespaces.managed %v lists %v", managed, wrong)
}

// organizationsPlatformEditors is one run of the part.
type organizationsPlatformEditors struct {
	p *organizationsProof
	// editor is the platform editor, editorToken their Dex token; nil on a
	// lab without platform editors.
	editor      *config.User
	editorToken string
	// platform are agent-manager's platform namespaces, the first its
	// kagent namespace; home is where the part's agent lives: without
	// platform editors the kagent namespace, with them the first platform
	// namespace that keeps an agent chart source (chartSourceKept).
	platform []string
	home     string
	// placedModels are the namespaces the part placed the lab's model in
	// (placeModel), which cleanup removes it from.
	placedModels []string
	editors      []platformEditorSubject
	// model is agent-manager's default ModelConfig of the kagent namespace.
	model string
}

// runPlatformEditors is the part.
func (p *organizationsProof) runPlatformEditors() error {
	flags, err := agentManagerFlags()
	if err != nil {
		return err
	}
	editors, err := parsePlatformEditors(flags[flagPlatformEditors])
	if err != nil {
		return err
	}
	pe := &organizationsPlatformEditors{p: p, platform: platformNamespacesOf(flags), editors: editors}
	pe.home = pe.platform[0]
	if p.cfg.Platform.PlatformEditors {
		pe.editor = p.cfg.FindUserInGroup(config.GroupPlatformEditors)
	}
	gated, err := platformEditorsSetup(p.cfg.Platform.PlatformEditors, editors, pe.editor, p.admin)
	if err != nil {
		return err
	}
	defer pe.cleanup()
	pe.cleanup()
	admin, err := openMusterSession(p.cfg, p.adminToken, platformEditorsClient)
	if err != nil {
		return err
	}
	if pe.model, err = agentManagerModelConfig(admin); err != nil {
		return err
	}
	var checks []organizationCheck
	if gated {
		step("agent-manager's platform editors %+v; %s (group %s) is one, %s (cluster-admin by %s) is not; platform namespaces %v", editors, pe.editor.Email, config.GroupPlatformEditors, p.admin.Email, platformAdminsGroup, pe.platform)
		if pe.editorToken, err = passwordGrant(p.cfg, config.AgentPlatformClientID, config.AgentPlatformClientSecret, pe.editor.Email, pe.editor.Password, musterLoginScopes); err != nil {
			return err
		}
		pe.home = pe.keptHome()
		if err := pe.ensureHomeModel(); err != nil {
			return err
		}
		checks = pe.gatedChecks()
	} else {
		step("agent-manager runs without platform editors (no --%s); platform namespaces %v", flagPlatformEditors, pe.platform)
		checks = pe.ungatedChecks()
	}
	for _, c := range checks {
		v, err := c.verdict()
		if err != nil {
			// What was proven before the failure, then the failure.
			fmt.Println()
			for _, v := range p.verdicts {
				fmt.Println(v.line())
			}
			return err
		}
		p.add(v)
	}
	return nil
}

// gatedChecks are the verdicts with platform editors, in the order they
// run: each later check stands on the editor's agent the first creates.
func (pe *organizationsPlatformEditors) gatedChecks() []organizationCheck {
	home := pe.home
	return []organizationCheck{
		{surface: surfaceAgentManager, run: pe.infoOmitsPlatform,
			boundary: "get_info's namespaces.managed leaves the platform namespaces out for a cluster-admin who is no platform editor, and lists them for the platform editor"},
		{surface: surfaceAgentManager, run: pe.editorCreates,
			boundary: fmt.Sprintf("the platform editor creates an agent in the platform namespace %s", home)},
		{surface: surfaceAgentManager, run: pe.adminCreateRefused,
			boundary: fmt.Sprintf("a cluster-admin who is no platform editor is refused create_agent in each platform namespace (%s), as a dry run and as a write: forbidden by agent-manager, naming the organization and its public namespace, nothing written", strings.Join(pe.platform, ", "))},
		{surface: surfaceAgentManager, run: pe.adminChangeRefused,
			boundary: fmt.Sprintf("that cluster-admin is refused update_agent and delete_agent of the editor's agent in %s, each as a dry run and as a write: forbidden by agent-manager, the HelmRelease unchanged", home)},
		{surface: surfaceAgentManager, skip: "move_agent moves an agent between an organization's namespace and its public namespace only (organization, to: public|private): no argument names a platform namespace, so agent-manager's refusal of a move into or out of one (internal/agents/move.go) cannot be reached through the tool; its unit tests cover it",
			boundary: "that cluster-admin is refused move_agent into or out of a platform namespace"},
		{surface: surfaceAgentManager, run: pe.adminCommitRefused,
			boundary: fmt.Sprintf("that cluster-admin's create_agent in %s in mode commit is refused (forbidden by agent-manager) before any pull request is opened", home)},
		{surface: surfaceAgentManager, run: pe.editorChangesAndDeletes,
			boundary: fmt.Sprintf("the platform editor changes and deletes their agent in %s, its agent chart source staying", home)},
		{surface: surfaceAgentManager, run: pe.adminWritesInOrganization,
			boundary: "that cluster-admin still creates and deletes agents in an organization they administer and in its public namespace"},
		{surface: surfaceAgentManager, run: pe.editorFirstAgents,
			boundary: fmt.Sprintf("the platform editor creates and deletes an agent in every other platform namespace than %s, each keeping its agent chart source before and after", home)},
	}
}

// ungatedChecks are the verdicts without platform editors: nothing changed.
func (pe *organizationsPlatformEditors) ungatedChecks() []organizationCheck {
	home := pe.home
	return []organizationCheck{
		{surface: surfaceAgentManager, run: pe.infoListsPlatformToAdmin,
			boundary: "without platform editors, get_info's namespaces.managed lists the platform namespaces for a cluster-admin"},
		{surface: surfaceAgentManager, run: pe.adminWritesInPlatform,
			boundary: fmt.Sprintf("without platform editors, a cluster-admin creates (a dry run, then the write), changes and deletes an agent in %s, as before", home)},
	}
}

// session opens a muster session with the token.
func (pe *organizationsPlatformEditors) session(token string) (*musterSession, error) {
	return openMusterSession(pe.p.cfg, token, platformEditorsClient)
}

// info is get_info as the person.
func (pe *organizationsPlatformEditors) info(token string) (*agentManagerInfo, error) {
	s, err := pe.session(token)
	if err != nil {
		return nil, err
	}
	return readAgentManagerInfo(s)
}

// createArgs is a valid create_agent of name in the kagent namespace.
func (pe *organizationsPlatformEditors) createArgs(name string, extra map[string]any) map[string]any {
	args := map[string]any{nameKey: name, namespaceKey: pe.home, modelConfigKey: pe.model, toolsetKey: []string{presetNone}}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

// call runs one of agent-manager's tools as the person.
func (pe *organizationsPlatformEditors) call(token, tool string, args map[string]any) (*toolEnvelope, error) {
	s, err := pe.session(token)
	if err != nil {
		return nil, err
	}
	return s.callToolEnvelope(agentManagerToolPrefix+tool, args)
}

// answered runs the tool and fails on a refusal.
func (pe *organizationsPlatformEditors) answered(who, token, tool string, args map[string]any) (string, error) {
	env, err := pe.call(token, tool, args)
	if err != nil {
		return "", err
	}
	if env.IsError {
		return "", fmt.Errorf("%s's %s %v was refused: %s", who, tool, args[nameKey], excerpt(envelopeText(env), 400))
	}
	return envelopeText(env), nil
}

// refused runs the tool as the admin and fails unless agent-manager refuses
// it as a write in the platform namespaces only the editors may make.
func (pe *organizationsPlatformEditors) refused(tool string, args map[string]any) (string, error) {
	env, err := pe.call(pe.p.adminToken, tool, args)
	if err != nil {
		return "", err
	}
	if problem := platformEditorsRefusalProblem(env); problem != "" {
		return "", fmt.Errorf("%s's %s %v (dry run %v, mode %v): %s", pe.p.admin.Email, tool, args[nameKey], args[dryRunArg], orDefaultAny(args[modeArg], modeApply), problem)
	}
	return envelopeText(env), nil
}

func orDefaultAny(v any, def string) any {
	if v == nil {
		return def
	}
	return v
}

// releaseVersion is the resourceVersion of the agent's HelmRelease in ns,
// "" when there is none.
func releaseVersion(ns, name string) (string, error) {
	gvr, err := gvrFor(fluxHelmReleaseResource)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	exists, err := objectExists(ctx, gvr, ns, name)
	if err != nil || !exists {
		return "", err
	}
	obj, err := getObject(ctx, gvr, ns, name)
	if err != nil {
		return "", err
	}
	return obj.GetResourceVersion(), nil
}

// noRelease fails when the agent has a HelmRelease in ns.
func noRelease(ns, name string) error {
	v, err := releaseVersion(ns, name)
	switch {
	case err != nil:
		return err
	case v != "":
		return fmt.Errorf("HelmRelease %s/%s exists (resourceVersion %s)", ns, name, v)
	}
	return nil
}

// infoOmitsPlatform: the admin's get_info lists no platform namespace, the
// editor's lists every one.
func (pe *organizationsPlatformEditors) infoOmitsPlatform() (string, error) {
	adminInfo, err := pe.info(pe.p.adminToken)
	if err != nil {
		return "", err
	}
	if problem := managedProblem(adminInfo.Namespaces.Managed, pe.platform, false); problem != "" {
		return "", fmt.Errorf("%s's get_info: %s", pe.p.admin.Email, problem)
	}
	editorInfo, err := pe.info(pe.editorToken)
	if err != nil {
		return "", err
	}
	if problem := managedProblem(editorInfo.Namespaces.Managed, pe.platform, true); problem != "" {
		return "", fmt.Errorf("%s's get_info: %s", pe.editor.Email, problem)
	}
	return fmt.Sprintf("%s's namespaces.managed %v, %s's %v", pe.p.admin.Email, adminInfo.Namespaces.Managed, pe.editor.Email, editorInfo.Namespaces.Managed), nil
}

// editorCreates: the editor's create_agent in the kagent namespace writes
// its HelmRelease.
func (pe *organizationsPlatformEditors) editorCreates() (string, error) {
	home := pe.home
	if err := chartSourceKept(home); err != nil {
		return "", err
	}
	if _, err := pe.answered(pe.editor.Email, pe.editorToken, "create_agent", pe.createArgs(platformEditorsAgent, map[string]any{dryRunArg: true})); err != nil {
		return "", err
	}
	if _, err := pe.answered(pe.editor.Email, pe.editorToken, "create_agent", pe.createArgs(platformEditorsAgent, nil)); err != nil {
		return "", err
	}
	v, err := releaseVersion(home, platformEditorsAgent)
	switch {
	case err != nil:
		return "", err
	case v == "":
		return "", fmt.Errorf("%s's create_agent %s was answered, and no HelmRelease %s/%s exists", pe.editor.Email, platformEditorsAgent, home, platformEditorsAgent)
	}
	return fmt.Sprintf("%s's create_agent %s in %s answered as a dry run and as a write; HelmRelease %s/%s written", pe.editor.Email, platformEditorsAgent, home, home, platformEditorsAgent), nil
}

// chartSourceKept fails, naming the finding, when ns has no agent chart
// OCIRepository: agent-manager creates it as the caller with a namespace's
// first agent, agent-platform:editor may only read it
// (giantswarm/agent-platform#1267), and with platform editors a
// cluster-admin's first write is refused, so nobody creates the first agent
// of a platform namespace without a keeper of its source through
// agent-manager. agent-platform-operator keeps public-agents' source, and
// the kagent namespace's from giantswarm/agent-platform-operator#96; before
// that, the kagent namespace's exists only while an agent runs there.
func chartSourceKept(ns string) error {
	gvr, err := gvrFor(ociRepositoriesResource)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	exists, err := objectExists(ctx, gvr, ns, agentChartSourceName)
	switch {
	case err != nil:
		return err
	case !exists:
		return fmt.Errorf("%s has no agent chart OCIRepository %s: agent-manager writes it as the caller with the namespace's first agent, agent-platform:editor may only read it (giantswarm/agent-platform#1267) and the platform editors' gate refuses a cluster-admin's write, so no person can create the first agent there through agent-manager. agent-platform-operator keeps it in public-agents and, from giantswarm/agent-platform-operator#96 with the chart's admission policy admitting it (giantswarm/agent-platform#1630), in the kagent namespace (docs/agents.md \"The platform editors part\")", ns, agentChartSourceName)
	}
	return nil
}

// ensureHomeModel gives home the lab's model where it is not the kagent
// namespace (public-agents: the platform's admin adds one there, the lab's
// `platform` adds one to the kagent namespace only), so the part's creates
// name it there.
func (pe *organizationsPlatformEditors) ensureHomeModel() error {
	if pe.home == pe.platform[0] {
		return nil
	}
	if err := pe.placeModel(pe.home, "as a platform admin adds it"); err != nil {
		return err
	}
	pe.model = organizationModel
	return nil
}

// placeModel places the lab's model in ns where ns holds none, as the lab
// gives each organization its model, and records it for cleanup.
func (pe *organizationsPlatformEditors) placeModel(ns, as string) error {
	gvr, err := gvrFor(kagentModelConfigsResource)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	exists, err := objectExists(ctx, gvr, ns, organizationModel)
	if err != nil || exists {
		return err
	}
	step("The lab's model %s/%s, %s (removed after the part)", ns, organizationModel, as)
	if err := ensureOrganizationModel(pe.p.cfg, ns); err != nil {
		return err
	}
	pe.placedModels = append(pe.placedModels, ns)
	return nil
}

// keptHome is the first platform namespace that keeps an agent chart
// source, else the kagent namespace (whose check then fails naming why).
func (pe *organizationsPlatformEditors) keptHome() string {
	for _, ns := range pe.platform {
		if chartSourceKept(ns) == nil {
			return ns
		}
	}
	return pe.platform[0]
}

// editorFirstAgents: the editor creates and deletes an agent in every other
// platform namespace, which fails, naming the finding, where it keeps no
// agent chart source, or where the source goes with the agent.
func (pe *organizationsPlatformEditors) editorFirstAgents() (string, error) {
	var done []string
	for _, ns := range pe.platform {
		if ns == pe.home {
			continue
		}
		if err := chartSourceKept(ns); err != nil {
			return "", err
		}
		extra := map[string]any{namespaceKey: ns}
		if ns != pe.platform[0] {
			// No model of the lab's there (public-agents): the platform's
			// admin adds one, as for the part's home.
			if err := pe.placeModel(ns, "as a platform admin adds it"); err != nil {
				return "", err
			}
			extra[modelConfigKey] = organizationModel
		}
		if _, err := pe.answered(pe.editor.Email, pe.editorToken, "create_agent", pe.createArgs(platformEditorsAgent, extra)); err != nil {
			return "", err
		}
		if _, err := pe.answered(pe.editor.Email, pe.editorToken, "delete_agent", map[string]any{nameKey: platformEditorsAgent, namespaceKey: ns}); err != nil {
			return "", err
		}
		if err := waitAgentGone(ns, platformEditorsAgent); err != nil {
			return "", err
		}
		if err := chartSourceStays(ns); err != nil {
			return "", err
		}
		done = append(done, ns)
	}
	if len(done) == 0 {
		return fmt.Sprintf("%s is the one platform namespace; the earlier checks cover it", pe.home), nil
	}
	return fmt.Sprintf("%s created and deleted %s in %s", pe.editor.Email, platformEditorsAgent, strings.Join(done, " and ")), nil
}

// adminCreateRefused: the admin's create_agent in every platform namespace
// is refused as a dry run and as a write, nothing written.
func (pe *organizationsPlatformEditors) adminCreateRefused() (string, error) {
	var text string
	for _, ns := range pe.platform {
		for _, dry := range []bool{true, false} {
			args := pe.createArgs(platformEditorsRefusedAgent, map[string]any{namespaceKey: ns})
			if dry {
				args[dryRunArg] = true
			}
			t, err := pe.refused("create_agent", args)
			if err != nil {
				return "", err
			}
			text = t
		}
		if err := noRelease(ns, platformEditorsRefusedAgent); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%s's create_agent %s in %s refused as a dry run and as a write in each (%s); no HelmRelease written", pe.p.admin.Email, platformEditorsRefusedAgent, strings.Join(pe.platform, " and "), excerpt(text, 400)), nil
}

// adminChangeRefused: the admin's update_agent and delete_agent of the
// editor's agent are refused, dry runs and writes, and its HelmRelease is
// the same object at the same resourceVersion.
func (pe *organizationsPlatformEditors) adminChangeRefused() (string, error) {
	home := pe.home
	before, err := releaseVersion(home, platformEditorsAgent)
	if err != nil {
		return "", err
	}
	if before == "" {
		return "", fmt.Errorf("no HelmRelease %s/%s to change", home, platformEditorsAgent)
	}
	update := map[string]any{nameKey: platformEditorsAgent, namespaceKey: home, descriptionKey: "a non-editor's change"}
	remove := map[string]any{nameKey: platformEditorsAgent, namespaceKey: home}
	var refusals []string
	for _, c := range []struct {
		tool string
		args map[string]any
	}{{"update_agent", update}, {"delete_agent", remove}} {
		for _, dry := range []bool{true, false} {
			args := map[string]any{}
			for k, v := range c.args {
				args[k] = v
			}
			if dry {
				args[dryRunArg] = true
			}
			if _, err := pe.refused(c.tool, args); err != nil {
				return "", err
			}
			refusals = append(refusals, fmt.Sprintf("%s (dry run %v)", c.tool, dry))
		}
	}
	after, err := releaseVersion(home, platformEditorsAgent)
	switch {
	case err != nil:
		return "", err
	case after != before:
		return "", fmt.Errorf("HelmRelease %s/%s went from resourceVersion %s to %q across the refused writes", home, platformEditorsAgent, before, after)
	}
	return fmt.Sprintf("%s refused %s of %s/%s; its HelmRelease still at resourceVersion %s", pe.p.admin.Email, strings.Join(refusals, ", "), home, platformEditorsAgent, before), nil
}

// adminCommitRefused: where agent-manager offers mode commit, the admin's
// create_agent in the kagent namespace in that mode is refused by the
// platform editors' gate, so no pull request is opened; a lab without mode
// commit is a skip naming the fix.
func (pe *organizationsPlatformEditors) adminCommitRefused() (string, error) {
	info, err := pe.info(pe.p.adminToken)
	if err != nil {
		return "", err
	}
	if !info.Capabilities[capabilityCommit] {
		return "", skipCheck("agent-manager offers no mode commit (get_info capabilities.commit is false), which refuses a write in mode commit before the platform editors' gate: commit mode needs platform.workspaces' github instance and a proof repository (docs/agents.md \"Commit mode\"), then `agentlab platform`")
	}
	home := pe.home
	text, err := pe.refused("create_agent", pe.createArgs(platformEditorsRefusedAgent, map[string]any{modeArg: modeCommit}))
	if err != nil {
		return "", err
	}
	if err := noRelease(home, platformEditorsRefusedAgent); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s's create_agent %s in %s in mode commit refused (%s): the refusal carries no pull request, and nothing is live", pe.p.admin.Email, platformEditorsRefusedAgent, home, excerpt(text, 200)), nil
}

// editorChangesAndDeletes: the editor's update_agent changes the agent's
// HelmRelease and their delete_agent removes it.
func (pe *organizationsPlatformEditors) editorChangesAndDeletes() (string, error) {
	text, err := platformAgentChangeAndDelete(pe.editor.Email, pe.editorToken, pe)
	if err != nil {
		return "", err
	}
	if err := chartSourceStays(pe.home); err != nil {
		return "", err
	}
	return text + fmt.Sprintf("; the agent chart OCIRepository %s/%s stays", pe.home, agentChartSourceName), nil
}

// chartSourceStays fails when ns lost its agent chart OCIRepository with the
// delete of the part's agent: the source the operator keeps is not
// agent-manager's to delete with a namespace's last agent, and the next
// editor's first agent there would need it again.
func chartSourceStays(ns string) error {
	if err := chartSourceKept(ns); err != nil {
		return fmt.Errorf("the agent chart OCIRepository %s/%s went with the delete of %s: agent-manager deletes a namespace's chart source with its last agent unless agent-platform-operator keeps it (its label agent-platform.giantswarm.io/organization-object), and a platform editor cannot create it again: %w", ns, agentChartSourceName, platformEditorsAgent, err)
	}
	return nil
}

// platformAgentChangeAndDelete: the person's update_agent of
// platformEditorsAgent in the kagent namespace moves its HelmRelease's
// resourceVersion, and their delete_agent removes it.
func platformAgentChangeAndDelete(who, token string, pe *organizationsPlatformEditors) (string, error) {
	home := pe.home
	before, err := releaseVersion(home, platformEditorsAgent)
	if err != nil {
		return "", err
	}
	if _, err := pe.answered(who, token, "update_agent", map[string]any{nameKey: platformEditorsAgent, namespaceKey: home, descriptionKey: "a platform editor's change"}); err != nil {
		return "", err
	}
	after, err := releaseVersion(home, platformEditorsAgent)
	switch {
	case err != nil:
		return "", err
	case after == "" || after == before:
		return "", fmt.Errorf("%s's update_agent %s was answered, and HelmRelease %s/%s went from resourceVersion %s to %q", who, platformEditorsAgent, home, platformEditorsAgent, before, after)
	}
	if _, err := pe.answered(who, token, "delete_agent", map[string]any{nameKey: platformEditorsAgent, namespaceKey: home}); err != nil {
		return "", err
	}
	if err := waitAgentGone(home, platformEditorsAgent); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s's update_agent moved HelmRelease %s/%s from resourceVersion %s to %s; their delete_agent removed it", who, home, platformEditorsAgent, before, after), nil
}

// adminWritesInOrganization: the admin creates and deletes an agent in
// agentlab-b, which they administer, and in its public namespace where the
// operator keeps one.
func (pe *organizationsPlatformEditors) adminWritesInOrganization() (string, error) {
	p := pe.p
	b, nsB, publicB := p.names[1], p.namespaces[1], p.publics[1]
	places := []struct {
		ns   string
		args map[string]any
	}{{nsB, map[string]any{organizationArg: b}}}
	if publicB != "" {
		places = append(places, struct {
			ns   string
			args map[string]any
		}{publicB, map[string]any{organizationArg: b, publicArg: true}})
	}
	var done []string
	for _, place := range places {
		if err := pe.placeModel(place.ns, "the organization's model, as its admin sets it"); err != nil {
			return "", err
		}
		create := map[string]any{nameKey: platformEditorsOrgAgent, modelConfigKey: organizationModel, toolsetKey: []string{presetNone}}
		remove := map[string]any{nameKey: platformEditorsOrgAgent}
		for k, v := range place.args {
			create[k], remove[k] = v, v
		}
		if _, err := pe.answered(p.admin.Email, p.adminToken, "create_agent", create); err != nil {
			return "", err
		}
		if v, err := releaseVersion(place.ns, platformEditorsOrgAgent); err != nil || v == "" {
			return "", fmt.Errorf("%s's create_agent %s in %s was answered, and HelmRelease %s/%s is not there (%v)", p.admin.Email, platformEditorsOrgAgent, place.ns, place.ns, platformEditorsOrgAgent, err)
		}
		if _, err := pe.answered(p.admin.Email, p.adminToken, "delete_agent", remove); err != nil {
			return "", err
		}
		if err := waitAgentGone(place.ns, platformEditorsOrgAgent); err != nil {
			return "", err
		}
		done = append(done, place.ns)
	}
	detail := fmt.Sprintf("%s created and deleted %s in %s", p.admin.Email, platformEditorsOrgAgent, strings.Join(done, " and "))
	if publicB == "" {
		detail += fmt.Sprintf("; %s has no public namespace (agent-platform-operator before %s), so none there", b, OrganizationPublicOperatorFloor)
	}
	return detail, nil
}

// infoListsPlatformToAdmin: without platform editors, the admin's get_info
// lists every platform namespace.
func (pe *organizationsPlatformEditors) infoListsPlatformToAdmin() (string, error) {
	info, err := pe.info(pe.p.adminToken)
	if err != nil {
		return "", err
	}
	if problem := managedProblem(info.Namespaces.Managed, pe.platform, true); problem != "" {
		return "", fmt.Errorf("%s's get_info: %s", pe.p.admin.Email, problem)
	}
	return fmt.Sprintf("%s's namespaces.managed %v", pe.p.admin.Email, info.Namespaces.Managed), nil
}

// adminWritesInPlatform: without platform editors, the admin's create_agent
// in the kagent namespace is answered as a dry run and as a write, and
// their update_agent and delete_agent of it too.
func (pe *organizationsPlatformEditors) adminWritesInPlatform() (string, error) {
	p, home := pe.p, pe.home
	if _, err := pe.answered(p.admin.Email, p.adminToken, "create_agent", pe.createArgs(platformEditorsAgent, map[string]any{dryRunArg: true})); err != nil {
		return "", err
	}
	if err := noRelease(home, platformEditorsAgent); err != nil {
		return "", fmt.Errorf("after the dry run: %w", err)
	}
	if _, err := pe.answered(p.admin.Email, p.adminToken, "create_agent", pe.createArgs(platformEditorsAgent, nil)); err != nil {
		return "", err
	}
	detail, err := platformAgentChangeAndDelete(p.admin.Email, p.adminToken, pe)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s's create_agent %s in %s answered as a dry run (nothing written) and as a write; %s", p.admin.Email, platformEditorsAgent, home, detail), nil
}

// cleanup removes the part's agents: the platform agent, a refused create
// that was not refused, and the organization agent of a failed run.
func (pe *organizationsPlatformEditors) cleanup() {
	gvr, err := gvrFor(fluxHelmReleaseResource)
	if err != nil {
		note("cleanup: %v", err)
		return
	}
	var targets [][2]string
	for _, ns := range pe.platform {
		targets = append(targets, [2]string{ns, platformEditorsAgent}, [2]string{ns, platformEditorsRefusedAgent})
	}
	for _, ns := range []string{pe.p.namespaces[1], pe.p.publics[1]} {
		if ns != "" {
			targets = append(targets, [2]string{ns, platformEditorsOrgAgent})
		}
	}
	for _, t := range targets {
		ctx, cancel := context.WithTimeout(context.Background(), 2*organizationReadyTimeout)
		if err := deleteObject(ctx, gvr, t[0], t[1], organizationReadyTimeout); err != nil {
			note("cleanup: %v", err)
		}
		cancel()
	}
	if len(pe.placedModels) == 0 {
		return
	}
	model, err := gvrFor(kagentModelConfigsResource)
	if err != nil {
		note("cleanup: %v", err)
		return
	}
	for _, o := range []struct {
		gvr  schema.GroupVersionResource
		name string
	}{{model, organizationModel}, {gvrSecrets, organizationModelSecret}} {
		for _, ns := range pe.placedModels {
			ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
			if err := deleteObject(ctx, o.gvr, ns, o.name, kubeReadTimeout); err != nil {
				note("cleanup: %v", err)
			}
			cancel()
		}
	}
}
