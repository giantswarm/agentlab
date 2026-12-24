package lab

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	mastersemver "github.com/Masterminds/semver/v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/agentlab/internal/config"
)

// An agent on the platform — the Generic agent chart 1.x contract as the
// proofs read and write it.
//
// One agent is one Flux HelmRelease of the `agent` chart in the kagent
// namespace, rendering from the namespace's shared OCIRepository `agent`
// that tracks the chart at 1.x. The platform chart's bundled engine renders
// it as the tenant ServiceAccount kagent-flux into one api.kagent.dev/v1alpha3
// AgentTemplate named after the release — annotated
// ui.giantswarm.io/display-name and ui.giantswarm.io/icon-url — one Agent of
// the same name pairing it with the Harness `agent.harness` names
// (spec.template.ref, spec.harnessRef) and, unless the toolset is exactly
// [preset:none], one RemoteMCPServer named after the agent that points at
// muster and carries the toolset as the X-Muster-Toolset header; the
// template binds it as its tools. The HelmRelease's `values.tools` is the
// stable anchor of the toolset; skills are `{name, git: {url, commit}, path}`
// or `{name, oci}` entries pinned at write time. Readiness is the Agent's
// status: Ready once the golden snapshot exists.
//
// Two writers put the same two Flux objects there: agent-manager as the
// signed-in person (the platform path — muster's x_agent-manager_create_agent,
// from an MCP session or through the portal's muster backend), and a
// HelmRelease the lab applies itself (the operator's kubectl path). One
// helper (readyAgent) knows both and when the agent is ready; every proof
// uses it. docs/agents.md.

const (
	// agentChartOCIRepository is the shared OCIRepository of the chart in the
	// namespace (kindOCIRepository); agentChartURL and agentChartRange what it
	// tracks; agentChartRange is the range without an agent-manager to
	// declare one (agentChartDeclared).
	kindOCIRepository       = "OCIRepository"
	kindHelmRelease         = "HelmRelease"
	agentChartOCIRepository = "agent"
	agentChartURL           = "oci://gsoci.azurecr.io/charts/giantswarm/agent"
	agentChartRange         = "1.x"
	// displayNameAnnotation and iconURLAnnotation carry the agent's friendly
	// name and avatar on the AgentTemplate (agent.displayName, agent.iconUrl).
	displayNameAnnotation = "ui.giantswarm.io/display-name"
	iconURLAnnotation     = "ui.giantswarm.io/icon-url"
	// discoveryLabel is the chart's opt-out of the controller's tool
	// discovery on the agent's RemoteMCPServer (muster is an OAuth resource
	// server; the agent resolves its tools at run time as the person).
	discoveryLabel         = "kagent.dev/discovery"
	discoveryDisabledValue = "disabled"
	// fluxHelmReleaseNameLabel is the provenance label helm-controller stamps
	// on every object a release renders.
	fluxHelmReleaseNameLabel = "helm.toolkit.fluxcd.io/name"
	// kagentFluxServiceAccount is the tenant identity every agent HelmRelease
	// runs as: the connectivity chart renders the ServiceAccount and its
	// RoleBinding from kagent.fluxServiceAccountName, and names it into
	// agent-manager's flux.helmReleaseServiceAccount. The engine is
	// multitenant: a HelmRelease that names no ServiceAccount runs as the
	// namespace's `default`, which holds no RBAC, and never renders.
	kagentFluxServiceAccount = "kagent-flux"
	// agentManagerFieldManager is the field manager agent-manager writes the
	// HelmRelease and the OCIRepository with (agents.FieldManager).
	agentManagerFieldManager = "agent-manager"
	// agentManagerToolPrefix prefixes agent-manager's tools as muster
	// aggregates them.
	agentManagerToolPrefix = "x_" + agentManagerMCPServer + "_"
	// The Flux API versions the direct writer's manifests name (the reads
	// resolve through discovery, gvrFor).
	fluxHelmReleaseAPIVersion   = "helm.toolkit.fluxcd.io/v2"
	fluxOCIRepositoryAPIVersion = "source.toolkit.fluxcd.io/v1"
	// helmReleaseInterval and ociRepositoryInterval are the Flux intervals
	// the direct writer composes — agent-manager's defaults.
	helmReleaseInterval   = "10m"
	ociRepositoryInterval = "30m"
	// agentReadyTimeout bounds an agent's readiness by default: the release
	// reconciled, the template compiled, the golden snapshot taken (≈ 10 s
	// with the runtime image cached, minutes cold or with a skill to fetch).
	agentReadyTimeout = 4 * time.Minute
	// agentGoneTimeout bounds a delete: helm-controller finishing the action
	// it runs (the 2.x chart's install waits on the Agent's Ready, up to
	// helm-controller's default 5m timeout for an agent that never becomes
	// Ready), its uninstall and the controller letting go of the template.
	agentGoneTimeout = 6 * time.Minute
)

// The agent-manager tool arguments and report fields the proofs share, next
// to the ones in proofs.go.
const (
	iconURLKey       = "iconUrl"
	skillsKey        = "skills"
	pluginsKey       = "plugins"
	refreshSkillsKey = "refreshSkills"
	// extraAgentSpecKey is the chart value merged over the template it renders,
	// its lists replaced whole.
	extraAgentSpecKey = "extraAgentSpec"
	// verdictFailed is get_agent_status's verdict for an agent the platform
	// will not get to run on its own.
	verdictFailed = "failed"
)

// The condition types kagent reports on an Agent (next to conditionReady
// and conditionResolvedRefs), the Ready reason it writes while the golden
// snapshot is pending, and the HelmRelease reasons helm-controller gives up
// with.
const (
	conditionAccepted   = "Accepted"
	conditionCompatible = "Compatible"
	readyReasonPending  = "ActorTemplatePending"
	readyReasonRetrying = "ActorTemplateRetrying"
	helmInstallFailed   = "InstallFailed"
	helmUpgradeFailed   = "UpgradeFailed"
)

// agentSpec is what every proof's agent is made of — the create_agent
// arguments and the chart values alike.
type agentSpec struct {
	// Name is the DNS-1123 technical name: the HelmRelease, the AgentTemplate
	// and the RemoteMCPServer.
	Name string
	// ModelConfig names an existing kagent ModelConfig of the namespace.
	ModelConfig string
	// DisplayName, Description, SystemMessage and IconURL are the agent's
	// own; empty keeps the chart's default.
	DisplayName, Description, SystemMessage, IconURL string
	// Toolset is the selector list muster resolves per request. nil declares
	// none: the chart's preset:default, implicit full access below chart 4.x
	// (the direct writer only — agent-manager refuses a create without one).
	Toolset []string
	// ChartLine is the agent chart line the direct writer writes values for;
	// createAgent fills it from the line the platform is on.
	ChartLine agentChartLine
	// Skills the agent mounts, pinned (agent-manager pins a ref for the
	// platform path; the direct writer takes a commit).
	Skills []agentSkill
	// Harness is the Harness the Agent references (agent.harness); "" is the
	// platform Harness. A name no Harness has leaves the Agent unresolved —
	// the direct writer's way to an agent nothing runs.
	Harness string
	// EgressPolicies names the EgressPolicies the agent may also reach, such
	// as the one that sends the person's GitHub login. agent-manager's
	// create_agent only: the direct writer refuses them.
	EgressPolicies []string
	// RequireApproval gates every tool call through the agent's muster
	// binding behind the person's approval, kagent's own
	// (spec.tools[].mcp.requireApproval, written through extraAgentSpec: the
	// chart has no value for it on every line): with the HITL extension
	// negotiated, the task pauses at input-required until the
	// decision. The direct writer only — agent-manager's create_agent has no
	// such argument.
	RequireApproval bool
	// MusterAudience is the audience the agent asks kagent for its Actor's
	// JWT with (the chart's muster.actorJwt.audiences): the egress gateway
	// adds that JWT to the agent's calls to muster. The direct writer fills
	// it from agent-manager's --muster-resource-identifier, the value
	// agent-manager composes into the agents it writes; "" renders none.
	MusterAudience string
	// Egress is the HTTP(S) origins the agent reaches beyond its compiled
	// destinations (agent.egress, the Agent's spec.egress); nil declares
	// none.
	Egress []string
	// Plugins are the packages the agent binds (agent-manager's plugins,
	// the chart's plugins), pinned by commit.
	Plugins []agentPlugin
	// GitAuthSecret names the Secret (key token) of the agent's namespace
	// its git skills are fetched with (the chart's
	// skillsGitAuthSecretRef.name, rendered as every git source's
	// credentialRef); "" fetches anonymously. The direct writer only.
	GitAuthSecret string
}

// agentSkill is one skills[] entry: a name, a directory and exactly one
// source, git or OCI. The JSON shape is agent-manager's argument and, minus
// Ref, the chart value.
type agentSkill struct {
	Name string    `json:"name,omitempty"`
	Path string    `json:"path,omitempty"`
	Git  *gitSkill `json:"git,omitempty"`
	OCI  string    `json:"oci,omitempty"`
}

// gitSkill is a skill in a git repository: the repository and a Ref
// agent-manager resolves to its head commit, or the Commit the pin already is
// (the chart takes commits only).
type gitSkill struct {
	URL    string `json:"url"`
	Ref    string `json:"ref,omitempty"`
	Commit string `json:"commit,omitempty"`
}

// agentPlugin is one plugins[] entry: exactly one source, the plugin's
// directory in it and the skills to enable from an Agent Plugins format
// package. Skills nil omits the selection, as a Claude-format plugin takes
// none; an empty Skills sends [], the selection that enables nothing.
type agentPlugin struct {
	Path   string
	Git    *gitSkill
	OCI    string
	Skills []string
}

func (p agentPlugin) MarshalJSON() ([]byte, error) {
	type source struct {
		Path string    `json:"path,omitempty"`
		Git  *gitSkill `json:"git,omitempty"`
		OCI  string    `json:"oci,omitempty"`
	}
	if p.Skills == nil {
		return json.Marshal(source{p.Path, p.Git, p.OCI})
	}
	return json.Marshal(struct {
		source
		Skills []string `json:"skills"`
	}{source{p.Path, p.Git, p.OCI}, p.Skills})
}

// harnessValue is the Harness the spec's Agent references (agent.harness).
func (s agentSpec) harnessValue() string {
	if s.Harness == "" {
		return kagentHarness
	}
	return s.Harness
}

// agentWritten is what a writer reports back: who the write ran as and
// which of the two Flux objects it created — the OCIRepository is shared per
// namespace and reused when it exists.
type agentWritten struct {
	RequestedBy   string
	HelmRelease   bool
	OCIRepository bool
}

// agentWriter is one way an agent's HelmRelease reaches the cluster.
type agentWriter interface {
	// createAgent writes the agent's HelmRelease, and the namespace's shared
	// OCIRepository of the chart when it is missing.
	createAgent(spec agentSpec) (*agentWritten, error)
	// String names the path for the steps.
	String() string
}

// agentManagerWriter is the platform path: agent-manager's create_agent as
// the person whose muster session this is.
type agentManagerWriter struct {
	session *musterSession
}

func (w agentManagerWriter) String() string {
	return "agent-manager (" + agentManagerToolPrefix + "create_agent through muster)"
}

func (w agentManagerWriter) createAgent(spec agentSpec) (*agentWritten, error) {
	args, err := createAgentArgs(spec)
	if err != nil {
		return nil, err
	}
	var created createAgentReport
	if err := w.session.callServerJSON(agentManagerToolPrefix+"create_agent", args, &created); err != nil {
		return nil, err
	}
	return created.written(), nil
}

// portalAgentManagerWriter is the portal's path to the same tool: the muster
// plugin's backend calls x_agent-manager_create_agent with the portal
// session's own forwarded Dex id_token (POST /api/muster/call), the way the
// Dev Portal's create flow does.
type portalAgentManagerWriter struct {
	ps *portalSession
}

func (w portalAgentManagerWriter) String() string {
	return "the portal (POST /api/muster/call " + agentManagerToolPrefix + "create_agent as " + w.ps.user.Email + ")"
}

func (w portalAgentManagerWriter) createAgent(spec agentSpec) (*agentWritten, error) {
	args, err := createAgentArgs(spec)
	if err != nil {
		return nil, err
	}
	status, raw, err := w.ps.musterPost("/call"+installationQuery, map[string]any{nameKey: agentManagerToolPrefix + "create_agent", argumentsKey: args})
	if err != nil {
		return nil, err
	}
	return portalCreateAgentReport(status, raw)
}

// portalCreateAgentReport reads POST /api/muster/call's answer for
// create_agent. Unlike an MCP session, the portal's backend
// (MusterMcpClient.callTool) has already looked through call_tool's
// `{isError, content}` envelope: a 200 carries the tool's payload itself —
// create_agent's report — and a tool-level refusal is thrown, so it arrives
// as a non-200 with Backstage's `{"error": {"message"}}` body.
func portalCreateAgentReport(status int, raw []byte) (*agentWritten, error) {
	if status != http.StatusOK {
		return nil, fmt.Errorf("%screate_agent through the portal answered %d: %s", agentManagerToolPrefix, status, excerpt(backstageErrorMessage(raw), 300))
	}
	var created createAgentReport
	if err := json.Unmarshal(raw, &created); err != nil {
		return nil, fmt.Errorf("%screate_agent through the portal: payload is not the expected JSON: %w\n%.300s", agentManagerToolPrefix, err, raw)
	}
	return created.written(), nil
}

// backstageErrorMessage is the message of Backstage's error middleware body
// (`{"error": {"name", "message"}, …}`), or the body itself when it is not
// one.
func backstageErrorMessage(raw []byte) string {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.Error.Message == "" {
		return string(raw)
	}
	return body.Error.Message
}

// createAgentReport is create_agent's result as the proofs read it.
type createAgentReport struct {
	RequestedBy string `json:"requestedBy"`
	Created     struct {
		HelmRelease   bool `json:"helmRelease"`
		OCIRepository bool `json:"ociRepository"`
	} `json:"created"`
}

func (r createAgentReport) written() *agentWritten {
	return &agentWritten{RequestedBy: r.RequestedBy, HelmRelease: r.Created.HelmRelease, OCIRepository: r.Created.OCIRepository}
}

// createAgentArgs composes create_agent's arguments from a spec: only what
// is set, so the chart's defaults apply to the rest. agent-manager places
// every agent on the platform Harness and requires a toolset.
func createAgentArgs(spec agentSpec) (map[string]any, error) {
	if spec.RequireApproval {
		return nil, fmt.Errorf("agent %s: agent-manager's create_agent takes no requireApproval; a HITL-gated muster binding is the direct HelmRelease writer's", spec.Name)
	}
	args := map[string]any{nameKey: spec.Name, modelConfigKey: spec.ModelConfig}
	for key, value := range map[string]string{
		displayNameKey: spec.DisplayName, descriptionKey: spec.Description, systemMessageKey: spec.SystemMessage, iconURLKey: spec.IconURL,
	} {
		if value != "" {
			args[key] = value
		}
	}
	// The platform Harness is agent-manager's default; another Harness of
	// the namespace is named, such as a coding Harness.
	if spec.Harness != "" && spec.Harness != kagentHarness {
		args[harnessKey] = spec.Harness
	}
	if spec.Toolset != nil {
		args[toolsetKey] = spec.Toolset
	}
	if len(spec.Skills) > 0 {
		args[skillsKey] = spec.Skills
	}
	if len(spec.Egress) > 0 {
		args[egressKey] = spec.Egress
	}
	if len(spec.EgressPolicies) > 0 {
		args[egressPolicyRefsKey] = spec.EgressPolicies
	}
	if len(spec.Plugins) > 0 {
		args[pluginsKey] = spec.Plugins
	}
	return args, nil
}

// helmReleaseWriter is the operator's path: the OCIRepository of the chart
// (when the namespace has none yet) and the agent's HelmRelease, applied by
// the lab as the same two objects agent-manager composes.
type helmReleaseWriter struct{}

func (helmReleaseWriter) String() string { return "a HelmRelease of the agent chart applied directly" }

func (helmReleaseWriter) createAgent(spec agentSpec) (*agentWritten, error) {
	if len(spec.EgressPolicies) > 0 {
		return nil, fmt.Errorf("agent %s: the direct HelmRelease writer takes no EgressPolicies", spec.Name)
	}
	for _, skill := range spec.Skills {
		if skill.Git != nil && skill.Git.Commit == "" {
			return nil, fmt.Errorf("agent %s: skill %s names no commit; the chart takes pinned skills only (agent-manager resolves a ref)", spec.Name, skill.Name)
		}
	}
	audience, err := musterActorAudience()
	if err != nil {
		return nil, err
	}
	spec.MusterAudience = audience
	want := agentChartRangeInUse()
	if spec.ChartLine, err = agentChartLineOf(want); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	written := &agentWritten{HelmRelease: true}
	ociGVR, err := gvrFor(fluxOCIRepositoryResource)
	if err != nil {
		return nil, err
	}
	current, exists, err := agentChartSourceRange(ctx, ociGVR)
	if err != nil {
		return nil, err
	}
	manifests := agentHelmReleaseManifest(spec)
	if !exists || current != want {
		written.OCIRepository = true
		manifests = agentOCIRepositoryManifest(want) + "---\n" + manifests
	}
	if _, err := applyManifests(ctx, []byte(manifests)); err != nil {
		return nil, err
	}
	return written, nil
}

// agentChartSourceRange is the range the namespace's shared chart source
// tracks today, and whether it exists at all.
func agentChartSourceRange(ctx context.Context, gvr schema.GroupVersionResource) (string, bool, error) {
	obj, err := getObject(ctx, gvr, kagentNamespace, agentChartOCIRepository)
	switch {
	case err == nil:
		semver, _, _ := unstructured.NestedString(obj.Object, "spec", "ref", "semver")
		return semver, true, nil
	case apierrors.IsNotFound(err):
		return "", false, nil
	default:
		return "", false, err
	}
}

// agentChartRangeInUse is the Generic chart range the platform composes into
// every agent namespace's OCIRepository: the range agent-manager declares
// (agentChartDeclared). The lab's own fixtures track the same range, so a
// fixture and an agent-manager agent resolve the same chart; without an
// agent-manager to ask, the default range.
func agentChartRangeInUse() string {
	if declared, err := agentChartDeclared(); err == nil {
		return declared
	}
	return agentChartRange
}

// onDeclaredChartLine is a line of the Generic agent chart, by its major version:
// each has values of its own, and the chart refuses a key it does not know.
type agentChartLine uint64

// agentChartLineOf is the line a version or range is on; an error for a range
// that admits releases of no major or of several.
func agentChartLineOf(semver string) (agentChartLine, error) {
	major, ok := agentChartMajor(semver)
	if !ok {
		return 0, fmt.Errorf("the agent chart at %q is on no single major line, so its values are unknown", semver)
	}
	return agentChartLine(major), nil
}

// agentChartLineInUse is the line of agentChartRangeInUse.
func agentChartLineInUse() (agentChartLine, error) { return agentChartLineOf(agentChartRangeInUse()) }

// toolListKey is the value holding the agent's tool list: `tools` from 3.x,
// where `toolset` is deprecated before 4.x refuses it.
func (l agentChartLine) toolListKey() string {
	if l >= 3 {
		return toolsKey
	}
	return toolsetKey
}

// refusesKey reports whether the line's chart refuses a tool list key.
func (l agentChartLine) refusesKey(key string) bool {
	return key == toolsKey && l < 3 || key == toolsetKey && l >= 4
}

// hasDefaultTools reports whether an agent without a tool list gets the
// chart's preset:default; before, muster gives it everything.
func (l agentChartLine) hasDefaultTools() bool { return l >= 4 }

// needsKagentVersion reports whether the chart renders kagent 2's Agent only
// with kagent.version: 2.8 does, 3.x drops the value.
func (l agentChartLine) needsKagentVersion() bool { return l == 2 }

// agentChartDeclared is the Generic chart range the lab's agent-manager
// declares: its --agent-chart-semver, which the meta chart sets from
// agent-manager.agentChart.semver (a line such as ">=2.0.0 <3.0.0", or a cap
// within it). The proofs assert every chart fact against this line.
func agentChartDeclared() (string, error) {
	gvr, err := gvrFor("deployments.apps")
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	deploy, err := getObject(ctx, gvr, platformNamespace, agentManagerFieldManager)
	if err != nil {
		return "", fmt.Errorf("the agent-manager Deployment in %s: %w", platformNamespace, err)
	}
	semver, ok := agentChartSemverArg(deploy)
	if !ok {
		return "", fmt.Errorf("the agent-manager Deployment in %s declares no --agent-chart-semver", platformNamespace)
	}
	return semver, nil
}

// agentChartSemverArg is the --agent-chart-semver of a Deployment's
// containers, and whether one sets it.
func agentChartSemverArg(deploy *unstructured.Unstructured) (string, bool) {
	containers, _, _ := unstructured.NestedSlice(deploy.Object, "spec", "template", "spec", "containers")
	for _, c := range containers {
		container, _ := c.(map[string]any)
		args, _, _ := unstructured.NestedStringSlice(container, "args")
		for _, arg := range args {
			if semver, ok := strings.CutPrefix(arg, "--agent-chart-semver="); ok && semver != "" {
				return semver, true
			}
		}
	}
	return "", false
}

// agentOCIRepositoryManifest is the namespace's shared chart source, as
// agent-manager composes it, at the range the platform is on.
func agentOCIRepositoryManifest(semver string) string {
	return fmt.Sprintf(`apiVersion: %s
kind: OCIRepository
metadata:
  name: %s
  namespace: %s
  labels:
    %s: %s
spec:
  interval: %s
  url: %s
  ref:
    semver: %q
`, fluxOCIRepositoryAPIVersion, agentChartOCIRepository, kagentNamespace, managedByLabel, managedByAgentlabValue, ociRepositoryInterval, agentChartURL, semver)
}

// onDeclaredChartLine reports whether semver (a range, or a chart version) stays
// on the line agent-manager declares: both admit exactly one major, the same
// one. The meta chart caps the line (">=1.5.0 <2.0.0", ">=2.0.0 <3.0.0") and
// agent-manager composes that cap into every namespace's OCIRepository. The
// major is the API boundary; a range that admits two majors is no line.
func onDeclaredChartLine(semver, declared string) bool {
	want, ok := agentChartMajor(declared)
	if !ok {
		return false
	}
	got, ok := agentChartMajor(semver)
	return ok && got == want
}

// checkAgentChartLine is onDeclaredChartLine as the proofs' error: what tracks
// which chart off the declared line, naming both.
func checkAgentChartLine(what, semver, declared string) error {
	if onDeclaredChartLine(semver, declared) {
		return nil
	}
	return fmt.Errorf("%s is the agent chart at %q, off the line agent-manager declares (--agent-chart-semver %q)", what, semver, declared)
}

// agentChartMajor is the one major semver admits: a version's own, or the
// only major whose releases a constraint lets through ("2.x", ">=2.0.0
// <3.0.0"). A constraint that admits none or several has none.
func agentChartMajor(semver string) (uint64, bool) {
	if v, err := mastersemver.StrictNewVersion(semver); err == nil {
		return v.Major(), true
	}
	c, err := mastersemver.NewConstraint(semver)
	if err != nil {
		return 0, false
	}
	var majors []uint64
	for major := uint64(0); major < 100; major++ {
		if agentChartMajorAdmitted(c, major) {
			majors = append(majors, major)
		}
	}
	if len(majors) != 1 {
		return 0, false
	}
	return majors[0], true
}

// agentChartMajorAdmitted reports whether c lets any release of major
// through, probing the first and a late patch of each minor.
func agentChartMajorAdmitted(c *mastersemver.Constraints, major uint64) bool {
	for minor := uint64(0); minor < 100; minor++ {
		for _, patch := range []uint64{0, 999} {
			if c.Check(mastersemver.New(major, minor, patch, "", "")) {
				return true
			}
		}
	}
	return false
}

// agentHelmReleaseManifest is the agent's HelmRelease: the chart by its
// OCIRepository, the tenant ServiceAccount, and the values the spec sets.
func agentHelmReleaseManifest(spec agentSpec) string {
	values, _ := json.Marshal(agentValues(spec))
	return fmt.Sprintf(`apiVersion: %s
kind: HelmRelease
metadata:
  name: %s
  namespace: %s
  labels:
    %s: %s
spec:
  interval: %s
  serviceAccountName: %s
  chartRef:
    kind: OCIRepository
    name: %s
    namespace: %s
  values: %s
`, fluxHelmReleaseAPIVersion, spec.Name, kagentNamespace, managedByLabel, managedByAgentlabValue, helmReleaseInterval, kagentFluxServiceAccount, agentChartOCIRepository, kagentNamespace, values)
}

// agentValues is the agent chart values of a spec: only what is set, plus the
// Harness the template is placed on.
func agentValues(spec agentSpec) map[string]any {
	agent := map[string]any{nameKey: spec.Name, "harness": spec.harnessValue()}
	if len(spec.Egress) > 0 {
		agent[egressKey] = spec.Egress
	}
	for key, value := range map[string]string{
		displayNameKey: spec.DisplayName, descriptionKey: spec.Description, systemMessageKey: spec.SystemMessage, iconURLKey: spec.IconURL,
	} {
		if value != "" {
			agent[key] = value
		}
	}
	values := map[string]any{"agent": agent, modelConfigKey: map[string]any{nameKey: spec.ModelConfig}}
	if spec.ChartLine.needsKagentVersion() {
		values[componentKagent] = map[string]any{"version": "2"}
	}
	if spec.Toolset != nil {
		values[spec.ChartLine.toolListKey()] = spec.Toolset
	}
	if spec.RequireApproval {
		values[extraAgentSpecKey] = map[string]any{toolsKey: []any{map[string]any{"mcp": map[string]any{
			"server":          map[string]any{kindKey: remoteMCPServerKind, nameKey: spec.Name},
			"requireApproval": true,
		}}}}
	}
	if spec.MusterAudience != "" {
		values[componentMuster] = map[string]any{"actorJwt": map[string]any{"audiences": []string{spec.MusterAudience}}}
	}
	if len(spec.Skills) > 0 {
		skills := make([]agentSkill, len(spec.Skills))
		for i, skill := range spec.Skills {
			skills[i] = skill
			if skill.Git != nil {
				pinned := *skill.Git
				pinned.Ref = ""
				skills[i].Git = &pinned
			}
		}
		values[skillsKey] = skills
	}
	if spec.GitAuthSecret != "" {
		values[skillsGitAuthSecretRefKey] = map[string]any{nameKey: spec.GitAuthSecret}
	}
	return values
}

// skillsGitAuthSecretRefKey is the chart value naming the Secret every git
// skill is fetched with.
const skillsGitAuthSecretRefKey = "skillsGitAuthSecretRef" // #nosec G101 -- a chart value NAME, not a credential

// agentRelease is the part of an agent's HelmRelease the proofs read.
type agentRelease struct {
	Metadata struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		ServiceAccountName string `json:"serviceAccountName"`
		ChartRef           struct {
			Kind      string `json:"kind"`
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"chartRef"`
		Values map[string]any `json:"values"`
	} `json:"spec"`
	Status struct {
		Conditions            []templateCondition `json:"conditions"`
		LastAttemptedRevision string              `json:"lastAttemptedRevision"`
		History               []struct {
			ChartVersion string `json:"chartVersion"`
			Status       string `json:"status"`
		} `json:"history"`
	} `json:"status"`
	// managers are the field managers on the release — who wrote it.
	managers []string
}

// readAgentRelease reads an agent's HelmRelease; a missing one is the
// apiserver's NotFound.
func readAgentRelease(name string) (*agentRelease, error) {
	obj, err := readKagentFluxObject(fluxHelmReleaseResource, name)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(obj.Object)
	if err != nil {
		return nil, err
	}
	var r agentRelease
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("parsing HelmRelease %s: %w", name, err)
	}
	for _, entry := range obj.GetManagedFields() {
		r.managers = append(r.managers, entry.Manager)
	}
	return &r, nil
}

// readKagentFluxObject reads one Flux object of the kagent namespace by
// resource argument.
func readKagentFluxObject(resourceArg, name string) (*unstructured.Unstructured, error) {
	gvr, err := gvrFor(resourceArg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	return getObject(ctx, gvr, kagentNamespace, name)
}

// toolset is the release's tool list, the stable anchor of the agent's
// toolset, and whether the release declares one at all: `values.tools`, or
// `values.toolset` on a chart line before it. An item may be a selector or, on
// 4.x, a selector with its approval (`server:github: Ask`), read as the
// selector.
func (r *agentRelease) toolset() ([]string, bool, error) {
	key := toolsKey
	raw, found := r.Spec.Values[key]
	if !found {
		key = toolsetKey
		raw, found = r.Spec.Values[key]
	}
	if !found || raw == nil {
		return nil, false, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, true, fmt.Errorf("HelmRelease %s values.%s is not a list: %v", r.Metadata.Name, key, raw)
	}
	toolset := make([]string, 0, len(items))
	for _, item := range items {
		switch item := item.(type) {
		case string:
			toolset = append(toolset, item)
			continue
		case map[string]any:
			if len(item) == 1 {
				toolset = slices.AppendSeq(toolset, maps.Keys(item))
				continue
			}
		}
		return nil, true, fmt.Errorf("HelmRelease %s values.%s holds an item that is no selector: %v", r.Metadata.Name, key, item)
	}
	return toolset, true, nil
}

// value is one string leaf of the release's values by path, "" when unset.
func (r *agentRelease) value(path ...string) string {
	s, _, _ := unstructured.NestedString(r.Spec.Values, path...)
	return s
}

// skillCommits are the release's git skills by name, each with its pinned
// commit.
func (r *agentRelease) skillCommits() map[string]string { return skillCommits(r.Spec.Values) }

// skillCommits reads a chart values map's git skills by name, each with its
// pinned commit.
func skillCommits(values map[string]any) map[string]string {
	commits := map[string]string{}
	skills, _, _ := unstructured.NestedSlice(values, skillsKey)
	for _, s := range skills {
		m, ok := s.(map[string]any)
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(m, nameKey)
		commit, _, _ := unstructured.NestedString(m, "git", "commit")
		commits[name] = commit
	}
	return commits
}

// chartVersion is the chart version the release last deployed (the newest
// history entry), else the revision it last attempted.
func (r *agentRelease) chartVersion() string {
	if len(r.Status.History) > 0 && r.Status.History[0].ChartVersion != "" {
		return r.Status.History[0].ChartVersion
	}
	return r.Status.LastAttemptedRevision
}

// ready is the release's Ready condition, "" while unreported.
func (r *agentRelease) ready() (status string, reason string, message string) {
	for _, c := range r.Status.Conditions {
		if c.Type == conditionReady {
			return c.Status, c.Reason, c.Message
		}
	}
	return "", "", ""
}

// agentChartSource is what the proofs read off the namespace's shared
// OCIRepository of the chart: its URL and the semver range it tracks.
func agentChartSource() (url, semver string, managers []string, err error) {
	obj, err := readKagentFluxObject(fluxOCIRepositoryResource, agentChartOCIRepository)
	if err != nil {
		return "", "", nil, err
	}
	url, _, _ = unstructured.NestedString(obj.Object, "spec", "url")
	semver, _, _ = unstructured.NestedString(obj.Object, "spec", "ref", "semver")
	for _, entry := range obj.GetManagedFields() {
		managers = append(managers, entry.Manager)
	}
	return url, semver, managers, nil
}

// agentReadiness is how waiting on an agent ended: Ready on the platform
// Harness, a failure the platform will not get past on its own (terminal:
// the release's render refused, an Agent condition False for good, the
// Agent referencing another Harness), or the timeout — with the last reads
// and the reason, worded, and the time it took.
type agentReadiness struct {
	template *agentTemplate
	agent    *agentObject
	release  *agentRelease
	ready    bool
	terminal bool
	reason   string
	elapsed  time.Duration
}

// waitAgentReady is the one wait every proof shares: it polls an agent's
// HelmRelease (when it has one), its AgentTemplate and its Agent until the
// Agent, on the platform Harness, reports Ready on the desired revision —
// the golden snapshot — or until a terminal failure, or until the timeout.
// A read that keeps failing (not NotFound) is the error; a template or an
// Agent that is not there yet is waited for.
func waitAgentReady(name string, timeout time.Duration) (agentReadiness, error) {
	return waitAgentReadyOn(name, kagentHarness, timeout)
}

// waitAgentReadyOn is waitAgentReady for an Agent that must reference the
// named Harness.
func waitAgentReadyOn(name, harness string, timeout time.Duration) (agentReadiness, error) {
	r, err := waitReadiness(func() (agentReadiness, error) { return readAgentReadinessOn(name, harness) }, timeout)
	if err != nil {
		return r, fmt.Errorf("agent %s: %w", name, err)
	}
	return r, nil
}

// waitReadiness polls read until the agent is Ready, fails for good, or the
// read fails, within timeout. Every golden boot kagent reports crashed for
// the first time grants the wait a fresh timeout: kagent starts a crashed
// boot over until its retry budget is spent and only then fails the Agent,
// so a boot that crashes every time (a BYO adapter refusing its
// configuration) ends as that failure, not as a timeout.
func waitReadiness(read func() (agentReadiness, error), timeout time.Duration) (agentReadiness, error) {
	started := time.Now()
	deadline := started.Add(timeout)
	crashed := 0
	for {
		r, err := read()
		r.elapsed = time.Since(started)
		if err != nil || r.ready || r.terminal {
			return r, err
		}
		if r.agent != nil {
			if attempt := goldenBootAttempt(&r.agent.Status); attempt > crashed {
				crashed = attempt
				if renewed := time.Now().Add(timeout); renewed.After(deadline) {
					deadline = renewed
				}
			}
		}
		if !time.Now().Before(deadline) {
			return r, nil
		}
		time.Sleep(pollInterval)
	}
}

// goldenBootFailed matches kagent's Ready message for a crashed golden boot
// it starts over (ActorTemplateRetrying): "golden boot N of M failed (...)",
// after "Agent <ns>/<name>: " on a parent whose Shared child crashed.
var goldenBootFailed = regexp.MustCompile(`golden boot (\d+) of \d+ failed`)

// goldenBootAttempt is the number of the last crashed golden boot an Agent's
// Ready condition reports while kagent retries it, 0 when it reports none.
func goldenBootAttempt(s *agentStatus) int {
	for _, c := range s.Conditions {
		if c.Type != conditionReady || c.Reason != readyReasonRetrying {
			continue
		}
		if m := goldenBootFailed.FindStringSubmatch(c.Message); m != nil {
			attempt, _ := strconv.Atoi(m[1])
			return attempt
		}
	}
	return 0
}

// readAgentReadinessOn is one reading of an agent's state (waitAgentReady's
// probe): the release first, then the template, then the Agent, which must
// reference the named Harness.
func readAgentReadinessOn(name, harness string) (agentReadiness, error) {
	var r agentReadiness
	release, err := readAgentRelease(name)
	switch {
	case err == nil:
		r.release = release
		if status, reason, message := release.ready(); status == condFalseStatus && (reason == helmInstallFailed || reason == helmUpgradeFailed) {
			r.terminal, r.reason = true, fmt.Sprintf("HelmRelease %s: Ready=False %s: %s", name, reason, message)
			return r, nil
		} else if status != conditionTrue {
			r.reason = fmt.Sprintf("HelmRelease %s: Ready=%q %s %s", name, status, reason, excerpt(message, 160))
		}
	case !apierrors.IsNotFound(err):
		return r, err
	}
	template, err := readAgentTemplate(name)
	switch {
	case apierrors.IsNotFound(err):
		if r.release == nil {
			r.reason = "neither a HelmRelease nor an AgentTemplate " + name + " yet"
		} else if r.reason == "" {
			r.reason = fmt.Sprintf("HelmRelease %s is Ready but its template is not rendered yet (no AgentTemplate, no Agent carrying it inline)", name)
		}
		return r, nil
	case err != nil:
		return r, err
	}
	r.template = template
	agent, err := readAgent(name)
	switch {
	case apierrors.IsNotFound(err):
		r.reason = fmt.Sprintf("AgentTemplate %s is there but no Agent %s pairs it with a Harness yet", name, name)
		return r, nil
	case err != nil:
		return r, err
	}
	r.agent = agent
	if text, terminal := terminalAgentFailure(&agent.Status); terminal {
		r.terminal, r.reason = true, fmt.Sprintf("Agent %s on Harness %s: %s", name, agent.harnessName(), text)
		return r, nil
	}
	if got := agent.harnessName(); got != harness {
		r.terminal, r.reason = true, fmt.Sprintf("Agent %s references Harness %q, not the platform Harness %s", name, got, harness)
		return r, nil
	}
	if !agent.rendersTemplate(name) {
		r.terminal, r.reason = true, fmt.Sprintf("Agent %s references AgentTemplate %q, not %s or its template inline", name, agent.templateName(), name)
		return r, nil
	}
	if agent.Status.ObservedGeneration < agent.Metadata.Generation || len(agent.Status.Conditions) == 0 {
		r.reason = fmt.Sprintf("kagent has not reported on Agent %s yet", name)
		return r, nil
	}
	if status, _ := agent.Status.condition(conditionReady); status == conditionTrue && agent.Status.DesiredRevision == agent.Status.LatestSuccessfulRevision {
		r.ready = true
		return r, nil
	}
	status, message := agent.Status.condition(conditionReady)
	r.reason = fmt.Sprintf("Agent %s on Harness %s: Ready=%q %s (revision %.12s compiling%s)", name, harness, status, excerpt(message, 160), agent.Status.DesiredRevision, warningsNote(agent.Status.Warnings))
	return r, nil
}

// terminalAgentFailure reads an Agent's conditions for a failure the
// controller will not retry: ResolvedRefs or Compatible False, or Ready False
// for a reason other than the golden snapshot still pending
// (ActorTemplatePending) or its boot started over after a failed attempt
// (ActorTemplateRetrying, while attempts are left). ActorTemplateFailed carries Substrate's own error
// for the boot, ActorTemplateConflict an immutable-template clash. The text
// is the condition as the evidence quotes it.
func terminalAgentFailure(s *agentStatus) (string, bool) {
	for _, c := range s.Conditions {
		if c.Status != condFalseStatus {
			continue
		}
		switch c.Type {
		case conditionResolvedRefs, conditionCompatible:
			return c.String(), true
		case conditionReady:
			if c.Reason != readyReasonPending && c.Reason != readyReasonRetrying {
				return c.String(), true
			}
		}
	}
	return "", false
}

// readyAgent is the one helper behind every proof's agent: the spec written
// by the writer, then waited for until it is Ready on the platform Harness.
// The caller removes the agent (removeAgent) on every path. The error of a
// failed or timed-out boot carries the reason and where to look; the
// readiness carries the template and the Agent as last read.
func readyAgent(w agentWriter, spec agentSpec, timeout time.Duration) (agentReadiness, *agentWritten, error) {
	written, err := w.createAgent(spec)
	if err != nil {
		return agentReadiness{}, nil, fmt.Errorf("creating agent %s through %s: %w", spec.Name, w, err)
	}
	r, err := waitAgentReady(spec.Name, timeout)
	if err != nil {
		return r, written, err
	}
	if !r.ready {
		return r, written, r.failure(spec.Name, timeout)
	}
	return r, written, nil
}

// failure words a readiness that did not end Ready: what was seen last and
// how to look further.
func (r agentReadiness) failure(name string, timeout time.Duration) error {
	verdict := fmt.Sprintf("never became Ready on Harness %s within %s", kagentHarness, max(timeout, r.elapsed).Round(time.Second))
	if r.terminal {
		verdict = fmt.Sprintf("failed for good after %s", r.elapsed.Round(time.Second))
	}
	// A golden boot that cannot reach what it fetches fails its readiness
	// for a reason only Substrate's egress gateway knows: its refusals are
	// part of the verdict.
	egress := ""
	if lines := egressFindings(); len(lines) > 0 {
		egress = "\n" + strings.Join(lines, "\n")
	}
	return fmt.Errorf("agent %s %s: %s;%s\ncheck `kubectl -n %s get %s,%s,%s,%s %s -o yaml`", name, verdict, r.reason, egress, kagentNamespace, fluxHelmReleaseResource, agentResource, agentTemplateResource, remoteMCPServerResource, name)
}

// agentResources are the four resources an agent is on the cluster: its
// HelmRelease and the three objects the release renders. The Agent goes
// before the template it references.
var agentResources = []string{fluxHelmReleaseResource, agentResource, agentTemplateResource, remoteMCPServerResource}

// removeAgent deletes everything an agent is on the cluster and waits for
// it to be gone, bounded: the HelmRelease (helm-controller uninstalls the
// render), then whatever is left directly — a bare Agent, its AgentTemplate
// and the RemoteMCPServer of the agent's name — ignoring what is not there.
// For the cleanup paths and the leftovers of aborted runs; the error says
// what stays.
func removeAgent(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), agentGoneTimeout+kubeReadTimeout)
	defer cancel()
	for i, resource := range agentResources {
		gvr, err := gvrFor(resource)
		if err != nil {
			return err
		}
		// The release first, waited for: its uninstall takes the render along.
		waitGone := time.Duration(0)
		if i == 0 {
			waitGone = agentGoneTimeout
		}
		if err := deleteObject(ctx, gvr, kagentNamespace, name, waitGone); err != nil {
			return err
		}
	}
	return waitAgentRemoved(name)
}

// waitAgentRemoved waits, bounded, for nothing of the agent to be left on the
// cluster: no HelmRelease, no Agent, no AgentTemplate, no RemoteMCPServer of
// its name.
func waitAgentRemoved(name string) error {
	gvrs := make([]schema.GroupVersionResource, 0, len(agentResources))
	for _, resource := range agentResources {
		gvr, err := gvrFor(resource)
		if err != nil {
			return err
		}
		gvrs = append(gvrs, gvr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), agentGoneTimeout+kubeReadTimeout)
	defer cancel()
	var left []string
	gone := waitFor(int(agentGoneTimeout/pollInterval), pollInterval, func() bool {
		left = left[:0]
		for i, gvr := range gvrs {
			if exists, err := objectExists(ctx, gvr, kagentNamespace, name); err != nil || exists {
				left = append(left, agentResources[i])
			}
		}
		return len(left) == 0
	})
	if !gone {
		return fmt.Errorf("agent %s: %s still there %s after the delete", name, strings.Join(left, " and "), agentGoneTimeout)
	}
	return nil
}

// agentExists reports whether anything of the agent is on the cluster: its
// HelmRelease, its Agent, its AgentTemplate or its RemoteMCPServer.
func agentExists(name string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	for _, resource := range agentResources {
		gvr, err := gvrFor(resource)
		if err != nil {
			continue
		}
		if exists, _ := objectExists(ctx, gvr, kagentNamespace, name); exists {
			return true
		}
	}
	return false
}

// firstTurnAs is one turn on an agent that has just become Ready, as the
// person whose token is given: the first resume of a cold worker can run
// into Substrate's un-retried ResumeActor deadline and wedge that instance,
// so a failed first turn is said and tried once more — never more, and never
// silently.
func firstTurnAs(cfg *config.Config, name, token, prompt string) (string, error) {
	reply, _, err := firstSessionTurnAs(cfg, name, token, prompt)
	return reply, err
}

// firstSessionTurnAs is firstTurnAs that also returns the id of the Session
// the answered turn ran in.
func firstSessionTurnAs(cfg *config.Config, name, token, prompt string) (reply, sessionID string, err error) {
	reply, sessionID, err = agentSessionTurnOf(cfg, "", agentRef(name), token, prompt)
	if err == nil {
		return reply, sessionID, nil
	}
	note("the first turn on %s failed (%s) — one retry, a cold worker's ResumeActor deadline is not retried by Substrate", name, excerpt(err.Error(), 200))
	return agentSessionTurnOf(cfg, "", agentRef(name), token, prompt)
}

// toolsetHeaderOf is the X-Muster-Toolset the agent's runtime sends, read
// off the RemoteMCPServer the template binds: the header's value and true,
// or "" and false for a server without the header (a release that declares
// no toolset on an agent chart below 4.x). An error when the template binds no
// MCP server at all (the chat-only shape, preset:none) or the bound server
// cannot be read.
func toolsetHeaderOf(t *agentTemplate) (string, bool, error) {
	server := t.mcpServer()
	if server == "" {
		return "", false, fmt.Errorf("no MCP server binding (spec.tools)")
	}
	rms, err := readKagentObject(remoteMCPServerResource, server)
	if err != nil {
		return "", false, fmt.Errorf("the bound RemoteMCPServer %s: %w", server, err)
	}
	return remoteMCPServerHeader(rms, toolsetHeader)
}

// remoteMCPServerHeader is the value of one spec.headersFrom entry of a
// RemoteMCPServer — its literal value, or the Secret key it names, decoded —
// and whether the entry is there.
func remoteMCPServerHeader(rms *unstructured.Unstructured, name string) (string, bool, error) {
	headers, _, _ := unstructured.NestedSlice(rms.Object, "spec", "headersFrom")
	for _, h := range headers {
		m, ok := h.(map[string]any)
		if !ok {
			continue
		}
		if got, _, _ := unstructured.NestedString(m, nameKey); got != name {
			continue
		}
		if value, found, _ := unstructured.NestedString(m, "value"); found {
			return value, true, nil
		}
		kind, _, _ := unstructured.NestedString(m, "valueFrom", fieldTypeKey)
		secret, _, _ := unstructured.NestedString(m, "valueFrom", nameKey)
		key, _, _ := unstructured.NestedString(m, "valueFrom", "key")
		if kind != kindSecret {
			return "", true, fmt.Errorf("RemoteMCPServer %s takes %s from a %s (%s/%s), not a value the proof can read", rms.GetName(), name, kind, secret, key)
		}
		ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
		defer cancel()
		value, err := secretDataKey(ctx, rms.GetNamespace(), secret, key)
		if err != nil {
			return "", true, fmt.Errorf("RemoteMCPServer %s takes %s from Secret %s/%s: %w", rms.GetName(), name, secret, key, err)
		}
		return string(value), true, nil
	}
	return "", false, nil
}

// fieldTypeKey is the `type` key of a headersFrom valueFrom (Secret | ConfigMap).
const fieldTypeKey = "type"
