package lab

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/google/uuid"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	sigsyaml "sigs.k8s.io/yaml"

	apiv1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1"

	"github.com/giantswarm/agentlab/internal/config"
)

// The public part of the organizations proof (giantswarm/giantswarm#39646,
// the organization-sharing plan's "End to end" test, docs/agents.md "The
// public part"): every organization shares agents and MCP servers with every
// person on the installation through its public namespace, which
// agent-platform-operator keeps beside its organization namespace from its
// 0.7 line and binds the installation's "everyone" in
// (agent-platform:everyone, to agent-platform:platform-user).
//
// The part stands on the proof's two organizations and members: alice is a
// member of agentlab-a and no member of agentlab-b, bob an editor of
// agentlab-b. agentlab-b's admins (platform-admins, the lab's admin) publish
// an agent through create_agent with public: true and an MCP server in its
// public namespace, and the same server in its organization namespace; the
// server is agentlab's fake pro in a container on the kind network, which
// answers without a bearer: muster gives a server outside its own namespace
// no identity. Then the verdicts of checks(). Every part of an organization
// that the proof's other parts read (the rosters, muster's listings) is
// removed again, by this part's cleanup and by the proof's setUp.
//
// The move of an agent back out of the public namespace (slice 5 of the
// plan) is not here.
const (
	organizationPublicPart = "public"
	connectorPresetArg     = "preset"
	// OrganizationPublicOperatorFloor and OrganizationPublicManagerFloor are
	// the first agent-platform-operator, which keeps every organization's
	// public namespace with the everyone binding
	// (giantswarm/agent-platform-operator#83), and the first agent-manager
	// whose tools take public (giantswarm/agent-manager#528, #529).
	// OrganizationPublicGatewayFloor is the first klaus-gateway that starts a
	// public agent from Slack (giantswarm/klaus-gateway#656).
	OrganizationPublicOperatorFloor = "0.7.0-rc.1"
	OrganizationPublicManagerFloor  = "4.2.0-rc.3"
	OrganizationPublicGatewayFloor  = "4.21.0-rc.3"
	// organizationPublicChart is the first agent-platform chart that runs the
	// operator's 0.7 line (giantswarm/agent-platform#1567).
	organizationPublicChart = "4.190.0-rc.8"
	// publicSpaceLabel, set to publicSpaceValue, marks an organization's
	// public namespace (agent-platform-operator's api/v1alpha1.SpaceLabel);
	// the organization namespace carries none.
	publicSpaceLabel = "agent-platform.giantswarm.io/space"
	publicSpaceValue = "public"
	// everyoneBinding is the operator's RoleBinding of the installation's
	// "everyone" in a public namespace, to platformUserRole.
	everyoneBinding  = "agent-platform:everyone"
	platformUserRole = "agent-platform:platform-user"
	// publicArg is the argument of agent-manager's tools that sends a call to
	// the organization's public namespace.
	publicArg = "public"
	// codeConflict starts agent-manager's refusal of a write the state
	// refuses.
	codeConflict = "conflict"
	// contentNotKustomized is in agent-manager's refusal of a public write
	// whose content path has no kustomization file (internal/agents/commit.go,
	// ContentNotKustomized).
	contentNotKustomized = "has no kustomization file"
	// The part's fixtures: agentlab-b's public agent, alice's agent in
	// agentlab-a whose toolset names agentlab-b's public server, the agent of
	// the mode commit write (never live), the MCP server in both namespaces
	// of agentlab-b and the Service in front of its container.
	organizationsPublicAgent       = "agentlab-organizations-public"
	organizationsPublicToolsAgent  = "agentlab-organizations-public-tools"
	organizationsPublicCommitAgent = "agentlab-organizations-public-commit"
	organizationsPublicMCPServer   = "agentlab-public-mcp"
	organizationsPublicMCPService  = "agentlab-public-mcp"
	// organizationsPublicMCPSuffix ends the fixture container's name.
	organizationsPublicMCPSuffix = "public-mcp"
	// mcpFixtureBinaryFlag is the command's flag that names another binary
	// for the fixture's container.
	mcpFixtureBinaryFlag = "--mcp-fixture-binary"
	// organizationsPublicClient names the part's muster sessions.
	organizationsPublicClient = "organizations-public"
	// kagentAgents and kagentSessions are the kagent resources the part's
	// access reviews ask about.
	kagentAgents   = "agents"
	kagentSessions = "sessions"
	// commitKustomizedAttempts bounds, in pollInterval steps, how long the
	// landing's write is tried again while agent-manager still reads the
	// content path without the kustomization file the part merged.
	commitKustomizedAttempts = 10
	// musterClockLead is how far muster's clock, the kind VM's, may run ahead
	// of this host's: muster stamps its records of a call that ended at a
	// host instant up to that much later. The agent's turn's window in
	// muster's log opens that much after the proof's start_session as the
	// person (turnWindowOpens) and ends that much after the turn
	// (musterWindow); the proof makes no call to muster as the person between
	// the turn's end and its read of the log (it deletes the Session only
	// after), so neither end admits the proof's own records.
	musterClockLead = 10 * time.Second
	// proofMergeWait bounds, in proofMergePoll steps, the wait for the part's
	// setup pull request to read merged: where the proof repository's base
	// requires a merge queue, the queue merges it only once its checks pass.
	proofMergeWait = 10 * time.Minute
	proofMergePoll = 10 * time.Second
	// prStateMerged and prStateClosed are the states of a pull request, as
	// `gh pr view --json state` answers them, that end the wait.
	prStateMerged = "MERGED"
	prStateClosed = "CLOSED"
	// proofKustomizationMarker starts the kustomization file the part writes
	// in a proof repository: a run finds its own file by it.
	proofKustomizationMarker = "# Written by agentlab organizations-test --part public"
)

// kustomizationFiles are the names Kustomize reads a directory's
// kustomization from, in agent-manager's order (agents.KustomizationFiles).
var kustomizationFiles = []string{"kustomization.yaml", "kustomization.yml", "Kustomization"}

// organizationPublicFloors are the components the public part stands on,
// with their first builds that serve the public namespaces.
var organizationPublicFloors = map[string]*semver.Version{
	agentPlatformOperator: semver.MustParse(OrganizationPublicOperatorFloor),
	agentManagerMCPServer: semver.MustParse(OrganizationPublicManagerFloor),
}

// publicMCPHost is the fixture's Service as muster dials it, publicMCPURL
// its MCP endpoint.
var (
	publicMCPHost = organizationsPublicMCPService + "." + platformNamespace + ".svc.cluster.local"
	publicMCPURL  = "http://" + publicMCPHost + proFakeMCPPath
)

// musterPrivateHosts are the hosts muster may call for an organization's
// MCPServer although they resolve in the cluster, over plain http
// (muster.outbound.privateHosts, HACKS.md U53), while the organizations are
// on and the chart runs a muster that takes the key
// (config.MusterOutboundChartFloor on): the public part's fixture, and for
// the credentials part's tenant sign-in fixture (credentialsSignInManifest),
// which is muster itself, muster's own Service, where the fixture points
// (oauthFixtureURL), and muster's public host, the fixture's issuer, whose
// metadata, registration and token endpoints muster calls through the same
// guard and which resolves to the edge's cluster IP in the lab.
func musterPrivateHosts(cfg *config.Config) []string {
	if !cfg.OrganizationsEnabled() || !cfg.MusterOutboundChart() {
		return nil
	}
	return []string{publicMCPHost, musterServiceHost, musterPublicHost(cfg)}
}

// musterPublicHost is the host of muster's public URL (cfg.MusterBaseURL),
// without the edge's port: muster's guard lists hosts only.
func musterPublicHost(cfg *config.Config) string {
	return componentMuster + "." + cfg.Platform.Domain
}

// publicSlackSkip is why the part's Slack check does not run, "" when it
// does: --skip-slack, or a lab that runs no klaus-gateway
// (platform.klausGateway off) and names none with --gateway-image or
// --gateway-binary.
func publicSlackSkip(skipSlack, klausGateway bool, image, binary string) string {
	switch {
	case skipSlack:
		return "--skip-slack"
	case !klausGateway && image == "" && binary == "":
		return "the lab runs no klaus-gateway (platform.klausGateway off): `agentlab configure --klaus-gateway`, then `agentlab platform`, runs one, " +
			"or --gateway-image names one; the check needs klaus-gateway " + OrganizationPublicGatewayFloor + " or later"
	}
	return ""
}

// publicFloorProblem words the components whose image is a release before
// its floor in organizationPublicFloors, with what installs a build from it;
// "" when none is. images are the components' images by component; a tag
// that cannot tell (a local or dev build) is left to the run.
func publicFloorProblem(images map[string]string) string {
	var problems []string
	for _, component := range slices.Sorted(maps.Keys(organizationPublicFloors)) {
		if floor := organizationPublicFloors[component]; releaseBefore(images[component], floor) {
			problems = append(problems, fmt.Sprintf("%s (image %s): a release before %s", component, images[component], floor))
		}
	}
	if len(problems) == 0 {
		return ""
	}
	return fmt.Sprintf("the public part needs %s %s and %s %s or later, which keep every organization's public namespace and take public on agent-manager's tools, but:\n\n%s\n\n"+
		"The agent-platform chart runs the operator's 0.7 line from %s (`agentlab configure --chart-version`). "+
		"Let its ranges admit an agent-manager release candidate with the platform.valuesFiles overlay of %s "+
		"(gitops.prereleases, or components.%s.versionRange), then `agentlab platform`",
		agentPlatformOperator, OrganizationPublicOperatorFloor, agentManagerMCPServer, OrganizationPublicManagerFloor,
		indent(strings.Join(problems, "\n"), "  "), organizationPublicChart, organizationKindDocs, agentManagerMCPServer)
}

// checkPublicNamespacesServed refuses, by name and version, an operator or
// an agent-manager before its public floor.
func checkPublicNamespacesServed() error {
	k, err := labKube()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	images := map[string]string{}
	for component := range organizationPublicFloors {
		d, err := k.clientset.AppsV1().Deployments(platformNamespace).Get(ctx, component, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("reading Deployment %s/%s: %w", platformNamespace, component, err)
		}
		images[component] = componentAccessOf(d).image
	}
	if problem := publicFloorProblem(images); problem != "" {
		return errors.New(problem)
	}
	return nil
}

// checkPublicGateway refuses the gateway of the part's Slack check (where it
// runs, publicSlackSkip) before anything is written when it is a release
// before OrganizationPublicGatewayFloor; a local binary is left to the run.
func checkPublicGateway(cfg *config.Config, opts OrganizationsTestOptions) error {
	image, err := resolveGatewayImage(cfg, opts.GatewayImage, opts.GatewayBinary)
	if err != nil {
		return err
	}
	if opts.GatewayBinary == "" && releaseBefore(image, semver.MustParse(OrganizationPublicGatewayFloor)) {
		return fmt.Errorf("the public part's Slack check needs klaus-gateway %s or later, which starts a public agent with organization and public: true (giantswarm/klaus-gateway#656), but the gateway is %s: name one with --gateway-image, or leave Slack out with --skip-slack",
			OrganizationPublicGatewayFloor, image)
	}
	return nil
}

// publicNamespacesProblem words what is wrong with an organization's two
// namespaces, "" when nothing is: both reported, two namespaces, each
// labelled with the organization's name and UID, the public one with the
// space label set to public and the organization namespace without it.
func publicNamespacesProblem(org, uid, namespace, public string, namespaceLabels, publicLabels map[string]string) string {
	var problems []string
	switch {
	case namespace == "":
		problems = append(problems, "no organization namespace in the agentPlatform entry of status.namespaces")
	case public == "":
		problems = append(problems, "no public namespace in status.capabilities.agentPlatform.publicNamespace")
	case namespace == public:
		problems = append(problems, fmt.Sprintf("one namespace, %s, for both", namespace))
	}
	if len(problems) > 0 {
		return strings.Join(problems, "; ")
	}
	for _, ns := range []struct {
		name   string
		labels map[string]string
	}{{namespace, namespaceLabels}, {public, publicLabels}} {
		if got := ns.labels[organizationLabel]; got != org {
			problems = append(problems, fmt.Sprintf("%s carries %s=%q, want %q", ns.name, organizationLabel, got, org))
		}
		if got := ns.labels[organizationUIDLabel]; got != uid {
			problems = append(problems, fmt.Sprintf("%s carries %s=%q, want the organization's UID %q", ns.name, organizationUIDLabel, got, uid))
		}
	}
	if got := publicLabels[publicSpaceLabel]; got != publicSpaceValue {
		problems = append(problems, fmt.Sprintf("the public namespace %s carries %s=%q, want %q", public, publicSpaceLabel, got, publicSpaceValue))
	}
	if got, ok := namespaceLabels[publicSpaceLabel]; ok {
		problems = append(problems, fmt.Sprintf("the organization namespace %s carries %s=%q, want none", namespace, publicSpaceLabel, got))
	}
	return strings.Join(problems, "; ")
}

// everyoneBindingProblem words what is wrong with a public namespace's
// everyone binding (nil: none), "" when nothing is: the ClusterRole
// agent-platform:platform-user, bound to at least one subject.
func everyoneBindingProblem(b *rbacv1.RoleBinding) string {
	switch {
	case b == nil:
		return "no RoleBinding " + everyoneBinding
	case b.RoleRef.Kind != clusterRoleKind || b.RoleRef.Name != platformUserRole:
		return fmt.Sprintf("%s binds %s %s, want ClusterRole %s", everyoneBinding, b.RoleRef.Kind, b.RoleRef.Name, platformUserRole)
	case len(b.Subjects) == 0:
		return fmt.Sprintf("%s binds nobody: the chart forwards the operator tenants.platform.users as its everyone", everyoneBinding)
	}
	return ""
}

// publicListedAgent and publicListedNamespace are what list_agents with
// public: true and no organization answers of an agent and of a public
// namespace (agent-manager internal/api/public.go).
type publicListedAgent struct {
	Name         string `json:"name"`
	Namespace    string `json:"namespace"`
	Organization string `json:"organization"`
	Public       bool   `json:"public"`
}

type publicListedNamespace struct {
	Namespace    string `json:"namespace"`
	Organization string `json:"organization"`
}

// publicListing is list_agents' answer with public: true and no
// organization.
type publicListing struct {
	Agents           []publicListedAgent     `json:"agents"`
	PublicNamespaces []publicListedNamespace `json:"publicNamespaces"`
}

// publicAgentProblem words what is wrong with the listing's row of the
// public agent ns/name of org, "" when nothing is: the row names org and
// public: true, and publicNamespaces names ns with org.
func publicAgentProblem(l publicListing, ns, name, org string) string {
	var problems []string
	i := slices.IndexFunc(l.Agents, func(a publicListedAgent) bool { return a.Namespace == ns && a.Name == name })
	if i < 0 {
		problems = append(problems, fmt.Sprintf("no agent %s/%s", ns, name))
	} else if a := l.Agents[i]; a.Organization != org || !a.Public {
		problems = append(problems, fmt.Sprintf("%s/%s answers organization %q and public %v, want %q and true", ns, name, a.Organization, a.Public, org))
	}
	if !slices.Contains(l.PublicNamespaces, publicListedNamespace{Namespace: ns, Organization: org}) {
		problems = append(problems, fmt.Sprintf("publicNamespaces %v does not name %s of %s", l.PublicNamespaces, ns, org))
	}
	return strings.Join(problems, "; ")
}

// namesNamespace reports whether the listing names ns: an agent of it, or
// an entry of publicNamespaces.
func namesNamespace(l publicListing, ns string) bool {
	return slices.ContainsFunc(l.Agents, func(a publicListedAgent) bool { return a.Namespace == ns }) ||
		slices.ContainsFunc(l.PublicNamespaces, func(n publicListedNamespace) bool { return n.Namespace == ns })
}

// publicStarted is the part of start_session's answer the part reads.
type publicStarted struct {
	Session struct {
		ID      string `json:"id"`
		Creator string `json:"creator"`
	} `json:"session"`
	Organization string `json:"organization"`
	Public       bool   `json:"public"`
}

// publicRowProblem words what is wrong with a Slack roster row of a public
// agent of org, "" when nothing is: klaus-gateway names its tenant as the
// organization followed by " · Public" (its agentPublicMarker), so the row
// never reads like the organization's own agent of that name.
func publicRowProblem(text, org string) string {
	first, _, _ := strings.Cut(text, "\n")
	parts := strings.Split(first, " · ")
	if len(parts) < 3 || parts[1] != organizationTenant(org) || parts[2] != "Public" {
		return fmt.Sprintf("the row %q does not name the tenant %q followed by Public", first, organizationTenant(org))
	}
	return ""
}

// outsidePath are the files that are not under dir.
func outsidePath(files []string, dir string) []string {
	prefix := strings.TrimSuffix(dir, "/") + "/"
	var out []string
	for _, f := range files {
		if !strings.HasPrefix(f, prefix) {
			out = append(out, f)
		}
	}
	return out
}

// contentKustomization is the kustomization file among a directory's
// entries, by the names Kustomize reads (kustomizationFiles, in its order);
// "" when there is none.
func contentKustomization(entries []string) string {
	for _, name := range kustomizationFiles {
		if slices.Contains(entries, name) {
			return name
		}
	}
	return ""
}

// repoEntry is one entry of a repository directory: its name, and whether it
// is a directory.
type repoEntry struct {
	name string
	dir  bool
}

// parseRepoEntries reads the lines `<type> <name>` of GitHub's contents API
// (type dir, file, symlink or submodule).
func parseRepoEntries(out string) []repoEntry {
	var entries []repoEntry
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		kind, name, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || name == "" {
			continue
		}
		entries = append(entries, repoEntry{name: name, dir: kind == "dir"})
	}
	return entries
}

// repoEntryNames are the entries' names.
func repoEntryNames(entries []repoEntry) []string {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.name)
	}
	return names
}

// contentResources are what Flux's generated kustomization takes in from an
// organization's content path that has no kustomization file, as the
// resources of the one the part writes there, relative to the path and
// sorted: every YAML file of the path and of its plain subdirectories, at any
// depth, and each subdirectory that holds a kustomization file of its own,
// which Kustomize builds as a whole. Kustomize refuses a resource directory
// without one, so a plain subdirectory is never listed as a directory. The
// public path, hidden entries and kustomization files are left out. list
// reads a directory's entries by its path relative to the content path (""
// for the path itself); a directory that cannot be read fails the walk,
// since a short list would drop content from what Flux applies.
func contentResources(list func(dir string) ([]repoEntry, error)) ([]string, error) {
	var resources []string
	var walk func(dir string, entries []repoEntry) error
	walk = func(dir string, entries []repoEntry) error {
		for _, e := range entries {
			rel := path.Join(dir, e.name)
			switch {
			case strings.HasPrefix(e.name, "."), slices.Contains(kustomizationFiles, e.name), dir == "" && e.name == publicSpaceValue:
			case e.dir:
				sub, err := list(rel)
				if err != nil {
					return err
				}
				if contentKustomization(repoEntryNames(sub)) != "" {
					resources = append(resources, rel)
				} else if err := walk(rel, sub); err != nil {
					return err
				}
			case strings.HasSuffix(e.name, ".yaml"), strings.HasSuffix(e.name, ".yml"):
				resources = append(resources, rel)
			}
		}
		return nil
	}
	top, err := list("")
	if err != nil {
		return nil, err
	}
	if err := walk("", top); err != nil {
		return nil, err
	}
	slices.Sort(resources)
	return resources, nil
}

// contentKustomizationFile is the kustomization.yaml the part writes into an
// organization's content path that has none, listing resources
// (contentResources). It starts with proofKustomizationMarker, so a later
// run knows it as the part's own.
func contentKustomizationFile(resources []string) []byte {
	var b strings.Builder
	b.WriteString(proofKustomizationMarker + `: the content path's kustomization file, which a public write in mode commit needs
# (agent-manager docs/organizations-commit-mode.md "The public path"). It lists the path's
# YAML files, those of its plain subdirectories and its subdirectories that hold a
# kustomization file, and never public/. The part's next run removes it and writes it again.
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
`)
	if len(resources) == 0 {
		b.WriteString("resources: []\n")
		return []byte(b.String())
	}
	b.WriteString("resources:\n")
	for _, r := range resources {
		b.WriteString("  - " + r + "\n")
	}
	return []byte(b.String())
}

// isProofKustomization reports whether a kustomization file is the one the
// part writes (contentKustomizationFile).
func isProofKustomization(raw []byte) bool {
	return strings.HasPrefix(string(raw), proofKustomizationMarker)
}

// kustomizationListsPublic reports whether a kustomization file takes in the
// public path: an entry of its resources, bases (merged into resources by
// Kustomize) or components that is the public path, or a path under it, in
// any spelling of the relative path.
func kustomizationListsPublic(raw []byte) (bool, error) {
	var k struct {
		Resources  []string `json:"resources"`
		Bases      []string `json:"bases"`
		Components []string `json:"components"`
	}
	if err := sigsyaml.Unmarshal(raw, &k); err != nil {
		return false, fmt.Errorf("the kustomization: %w", err)
	}
	return slices.ContainsFunc(slices.Concat(k.Resources, k.Bases, k.Components), func(entry string) bool {
		clean := path.Clean(entry)
		return clean == publicSpaceValue || strings.HasPrefix(clean, publicSpaceValue+"/")
	}), nil
}

// tenantToolName is the name muster exposes a tool of the server of an
// organization namespace under: x_<namespace>_<server>_<tool>.
func tenantToolName(ns, server, tool string) string {
	return "x_" + ns + "_" + server + "_" + tool
}

// publicToolPrompt asks an agent for one call of the fixture's tool through
// muster's call_tool.
func publicToolPrompt(tool string) string {
	return "Call muster's call_tool tool with name " + tool + ` and arguments {"` + argBoard + `":"` + proFakeBoard + `"}, then reply with the number of issues it lists, nothing else.`
}

// listIssuesCalls counts the fixture's list_issues calls on its board.
func listIssuesCalls(calls []proFakeCall) int {
	n := 0
	for _, c := range calls {
		if c.Tool == proToolListIssues && c.Arguments[argBoard] == proFakeBoard {
			n++
		}
	}
	return n
}

// removePublicFixtures deletes what the public part writes in an
// organization's namespace and public namespace, best effort: the MCP
// server and the moved agent in both, and in the public namespace the public
// agent and the organization's model. An empty namespace is skipped.
func removePublicFixtures(ns, public string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*organizationReadyTimeout)
	defer cancel()
	remove := func(resource, namespace, name string, waitGone time.Duration) {
		if namespace == "" {
			return
		}
		gvr, err := gvrFor(resource)
		if err != nil {
			note("cleanup: %v", err)
			return
		}
		if err := deleteObject(ctx, gvr, namespace, name, waitGone); err != nil {
			note("cleanup: %v", err)
		}
	}
	remove(musterMCPServerResource, ns, organizationsPublicMCPServer, kubeReadTimeout)
	remove(musterMCPServerResource, public, organizationsPublicMCPServer, kubeReadTimeout)
	remove(fluxHelmReleaseResource, public, organizationsPublicAgent, organizationReadyTimeout)
	remove(fluxHelmReleaseResource, ns, organizationsPublicMoveAgent, organizationReadyTimeout)
	remove(fluxHelmReleaseResource, public, organizationsPublicMoveAgent, organizationReadyTimeout)
	if public == "" {
		return
	}
	if mc, err := modelConfigGVR(); err != nil {
		note("cleanup: %v", err)
	} else if err := deleteObject(ctx, mc, public, organizationModel, 0); err != nil {
		note("cleanup: %v", err)
	}
	if err := deleteObject(ctx, gvrSecrets, public, organizationModelSecret, 0); err != nil {
		note("cleanup: %v", err)
	}
}

// modelKeySkip is why a turn on the model of ns cannot answer: its key is
// the lab's placeholder or missing; "" when it holds a key.
func modelKeySkip(ns string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	state, err := anthropicSecretState(ctx, ns, organizationModelSecret)
	if err != nil {
		return "", err
	}
	if state == anthropicKeyReal {
		return "", nil
	}
	return fmt.Sprintf("the model key of %s (Secret %s/%s) is the lab's placeholder or missing, so every turn fails at Anthropic: place the key (docs/secrets.md), then run again", ns, ns, organizationModelSecret), nil
}

// organizationsPublic is one run of the public part.
type organizationsPublic struct {
	p *organizationsProof
	// fixture is the MCP server fixture's container, nil until publish.
	fixture *proFakeContainer
	// closers stop the fixture's container and Service.
	closers []func()
	// session is alice's Session on agentlab-b's public agent, for the turn.
	session *apiv1.Session
	// commit is where the mode-commit checks write, nil until the first of
	// them ran.
	commit *publicCommit
}

// publicCommit is where the part's public writes in mode commit go: the
// proof repository, its base branch, agentlab-b's content path, and the
// kustomization file there that the landing is proven against; skip is why
// the checks do not run, "" when they do.
type publicCommit struct {
	skip, repo, base, content, kustomization string
}

// runPublic is the public part: the namespaces' verdict, whether muster
// serves the fixture to agentlab-b's namespaces, agentlab-b's publications,
// then the other verdicts.
func (p *organizationsProof) runPublic() error {
	pub := &organizationsPublic{p: p}
	defer pub.close()
	first, err := pub.namespacesCheck().verdict()
	if err != nil {
		return err
	}
	p.add(first)
	if err := pub.musterServesFixture(); err != nil {
		return err
	}
	if err := pub.publish(); err != nil {
		return err
	}
	deletes := organizationCheck{surface: surfaceMuster, boundary: "an organization admin deletes the organization's connector from its public namespace and its own namespace with connector-manager's delete_connector (organization, public), dry run first, and muster's MCPServer is gone from both",
		run: pub.connectorManagerDeletes}
	for _, c := range slices.Concat(pub.checks(), pub.moveChecks(), []organizationCheck{deletes}) {
		v, err := c.verdict()
		if err != nil {
			return err
		}
		p.add(v)
	}
	return nil
}

// musterServesFixture refuses, with the fix, a muster that would not serve
// the fixture to agentlab-b's namespaces: one whose namespace selector
// leaves them out, or whose outbound guard refuses the fixture's host
// (HACKS.md U53). muster reads both when it starts, so the part cannot set
// them during a run.
func (pub *organizationsPublic) musterServesFixture() error {
	_, _, _, nsB, _, publicB := pub.names()
	tenancy, err := readMusterConfig()
	if err != nil {
		return err
	}
	nsLabels, err := namespaceLabels([]string{publicB, nsB})
	if err != nil {
		return err
	}
	connectorLabels := labels.Set{managedByLabel: "connector-manager"}
	if problem := firstNonEmpty(tenancy.problem(nsLabels, connectorLabels), tenancy.privateHostProblem(publicMCPHost)); problem != "" {
		return errors.New(problem)
	}
	return nil
}

// close stops the fixture; the proof's cleanup removes the rest.
func (pub *organizationsPublic) close() {
	for i := len(pub.closers) - 1; i >= 0; i-- {
		pub.closers[i]()
	}
}

// names are the organizations, their namespaces and public namespaces.
func (pub *organizationsPublic) names() (a, b, nsA, nsB, publicA, publicB string) {
	p := pub.p
	return p.names[0], p.names[1], p.namespaces[0], p.namespaces[1], p.publics[0], p.publics[1]
}

// namespacesCheck is the first verdict: the namespaces, their labels and the
// everyone binding.
func (pub *organizationsPublic) namespacesCheck() organizationCheck {
	return organizationCheck{surface: surfaceKubernetes,
		boundary: "each organization has an organization namespace and a public namespace, both labelled with its name and UID and only the public one with " + publicSpaceLabel + "=" + publicSpaceValue + "; the operator's " + everyoneBinding + " there gives every person " + platformUserRole + ", so a person of another organization may list its agents and start sessions there, not in its organization namespace",
		run:      pub.namespaces}
}

// checks are the verdicts after the publications, in the order they run.
func (pub *organizationsPublic) checks() []organizationCheck {
	return []organizationCheck{
		{surface: surfaceKubernetes, boundary: "an editor of an organization cannot publish: their agent's create in its public namespace is refused by RBAC, in its organization namespace admitted, and its admin's create in the public namespace admitted (dry runs)",
			run: pub.editorRefusedByRBAC},
		{surface: surfaceAgentManager, boundary: "an editor's create_agent with organization and public: true is refused, nothing written, while its admin's is admitted (dry runs)",
			run: pub.editorRefusedByTools},
		{surface: surfaceAgentManager, boundary: "a person who is no member lists the organization's public agent with list_agents and public: true, with its organization and public: true, and its public namespace under publicNamespaces",
			run: pub.listsPublicAgent},
		{surface: surfaceAgentManager, boundary: "list_agents with public: true names no empty public namespace, one the person may list and that holds no agent and no MCP server, while the other's is named",
			run: pub.emptyNotNamed},
		{surface: surfaceAgentManager, boundary: "a person who is no member starts a Session on the organization's public agent with organization and public: true, as its creator; without public the organization reads as one that does not exist",
			run: pub.startsSession},
		{surface: surfaceKagent, boundary: "the person's turn on the other organization's public agent answers",
			run: pub.publicTurn},
		{surface: surfaceMuster, boundary: "a person who is no member lists the organization's public MCP server through muster, and not the same server of its organization namespace, which its member lists",
			run: pub.listsPublicServer},
		{surface: surfaceMuster, boundary: "an agent's toolset that names another organization's public server resolves on the person's own catalogue: muster dispatches the call to the server, under the person's subject; the same toolset naming that organization's namespace's server is refused for the person and answered for its member",
			run: pub.toolsetResolves},
		{surface: surfaceKagent, boundary: "an agent of the person's organization whose toolset names another organization's public server calls it in a turn, as the person at muster",
			run: pub.agentCallsPublicServer},
		{surface: surfaceGitHub, boundary: "a public write in mode commit is refused (conflict) while the organization's content path has no kustomization file, nothing written; the part then adds that path's kustomization.yaml in the proof repository, listing what the path holds and not public",
			run: pub.commitRefusedWithoutKustomization},
		{surface: surfaceGitHub, boundary: "with the content path's kustomization.yaml, a public write in mode commit lands under <content path>/public only, and that kustomization.yaml does not list public",
			run: pub.commitLandsInPublicPath},
		{surface: surfaceSlack, boundary: "a person who is no member starts the organization's public agent from Slack: the roster row names the organization followed by Public, and the conversation answers in a Session they created",
			run: pub.slackStart},
	}
}

// namespaces reads both namespaces of each organization, their labels and
// the everyone binding, and asks the API server as alice what the binding
// gives her in agentlab-b's namespaces.
func (pub *organizationsPublic) namespaces() (string, error) {
	p := pub.p
	k, err := labKube()
	if err != nil {
		return "", err
	}
	gvr, err := gvrFor(organizationResource)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	var seen []string
	for i, name := range p.names {
		obj, err := getObject(ctx, gvr, "", name)
		if err != nil {
			return "", err
		}
		state, err := organizationStateFrom(obj)
		if err != nil {
			return "", err
		}
		var nsLabels map[string]labels.Set
		if state.namespace != "" && state.publicNamespace != "" {
			if nsLabels, err = namespaceLabels([]string{state.namespace, state.publicNamespace}); err != nil {
				return "", err
			}
		}
		if problem := publicNamespacesProblem(name, string(obj.GetUID()), state.namespace, state.publicNamespace, nsLabels[state.namespace], nsLabels[state.publicNamespace]); problem != "" {
			return "", fmt.Errorf("organization %s: %s — agent-platform-operator keeps both from %s (docs/agents.md \"The public part\")", name, problem, OrganizationPublicOperatorFloor)
		}
		p.publics[i] = state.publicNamespace
		binding, err := k.clientset.RbacV1().RoleBindings(state.publicNamespace).Get(ctx, everyoneBinding, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			binding = nil
		case err != nil:
			return "", err
		}
		if problem := everyoneBindingProblem(binding); problem != "" {
			return "", fmt.Errorf("public namespace %s of %s: %s", state.publicNamespace, name, problem)
		}
		seen = append(seen, fmt.Sprintf("%s: %s and %s, %s binding %s to %s", name, state.namespace, state.publicNamespace, everyoneBinding, subjectsLine(binding.Subjects), platformUserRole))
	}
	nsB, publicB := p.namespaces[1], p.publics[1]
	alice := p.members[0]
	_, cs, err := personClients(p.tokens[0])
	if err != nil {
		return "", err
	}
	for _, review := range []struct {
		ns, verb, resource string
		want               bool
	}{
		{publicB, reviewVerbList, kagentAgents, true},
		{publicB, reviewVerbCreate, kagentSessions, true},
		{nsB, reviewVerbList, kagentAgents, false},
	} {
		allowed, err := selfAccess(cs, review.ns, review.verb, kagentAPIGroup, review.resource)
		if err != nil {
			return "", err
		}
		if allowed != review.want {
			return "", fmt.Errorf("a SelfSubjectAccessReview as %s answers %v for %s %s.%s in %s, want %v", alice.Email, allowed, review.verb, review.resource, kagentAPIGroup, review.ns, review.want)
		}
	}
	return fmt.Sprintf("%s; SelfSubjectAccessReviews as %s: list agents and create sessions in %s allowed, list agents in %s denied", strings.Join(seen, "; "), alice.Email, publicB, nsB), nil
}

// publish has agentlab-b's admin publish in its public namespace: the
// organization's model, the agent through create_agent with public: true,
// and the MCP server fixture there and in the organization namespace.
func (pub *organizationsPublic) publish() error {
	p := pub.p
	_, b, _, nsB, _, publicB := pub.names()
	step("%s, an admin of %s (spec.admins %s), publishes in %s: the model %s, the agent %s (create_agent with organization %s and public: true) and the MCP server %s; the same server in %s",
		p.admin.Email, b, platformAdminsGroup, publicB, organizationModel, organizationsPublicAgent, b, organizationsPublicMCPServer, nsB)
	if err := ensureOrganizationModel(p.cfg, publicB); err != nil {
		return err
	}
	s, err := openMusterSession(p.cfg, p.adminToken, organizationsPublicClient)
	if err != nil {
		return err
	}
	env, err := s.callToolEnvelope(agentManagerToolPrefix+"create_agent", map[string]any{
		organizationArg: b, publicArg: true, nameKey: organizationsPublicAgent, modelConfigKey: organizationModel,
		toolsetKey: []string{presetNone}, modeArg: modeApply,
	})
	if err != nil {
		return err
	}
	if env.IsError {
		return fmt.Errorf("%s's create_agent %s with organization %s and public: true was refused: %s", p.admin.Email, organizationsPublicAgent, b, excerpt(envelopeText(env), 400))
	}
	if got := answerOrganization(envelopeText(env)); got != b {
		return fmt.Errorf("create_agent %s with public: true answered for organization %q, want %s: %s", organizationsPublicAgent, got, b, excerpt(envelopeText(env), 300))
	}
	boot, err := waitOrganizationAgentReady(publicB, organizationsPublicAgent, organizationsTestReadyTimeout)
	if err != nil {
		return err
	}
	note("%s/%s Ready in %s", publicB, organizationsPublicAgent, boot.Round(time.Second))
	if err := pub.startFixture(); err != nil {
		return err
	}
	for _, target := range pub.publicProofConnectorTargets() {
		ns := target.namespace
		if err := createPublicProofConnector(s, p.cfg.AdminUser(), b, target); err != nil {
			return err
		}
		state, err := waitTenantMCPServerState(ns, organizationsPublicMCPServer, mcpServerStateConnected)
		if err != nil {
			return err
		}
		note("MCPServer %s %s", tenantServerKey(ns, organizationsPublicMCPServer), state)
	}
	return nil
}

// connectorManagerToolPrefix is how muster names connector-manager's tools.
const connectorManagerToolPrefix = "x_connector-manager_"

// deleteConnectorTool is connector-manager's tool that deletes a connector.
const deleteConnectorTool = "delete_connector"

// publicProofConnectorTargets are where the part writes its connector:
// agentlab-b's public namespace (public: true) and its own namespace.
func (pub *organizationsPublic) publicProofConnectorTargets() []connectorTarget {
	_, _, _, nsB, _, publicB := pub.names()
	return []connectorTarget{{namespace: publicB, public: true}, {namespace: nsB}}
}

// connectorTarget is one place of the fixture connector: its namespace and
// whether that is the organization's public one.
type connectorTarget struct {
	namespace string
	public    bool
}

func createPublicProofConnector(session *musterSession, admin *config.User, organization string, target connectorTarget) error {
	return writePublicProofConnector(session, admin, "create_connector", organization, target, map[string]any{
		modeArg:            modeApply,
		connectorPresetArg: "allow-all",
		crSpec: map[string]any{
			"description": "Agentlab public connector fixture",
			"type":        "streamable-http",
			urlKey:        publicMCPURL,
			"autoStart":   true,
		},
	})
}

// writePublicProofConnector calls connector-manager's tool on the fixture
// connector in organization's target, as a dry run and then for real, admin
// approving each call muster asks about, and
// refuses an answer of another dry run, one that names another connector or
// namespace, and a delete's that does not say it deleted: delete_connector
// answers deleted, not the connector.
func writePublicProofConnector(session *musterSession, admin *config.User, tool, organization string, target connectorTarget, arguments map[string]any) error {
	arguments[organizationArg] = organization
	arguments[publicArg] = target.public
	arguments[nameKey] = organizationsPublicMCPServer
	for _, dryRun := range []bool{true, false} {
		arguments["dryRun"] = dryRun
		var result struct {
			DryRun    bool `json:"dryRun"`
			Deleted   bool `json:"deleted"`
			Connector struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"connector"`
		}
		if err := callServerJSONApproved(session, admin, connectorManagerToolPrefix+tool, arguments, &result); err != nil {
			return fmt.Errorf("%s %s/%s (dry run %t): %w", tool, target.namespace, organizationsPublicMCPServer, dryRun, err)
		}
		if tool == deleteConnectorTool {
			if result.DryRun != dryRun || result.Deleted == dryRun {
				return fmt.Errorf("%s of %s/%s returned dryRun=%t deleted=%t, want dryRun=%t deleted=%t", tool,
					target.namespace, organizationsPublicMCPServer, result.DryRun, result.Deleted, dryRun, !dryRun)
			}
			continue
		}
		if result.Connector.Name != organizationsPublicMCPServer || result.Connector.Namespace != target.namespace || result.DryRun != dryRun {
			return fmt.Errorf("%s returned %s/%s with dryRun=%t, want %s/%s with dryRun=%t", tool,
				result.Connector.Namespace, result.Connector.Name, result.DryRun, target.namespace, organizationsPublicMCPServer, dryRun)
		}
	}
	return nil
}

// connectorManagerDeletes deletes the fixture connector from both places
// with connector-manager's delete_connector and waits until muster's
// MCPServer is gone from each.
func (pub *organizationsPublic) connectorManagerDeletes() (string, error) {
	p := pub.p
	_, b, _, _, _, _ := pub.names()
	s, err := openMusterSession(p.cfg, p.adminToken, organizationsPublicClient)
	if err != nil {
		return "", err
	}
	gvr, err := gvrFor(musterMCPServerResource)
	if err != nil {
		return "", err
	}
	targets := pub.publicProofConnectorTargets()
	for _, target := range targets {
		if err := writePublicProofConnector(s, p.cfg.AdminUser(), deleteConnectorTool, b, target, map[string]any{modeArg: modeApply}); err != nil {
			return "", err
		}
		gone := waitFor(int(organizationsMusterSettle/pollInterval), pollInterval, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
			defer cancel()
			_, err := getObject(ctx, gvr, target.namespace, organizationsPublicMCPServer)
			return apierrors.IsNotFound(err)
		})
		if !gone {
			return "", fmt.Errorf("MCPServer %s still exists %s after delete_connector", tenantServerKey(target.namespace, organizationsPublicMCPServer), organizationsMusterSettle)
		}
	}
	return fmt.Sprintf("delete_connector removed %s from %s and %s, dry run first", organizationsPublicMCPServer, targets[0].namespace, targets[1].namespace), nil
}

// startFixture runs the fake pro, answering without a bearer, in a
// container on the kind network behind a Service of the platform namespace.
func (pub *organizationsPublic) startFixture() error {
	binary := pub.p.opts.MCPFixtureBinary
	if binary == "" {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		binary = self
	}
	what := "the public part's MCP server fixture"
	c, err := startFakeContainer(pub.p.cfg, binary, fakeContainerSpec{
		what: what, suffix: organizationsPublicMCPSuffix, command: proFakeCommand, binaryFlag: mcpFixtureBinaryFlag,
		healthPath: proFakeHealthPath, args: []string{"--anonymous"},
	})
	if err != nil {
		return err
	}
	pub.closers = append(pub.closers, c.close)
	healthURL := fmt.Sprintf("http://%s.%s.svc.cluster.local%s", organizationsPublicMCPService, platformNamespace, proFakeHealthPath)
	removeService, err := fakeServiceForPods(pub.p.cfg, organizationsPublicMCPService, what, c.podIP, fakeContainerPort, fakeServicePort, healthURL)
	if err != nil {
		return err
	}
	pub.closers = append(pub.closers, removeService)
	pub.fixture = &proFakeContainer{fakeContainer: c}
	return nil
}

// editorRefusedByRBAC: bob, an editor of agentlab-b, creates an agent in its
// public namespace as a dry run: 403. The twins: the same in agentlab-b's
// organization namespace as bob, and in the public namespace as its admin,
// admitted.
func (pub *organizationsPublic) editorRefusedByRBAC() (string, error) {
	p := pub.p
	_, b, _, nsB, _, publicB := pub.names()
	bob := p.members[1]
	gvr, err := gvrFor(fluxHelmReleaseResource)
	if err != nil {
		return "", err
	}
	bobClient, _, err := personClients(p.tokens[1])
	if err != nil {
		return "", err
	}
	adminClient, _, err := personClients(p.adminToken)
	if err != nil {
		return "", err
	}
	publicSource, err := organizationChartSource(publicB)
	if err != nil {
		return "", err
	}
	ownSource, err := organizationChartSource(nsB)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	dry := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	_, err = bobClient.Resource(gvr).Namespace(publicB).Create(ctx, organizationAgentRelease(publicB, organizationsTestCrossAgent, publicSource, organizationModel), dry)
	if err := forbiddenAs(fmt.Sprintf("%s's create of HelmRelease %s/%s (a dry run)", bob.Email, publicB, organizationsTestCrossAgent), err); err != nil {
		return "", err
	}
	if _, err := bobClient.Resource(gvr).Namespace(nsB).Create(ctx, organizationAgentRelease(nsB, organizationsTestCrossAgent, ownSource, organizationModel), dry); err != nil {
		return "", fmt.Errorf("the twin: %s's create of HelmRelease %s/%s, in %s's organization namespace (a dry run): %w", bob.Email, nsB, organizationsTestCrossAgent, b, err)
	}
	if _, err := adminClient.Resource(gvr).Namespace(publicB).Create(ctx, organizationAgentRelease(publicB, organizationsTestCrossAgent, publicSource, organizationModel), dry); err != nil {
		return "", fmt.Errorf("the twin: %s's create of HelmRelease %s/%s as an admin of %s (a dry run): %w", p.admin.Email, publicB, organizationsTestCrossAgent, b, err)
	}
	return fmt.Sprintf("%s (editor of %s) is refused 403 in %s; their create in %s and %s's (its admin) in %s are admitted (dry runs)", bob.Email, b, publicB, nsB, p.admin.Email, publicB), nil
}

// editorRefusedByTools: bob's create_agent with organization agentlab-b and
// public: true, a dry run, is refused and writes nothing; the twin, its
// admin's same call, is admitted.
func (pub *organizationsPublic) editorRefusedByTools() (string, error) {
	p := pub.p
	_, b, _, _, _, publicB := pub.names()
	bob := p.members[1]
	args := map[string]any{organizationArg: b, publicArg: true, nameKey: organizationsTestCrossAgent, modelConfigKey: organizationModel,
		toolsetKey: []string{presetNone}, modeArg: modeApply, dryRunArg: true}
	tool := agentManagerToolPrefix + "create_agent"
	bobSession, err := openMusterSession(p.cfg, p.tokens[1], organizationsPublicClient)
	if err != nil {
		return "", err
	}
	refused, err := bobSession.callToolEnvelope(tool, args)
	if err != nil {
		return "", err
	}
	if !refused.IsError {
		return "", fmt.Errorf("%s's create_agent %s with organization %s and public: true (a dry run) was answered: %s", bob.Email, organizationsTestCrossAgent, b, excerpt(envelopeText(refused), 300))
	}
	gvr, err := gvrFor(fluxHelmReleaseResource)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	if exists, err := objectExists(ctx, gvr, publicB, organizationsTestCrossAgent); err != nil || exists {
		return "", fmt.Errorf("HelmRelease %s/%s after %s's refused create_agent: exists %v (%v)", publicB, organizationsTestCrossAgent, bob.Email, exists, err)
	}
	adminSession, err := openMusterSession(p.cfg, p.adminToken, organizationsPublicClient)
	if err != nil {
		return "", err
	}
	twin, err := adminSession.callToolEnvelope(tool, args)
	if err != nil {
		return "", err
	}
	if twin.IsError {
		return "", fmt.Errorf("the twin: %s's create_agent %s with organization %s and public: true as its admin (a dry run) was refused: %s", p.admin.Email, organizationsTestCrossAgent, b, excerpt(envelopeText(twin), 300))
	}
	return fmt.Sprintf("%s's create_agent with organization %s and public: true refused (%s), no HelmRelease in %s; %s's (its admin) admitted (dry runs)",
		bob.Email, b, excerpt(envelopeText(refused), 200), publicB, p.admin.Email), nil
}

// listPublic is alice's list_agents with public: true and no organization.
func (pub *organizationsPublic) listPublic() (publicListing, error) {
	var l publicListing
	s, err := openMusterSession(pub.p.cfg, pub.p.tokens[0], organizationsPublicClient)
	if err != nil {
		return l, err
	}
	err = s.callServerJSON(agentManagerToolPrefix+"list_agents", map[string]any{publicArg: true}, &l)
	return l, err
}

// listsPublicAgent: alice, no member of agentlab-b, lists its public agent.
func (pub *organizationsPublic) listsPublicAgent() (string, error) {
	_, b, _, _, _, publicB := pub.names()
	alice := pub.p.members[0]
	l, err := pub.listPublic()
	if err != nil {
		return "", err
	}
	if problem := publicAgentProblem(l, publicB, organizationsPublicAgent, b); problem != "" {
		return "", fmt.Errorf("%s's list_agents with public: true: %s", alice.Email, problem)
	}
	return fmt.Sprintf("%s's list_agents with public: true names %s/%s with organization %s and public: true, and %s of %s under publicNamespaces", alice.Email, publicB, organizationsPublicAgent, b, publicB, b), nil
}

// emptyNotNamed: agentlab-a's public namespace, which alice may list and
// which holds no agent and no MCP server, is named nowhere in her listing;
// agentlab-b's is.
func (pub *organizationsPublic) emptyNotNamed() (string, error) {
	p := pub.p
	a, _, _, _, publicA, publicB := pub.names()
	alice := p.members[0]
	_, cs, err := personClients(p.tokens[0])
	if err != nil {
		return "", err
	}
	if allowed, err := selfAccess(cs, publicA, reviewVerbList, kagentAPIGroup, kagentAgents); err != nil {
		return "", err
	} else if !allowed {
		return "", fmt.Errorf("%s may not list agents in %s: a listing that leaves it out proves nothing", alice.Email, publicA)
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	for _, resource := range []string{agentResource, musterMCPServerResource} {
		gvr, err := gvrFor(resource)
		if err != nil {
			return "", err
		}
		items, err := listObjects(ctx, gvr, publicA, "")
		if err != nil {
			return "", err
		}
		if len(items) > 0 {
			return "", fmt.Errorf("the public namespace %s of %s holds %d %s, want it empty", publicA, a, len(items), resource)
		}
	}
	l, err := pub.listPublic()
	if err != nil {
		return "", err
	}
	switch {
	case namesNamespace(l, publicA):
		return "", fmt.Errorf("%s's list_agents with public: true names the empty %s: agents %v, publicNamespaces %v", alice.Email, publicA, l.Agents, l.PublicNamespaces)
	case !namesNamespace(l, publicB):
		return "", fmt.Errorf("the twin: %s's list_agents with public: true does not name %s, which holds an agent: publicNamespaces %v", alice.Email, publicB, l.PublicNamespaces)
	}
	return fmt.Sprintf("%s may list agents in %s, which holds no agent and no MCPServer: their list_agents with public: true names it nowhere and names %s", alice.Email, publicA, publicB), nil
}

// startsSession: alice's start_session of agentlab-b's public agent without
// public reads as for an organization that does not exist; with public: true
// it starts a Session she created, Ready, on the public agent.
func (pub *organizationsPublic) startsSession() (string, error) {
	p := pub.p
	_, b, _, _, _, publicB := pub.names()
	alice := p.members[0]
	s, err := openMusterSession(p.cfg, p.tokens[0], organizationsPublicClient)
	if err != nil {
		return "", err
	}
	tool := agentManagerToolPrefix + "start_session"
	missing, err := answeredAsMissing(s, tool, tool, map[string]any{organizationArg: b, nameKey: organizationsPublicAgent},
		map[string]any{organizationArg: organizationsTestMissing, nameKey: organizationsPublicAgent}, b, organizationsTestMissing)
	if err != nil {
		return "", fmt.Errorf("the twin: %s's %w", alice.Email, err)
	}
	if !strings.Contains(missing, codeNotFound+": ") {
		return "", fmt.Errorf("the twin: %s's start_session of %s without public was refused with %q, not agent-manager's %s", alice.Email, b, missing, codeNotFound)
	}
	env, err := s.callToolEnvelope(tool, map[string]any{organizationArg: b, publicArg: true, nameKey: organizationsPublicAgent, startSessionRequestIDArg: uuid.NewString()})
	if err != nil {
		return "", err
	}
	if env.IsError {
		return "", fmt.Errorf("%s's start_session of %s with organization %s and public: true was refused: %s", alice.Email, organizationsPublicAgent, b, excerpt(envelopeText(env), 400))
	}
	var started publicStarted
	if err := json.Unmarshal([]byte(envelopeText(env)), &started); err != nil || started.Session.ID == "" {
		return "", fmt.Errorf("start_session answered no session: %s", excerpt(envelopeText(env), 400))
	}
	p.sessions[0] = append(p.sessions[0], started.Session.ID)
	if started.Organization != b || !started.Public {
		return "", fmt.Errorf("start_session of %s answered organization %q and public %v, want %s and true", organizationsPublicAgent, started.Organization, started.Public, b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), kagentTurnTimeout)
	defer cancel()
	session, err := p.apis[0].getSession(ctx, started.Session.ID)
	if err != nil {
		return "", err
	}
	if session, err = p.apis[0].awaitSessionReady(ctx, session); err != nil {
		return "", err
	}
	if got := session.GetAgent().GetRef(); got.GetNamespace() != publicB || got.GetName() != organizationsPublicAgent {
		return "", fmt.Errorf("the Session %s runs %s/%s, want %s/%s", session.GetId(), got.GetNamespace(), got.GetName(), publicB, organizationsPublicAgent)
	}
	if session.GetCreator() != alice.Email {
		return "", fmt.Errorf("the Session %s was created by %q, want %s", session.GetId(), session.GetCreator(), alice.Email)
	}
	pub.session = session
	return fmt.Sprintf("%s's start_session without public reads as for an organization that does not exist (%s); with organization %s and public: true it answers public: true and Session %s on %s/%s, %s, created by %s",
		alice.Email, missing, b, session.GetId(), publicB, organizationsPublicAgent, sessionState(session), alice.Email), nil
}

// publicTurn: a turn of alice's Session on the public agent answers.
func (pub *organizationsPublic) publicTurn() (string, error) {
	_, _, _, _, _, publicB := pub.names()
	if skip, err := modelKeySkip(publicB); err != nil {
		return "", err
	} else if skip != "" {
		return "", skipCheck("%s", skip)
	}
	if pub.session == nil {
		return "", errors.New("no Session on the public agent")
	}
	ctx, cancel := context.WithTimeout(context.Background(), kagentTurnTimeout)
	defer cancel()
	t, err := pub.p.apis[0].turn(ctx, pub.session, userMessage(organizationsTestPrompt))
	if err != nil {
		return "", fmt.Errorf("A2A turn on %s/%s: %w", publicB, organizationsPublicAgent, err)
	}
	reply, err := t.completedText()
	if err != nil {
		return "", fmt.Errorf("A2A turn on %s/%s: %w", publicB, organizationsPublicAgent, err)
	}
	return fmt.Sprintf("%s's turn on %s/%s in Session %s answered: %s", pub.p.members[0].Email, publicB, organizationsPublicAgent, pub.session.GetId(), excerpt(reply, 120)), nil
}

// listsPublicServer: alice lists agentlab-b's public server and not the same
// server of its organization namespace; bob, its member, lists that one.
func (pub *organizationsPublic) listsPublicServer() (string, error) {
	p := pub.p
	_, _, _, nsB, _, publicB := pub.names()
	publicKey, privateKey := tenantServerKey(publicB, organizationsPublicMCPServer), tenantServerKey(nsB, organizationsPublicMCPServer)
	alice, bob := p.members[0], p.members[1]
	aliceSession, err := openMusterSession(p.cfg, p.tokens[0], organizationsPublicClient)
	if err != nil {
		return "", err
	}
	listed, l, err := waitMusterListingHas(aliceSession, publicKey)
	switch {
	case err != nil:
		return "", err
	case !listed:
		return "", fmt.Errorf("%s does not list %s within %s (servers %s)%s", alice.Email, publicKey, organizationsMusterSettle, l.servers, noticeOf(l))
	case l.servers[privateKey]:
		return "", fmt.Errorf("%s, no member of the organization of %s, lists %s (servers %s)", alice.Email, nsB, privateKey, l.servers)
	}
	bobSession, err := openMusterSession(p.cfg, p.tokens[1], organizationsPublicClient)
	if err != nil {
		return "", err
	}
	if listed, lb, err := waitMusterListingHas(bobSession, privateKey); err != nil {
		return "", err
	} else if !listed {
		return "", fmt.Errorf("the twin: %s does not list their own organization's %s within %s (servers %s)", bob.Email, privateKey, organizationsMusterSettle, lb.servers)
	}
	return fmt.Sprintf("%s lists %s and not %s; %s, its member, lists %s", alice.Email, publicKey, privateKey, bob.Email, privateKey), nil
}

// toolsetResolves: alice creates an agent in agentlab-a whose toolset names
// agentlab-b's public server; under that toolset, the header the agent's
// runtime sends, her catalogue holds the server's tool and its call reaches
// the fixture, under her subject at muster. The twin: the toolset naming the
// server of agentlab-b's organization namespace is refused for her and
// answered for bob.
func (pub *organizationsPublic) toolsetResolves() (string, error) {
	p := pub.p
	a, _, _, nsB, _, publicB := pub.names()
	alice, bob := p.members[0], p.members[1]
	selector := serverSelector(tenantServerKey(publicB, organizationsPublicMCPServer))
	s, err := openMusterSession(p.cfg, p.tokens[0], organizationsPublicClient)
	if err != nil {
		return "", err
	}
	env, err := s.callToolEnvelope(agentManagerToolPrefix+"create_agent", map[string]any{
		organizationArg: a, nameKey: organizationsPublicToolsAgent, modelConfigKey: organizationModel,
		toolsetKey: []string{selector}, modeArg: modeApply,
	})
	if err != nil {
		return "", err
	}
	if env.IsError {
		return "", fmt.Errorf("%s's create_agent %s in %s with toolset %s was refused: %s", alice.Email, organizationsPublicToolsAgent, a, selector, excerpt(envelopeText(env), 400))
	}
	var agent struct {
		Toolset []string `json:"toolset"`
	}
	if err := s.callServerJSON(agentManagerToolPrefix+"get_agent", map[string]any{organizationArg: a, nameKey: organizationsPublicToolsAgent}, &agent); err != nil {
		return "", err
	}
	if !slices.Equal(agent.Toolset, []string{selector}) {
		return "", fmt.Errorf("get_agent %s answers toolset %v, want [%s]", organizationsPublicToolsAgent, agent.Toolset, selector)
	}
	subject, err := tokenSubject(p.tokens[0])
	if err != nil {
		return "", err
	}
	tool := tenantToolName(publicB, organizationsPublicMCPServer, proToolListIssues)
	args := map[string]any{argBoard: proFakeBoard}
	since := time.Now()
	scoped, err := openMusterSession(p.cfg, p.tokens[0], organizationsPublicClient+"-toolset")
	if err != nil {
		return "", err
	}
	scoped.setHeader(toolsetHeader, strings.Join(agent.Toolset, ","))
	resolved, err := scoped.filterTools(nil)
	if err != nil {
		return "", err
	}
	if !slices.Contains(resolved.names(), tool) {
		return "", fmt.Errorf("under %s=%s %s's catalogue holds %v, not %s", toolsetHeader, selector, alice.Email, resolved.names(), tool)
	}
	before, err := pub.fixtureCalls()
	if err != nil {
		return "", err
	}
	if env, err = scoped.callToolEnvelope(tool, args); err != nil {
		return "", err
	}
	if env.IsError {
		return "", fmt.Errorf("%s's call of %s under %s=%s was refused: %s", alice.Email, tool, toolsetHeader, selector, excerpt(envelopeText(env), 300))
	}
	after, err := pub.fixtureCalls()
	if err != nil {
		return "", err
	}
	if after <= before {
		return "", fmt.Errorf("muster answered %s's call of %s, but the fixture recorded no %s call (%d before, %d after)", alice.Email, tool, proToolListIssues, before, after)
	}
	dispatched, err := waitMusterDispatches(alice.Email, subject, tool, since)
	if err != nil {
		return "", fmt.Errorf("%s's call of %s under %s=%s reached the fixture, but %w", alice.Email, tool, toolsetHeader, selector, err)
	}
	// The twin: the organization namespace's server, which alice may not list.
	privateSelector := serverSelector(tenantServerKey(nsB, organizationsPublicMCPServer))
	privateTool := tenantToolName(nsB, organizationsPublicMCPServer, proToolListIssues)
	scoped.setHeader(toolsetHeader, privateSelector)
	refused, err := scoped.callToolEnvelope(privateTool, args)
	if err != nil {
		return "", err
	}
	if !refused.IsError {
		return "", fmt.Errorf("%s's call of %s under %s=%s was answered: %s", alice.Email, privateTool, toolsetHeader, privateSelector, excerpt(envelopeText(refused), 300))
	}
	if again, err := pub.fixtureCalls(); err != nil {
		return "", err
	} else if again != after {
		return "", fmt.Errorf("the fixture recorded %d %s call(s) after %s's refused call of %s, %d before", again, proToolListIssues, alice.Email, privateTool, after)
	}
	bobScoped, err := openMusterSession(p.cfg, p.tokens[1], organizationsPublicClient+"-toolset")
	if err != nil {
		return "", err
	}
	bobScoped.setHeader(toolsetHeader, privateSelector)
	if twin, err := bobScoped.callToolEnvelope(privateTool, args); err != nil {
		return "", err
	} else if twin.IsError {
		return "", fmt.Errorf("the twin: %s's call of %s under %s=%s was refused: %s", bob.Email, privateTool, toolsetHeader, privateSelector, excerpt(envelopeText(twin), 300))
	}
	return fmt.Sprintf("get_agent %s/%s answers toolset [%s]; under it %s's catalogue holds %s, its call reached the fixture (%d %s call(s)) and muster logged %d dispatch(es) of it under %s's subject; under %s the call of %s is refused (%s) and answered for %s",
		a, organizationsPublicToolsAgent, selector, alice.Email, tool, after, proToolListIssues, dispatched, alice.Email, privateSelector, privateTool, excerpt(envelopeText(refused), 160), bob.Email), nil
}

// agentCallsPublicServer: a turn on alice's agent of agentlab-a calls the
// public server's tool: the fixture records the call, and muster records
// the turn's calls as alice.
func (pub *organizationsPublic) agentCallsPublicServer() (string, error) {
	p := pub.p
	a, _, nsA, _, _, publicB := pub.names()
	alice := p.members[0]
	if skip, err := modelKeySkip(nsA); err != nil {
		return "", err
	} else if skip != "" {
		return "", skipCheck("%s", skip)
	}
	boot, err := waitOrganizationAgentReady(nsA, organizationsPublicToolsAgent, organizationsTestReadyTimeout)
	if err != nil {
		return "", err
	}
	note("%s/%s Ready in %s", nsA, organizationsPublicToolsAgent, boot.Round(time.Second))
	subject, err := tokenSubject(p.tokens[0])
	if err != nil {
		return "", err
	}
	tool := tenantToolName(publicB, organizationsPublicMCPServer, proToolListIssues)
	ms, err := openMusterSession(p.cfg, p.tokens[0], organizationsPublicClient)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kagentTurnTimeout)
	defer cancel()
	// The Session is deleted after muster's log is judged, so that the
	// proof's own delete_session as alice stays out of the turn's window.
	sessions := &sessionSet{api: p.apis[0], manager: ms}
	defer sessions.removeAll()
	session, err := startSessionOf(ctx, ms, p.apis[0], sessions, a, &apiv1.ResourceReference{Namespace: nsA, Name: organizationsPublicToolsAgent}, uuid.NewString())
	if err != nil {
		return "", fmt.Errorf("%s's Session on %s/%s: %w", alice.Email, nsA, organizationsPublicToolsAgent, err)
	}
	if err := p.authorizationPrecheck(ctx, session.GetAgent().GetRef(), session.GetId()); err != nil {
		return "", err
	}
	before, err := pub.fixtureCalls()
	if err != nil {
		return "", err
	}
	since := turnWindowOpens(time.Now())
	time.Sleep(time.Until(since))
	t, err := p.apis[0].turn(ctx, session, userMessage(publicToolPrompt(tool)))
	if err != nil {
		return "", fmt.Errorf("%s's turn on %s/%s: %w", alice.Email, nsA, organizationsPublicToolsAgent, err)
	}
	reply, err := t.completedText()
	if err != nil {
		return "", fmt.Errorf("%s's turn on %s/%s: %w", alice.Email, nsA, organizationsPublicToolsAgent, err)
	}
	until := time.Now()
	after, err := pub.fixtureCalls()
	if err != nil {
		return "", err
	}
	if after <= before {
		return "", fmt.Errorf("the turn on %s/%s answered %q, but the fixture recorded no %s call (%d before, %d after)", nsA, organizationsPublicToolsAgent, excerpt(reply, 120), proToolListIssues, before, after)
	}
	accepted, calls, err := waitMusterWindow(alice.Email, subject, since, until)
	if err != nil {
		return "", fmt.Errorf("the turn on %s/%s called %s, but %w", nsA, organizationsPublicToolsAgent, tool, err)
	}
	return fmt.Sprintf("%s's turn on %s/%s (Session %s) called %s: the fixture recorded it (%d %s call(s) after, %d before); in the turn's window muster accepted %s's credential %d time(s) and logged %d tools/call under their subject; the agent answered %q",
		alice.Email, nsA, organizationsPublicToolsAgent, session.GetId(), tool, after, proToolListIssues, before, alice.Email, accepted, calls, excerpt(reply, 80)), nil
}

// fixtureCalls counts the fixture's list_issues calls so far.
func (pub *organizationsPublic) fixtureCalls() (int, error) {
	if pub.fixture == nil {
		return 0, errors.New("the MCP server fixture does not run")
	}
	calls, err := pub.fixture.calls()
	if err != nil {
		return 0, err
	}
	return listIssuesCalls(calls), nil
}

// tokenSubject is a Dex token's sub claim.
func tokenSubject(token string) (string, error) {
	claims, err := decodeJWTClaims(token)
	if err != nil {
		return "", err
	}
	subject, _ := claims[claimSubject].(string)
	if subject == "" {
		return "", errors.New("the token carries no sub claim")
	}
	return subject, nil
}

// logLineTime is the time of a muster log line's JSON record, after any pod
// prefix; false for a line without one.
func logLineTime(line string) (time.Time, bool) {
	start := strings.IndexByte(line, '{')
	if start < 0 {
		return time.Time{}, false
	}
	var rec struct {
		Time string `json:"time"`
	}
	if json.Unmarshal([]byte(line[start:]), &rec) != nil {
		return time.Time{}, false
	}
	stamp, err := time.Parse(time.RFC3339Nano, rec.Time)
	return stamp, err == nil
}

// turnWindowOpens is when the agent's turn's window in muster's log opens,
// after the proof's own calls to muster as the person (start_session) ended
// at setupDone: once their records are in the log, and once muster's stamps
// of them, up to musterClockLead ahead of this host's clock, lie before it.
// muster's records of the person in the window are then her agent's
// runtime's alone.
func turnWindowOpens(setupDone time.Time) time.Time {
	return setupDone.Add(max(organizationsTraceSettle, musterClockLead))
}

// musterWindow is musterAttribution over the log lines stamped from since to
// until, the agent's turn by this host's clock, with musterClockLead after
// until: the person's accepted credentials and their tools/call requests in
// a window that holds none of the calls the proof makes to muster as the
// person before (since from turnWindowOpens) or after what it judges.
func musterWindow(logs, email, subject string, since, until time.Time) (accepted, calls int) {
	var kept []string
	for _, line := range strings.Split(logs, "\n") {
		if stamp, ok := logLineTime(line); ok && stamp.After(until.Add(musterClockLead)) {
			continue
		}
		kept = append(kept, line)
	}
	accepted, calls, _ = musterAttribution(strings.Join(kept, "\n"), email, subject, since)
	return accepted, calls
}

// waitMusterDispatches reads muster's log until it carries a dispatch of the
// tool that muster ran under the person's subject from since on, bounded,
// and returns their number. The dispatch is the call's own record, found by
// its tool rather than by a window's upper bound, so muster's clock running
// ahead of this host's does not drop it, and the person's other calls just
// before since do not count.
func waitMusterDispatches(email, subject, tool string, since time.Time) (int, error) {
	var ran []string
	var readErr error
	waitFor(klausGatewayMusterAttempt, pollInterval, func() bool {
		logs, err := musterLogSince(since)
		if err != nil {
			readErr = err
			return false
		}
		readErr = nil
		ran = musterDispatchesIn(logs, since, subject, tool)
		return len(ran) > 0
	})
	switch {
	case readErr != nil:
		return 0, readErr
	case len(ran) == 0:
		return 0, fmt.Errorf("muster's log from %s carries no dispatch of %s that ran under %s's subject %.8s…", since.UTC().Format(time.RFC3339Nano), tool, email, subject)
	}
	return len(ran), nil
}

// waitMusterWindow reads muster's log until musterWindow counts a tools/call
// request under the subject and an accepted credential of the person,
// bounded; it returns both counts.
func waitMusterWindow(email, subject string, since, until time.Time) (accepted, calls int, err error) {
	var readErr error
	waitFor(klausGatewayMusterAttempt, pollInterval, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		logs, err := podLogs(ctx, platformNamespace, "deploy/"+componentMuster, componentMuster, klausGatewayLogSince)
		if err != nil {
			readErr = err
			return false
		}
		readErr = nil
		accepted, calls = musterWindow(logs, email, subject, since, until)
		return calls > 0 && accepted > 0
	})
	window := since.UTC().Format(time.RFC3339Nano) + " to " + until.Add(musterClockLead).UTC().Format(time.RFC3339Nano)
	switch {
	case readErr != nil:
		return 0, 0, fmt.Errorf("muster's log: %w", readErr)
	case calls == 0:
		return accepted, 0, fmt.Errorf("muster's log from %s carries no tools/call request under %s's subject %.8s…", window, email, subject)
	case accepted == 0:
		return 0, calls, fmt.Errorf("muster's log from %s carries no %s record for %s and no %s record for subject %.8s…: the calls rode neither the person's id_token nor an actor bound to them", window, musterTokenAcceptedLog, email, musterActorBearerAccepted, subject)
	}
	return accepted, calls, nil
}

// commitTarget reads where the part's public writes in mode commit go, once:
// agent-manager's organizations repository, which must be one of the lab's
// proof repositories (platform.workspaces.github.proofRepositories), the
// part's only repository to write in; its base branch and agentlab-b's
// content path. A lab without the organizations commit mode, or without the
// admin's grant, is a skip.
func (pub *organizationsPublic) commitTarget() (*publicCommit, error) {
	if pub.commit != nil {
		return pub.commit, nil
	}
	p := pub.p
	_, b, _, _, _, _ := pub.names()
	flags, err := agentManagerFlags()
	if err != nil {
		return nil, err
	}
	pre := credentialPrerequisites{agentManager: flags}
	if pre.agentManager[flagTokenExchange] != "" && pre.agentManager[flagOrgsRepository] != "" {
		pre.grant = githubGrantProblem(p.cfg, p.admin)
	}
	c := &publicCommit{repo: pre.agentManager[flagOrgsRepository], base: pre.orgsBranch(), content: path.Join(pre.orgsContentPrefix(), b)}
	proofRepos := p.cfg.Platform.Workspaces.GitHub.ProofRepositories
	switch {
	case pre.commitSkip() != "":
		c.skip = pre.commitSkip()
	case !isProofRepository(proofRepos, c.repo):
		c.skip = fmt.Sprintf("agent-manager's organizations repository %s is none of platform.workspaces.github.proofRepositories %v: the part writes agentlab-b's content path only in a proof repository", c.repo, proofRepos)
	}
	pub.commit = c
	return c, nil
}

// isProofRepository reports whether repo is one of the proof repositories,
// <owner>/<name>, whose names GitHub compares without case.
func isProofRepository(proofRepos []string, repo string) bool {
	return slices.ContainsFunc(proofRepos, func(r string) bool { return strings.EqualFold(r, repo) })
}

// publicCommitWrite is the admin's create_agent of agentlab-b's public agent
// in mode commit. A pull request it opened is closed when the caller's
// closing function runs, on every path: an open one would refuse the next
// run's write.
func (pub *organizationsPublic) publicCommitWrite() (*toolEnvelope, commitAnswer, func(), error) {
	p := pub.p
	_, b, _, _, _, _ := pub.names()
	var answer commitAnswer
	s, err := openMusterSession(p.cfg, p.adminToken, organizationsPublicClient+"-commit")
	if err != nil {
		return nil, answer, func() {}, err
	}
	env, err := s.callToolEnvelope(agentManagerToolPrefix+"create_agent", map[string]any{
		organizationArg: b, publicArg: true, nameKey: organizationsPublicCommitAgent, modelConfigKey: organizationModel,
		toolsetKey: []string{presetNone}, modeArg: modeCommit,
	})
	if err != nil {
		return nil, answer, func() {}, err
	}
	closePR := func() {}
	if !env.IsError && json.Unmarshal([]byte(envelopeText(env)), &answer) == nil && answer.Commit.Number != 0 {
		c := answer.Commit
		closePR = func() {
			if _, err := personGH("pr", "close", strconv.Itoa(c.Number), "--repo", c.Repository, "--delete-branch"); err != nil {
				note("cleanup: closing %s: %v", c.PullRequest, err)
			}
		}
	}
	return env, answer, closePR, nil
}

// commitRefusedWithoutKustomization: while agentlab-b's content path in the
// proof repository has no kustomization file, the admin's public write in
// mode commit is refused (conflict), as agent-manager refuses it, with
// nothing written; then the part adds the path's kustomization.yaml through a
// pull request it merges as the person, listing what the path holds and not
// public (contentKustomizationFile). A kustomization file the part wrote in an
// earlier run is removed first; one that it did not write is left as it is,
// and the refusal is a skip.
func (pub *organizationsPublic) commitRefusedWithoutKustomization() (string, error) {
	p := pub.p
	_, b, _, _, _, publicB := pub.names()
	c, err := pub.commitTarget()
	if err != nil {
		return "", err
	}
	if c.skip != "" {
		return "", skipCheck("%s", c.skip)
	}
	entries, err := repoDirectory(c.repo, c.base, c.content)
	if err != nil {
		return "", err
	}
	var removed string
	if existing := contentKustomization(repoEntryNames(entries)); existing != "" {
		file := path.Join(c.content, existing)
		raw, err := repoFile(c.repo, c.base, file)
		if err != nil {
			return "", err
		}
		if !isProofKustomization(raw) {
			c.kustomization = existing
			return "", skipCheck("%s@%s holds %s, which the part did not write: the refusal of a public write without a kustomization file cannot be proven there, and the landing is proven against that file", c.repo, c.base, file)
		}
		step("Removing %s from %s@%s, which an earlier run of the part wrote", file, c.repo, c.base)
		if removed, err = mergeRepoChange(c.repo, c.base, file, nil, "chore: remove agentlab-b's kustomization of agentlab organizations-test --part public"); err != nil {
			return "", err
		}
	}
	env, _, closePR, err := pub.publicCommitWrite()
	defer closePR()
	if err != nil {
		return "", err
	}
	refusal, err := refusedAs(env, codeConflict, contentNotKustomized)
	if err != nil {
		return "", fmt.Errorf("%s@%s has no kustomization file in %s, the content path of %s, and the public write in mode commit was not refused as agent-manager refuses it: %w", c.repo, c.base, c.content, b, err)
	}
	gvr, err := gvrFor(fluxHelmReleaseResource)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	if live, err := objectExists(ctx, gvr, publicB, organizationsPublicCommitAgent); err != nil || live {
		return "", fmt.Errorf("HelmRelease %s/%s after the refused write: live %v (%v)", publicB, organizationsPublicCommitAgent, live, err)
	}
	file := path.Join(c.content, kustomizationFiles[0])
	resources, err := contentResources(func(dir string) ([]repoEntry, error) {
		return repoDirectory(c.repo, c.base, path.Join(c.content, dir))
	})
	if err != nil {
		return "", fmt.Errorf("reading %s of %s@%s for its kustomization: %w", c.content, c.repo, c.base, err)
	}
	step("Adding %s to %s@%s through a pull request merged with this host's gh login: the path's YAML files, those of its plain subdirectories and its subdirectories with a kustomization file, not %s/", file, c.repo, c.base, publicSpaceValue)
	added, err := mergeRepoChange(c.repo, c.base, file, contentKustomizationFile(resources), "chore: add agentlab-b's kustomization for agentlab organizations-test --part public")
	if err != nil {
		return "", err
	}
	c.kustomization = kustomizationFiles[0]
	detail := fmt.Sprintf("without a kustomization file in %s of %s@%s, %s's create_agent %s with public: true in mode commit is refused (%s), no pull request, nothing live; then the merged %s added %s (%d resource(s), not %s)",
		c.content, c.repo, c.base, p.admin.Email, organizationsPublicCommitAgent, excerpt(refusal, 160), added, file, len(resources), publicSpaceValue)
	if removed != "" {
		detail = fmt.Sprintf("an earlier run's %s removed by %s; %s", file, removed, detail)
	}
	return detail, nil
}

// commitLandsInPublicPath: with agentlab-b's content path's kustomization file
// in the proof repository, the admin's create_agent with public: true in mode
// commit opens a pull request whose files are all under the public path, and
// that kustomization file on its branch does not list public; nothing is
// live, and the pull request is closed. agent-manager reads the content path
// from GitHub, so a refusal for a missing kustomization file right after the
// merge is tried again for a while.
func (pub *organizationsPublic) commitLandsInPublicPath() (string, error) {
	p := pub.p
	_, _, _, _, _, publicB := pub.names()
	cmt, err := pub.commitTarget()
	if err != nil {
		return "", err
	}
	switch {
	case cmt.skip != "":
		return "", skipCheck("%s", cmt.skip)
	case cmt.kustomization == "":
		return "", errors.New("agentlab-b's content path has no kustomization file to prove the landing against: the check before it did not add one")
	}
	content, kustomization := cmt.content, cmt.kustomization
	public := path.Join(content, publicSpaceValue)
	var env *toolEnvelope
	var answer commitAnswer
	var writeErr error
	// The pull request of the write judged is closed once the verdict is read.
	closeJudged := func() {}
	defer func() { closeJudged() }()
	waitFor(commitKustomizedAttempts, pollInterval, func() bool {
		env, answer, closeJudged, writeErr = pub.publicCommitWrite()
		return writeErr != nil || !env.IsError || !strings.Contains(envelopeText(env), contentNotKustomized)
	})
	if writeErr != nil {
		return "", writeErr
	}
	if env.IsError {
		return "", fmt.Errorf("%s's create_agent %s with public: true in mode commit was refused: %s", p.admin.Email, organizationsPublicCommitAgent, excerpt(envelopeText(env), 400))
	}
	if answer.Commit.Number == 0 {
		return "", fmt.Errorf("create_agent in mode commit answered no pull request: %s", excerpt(envelopeText(env), 400))
	}
	c := answer.Commit
	files, err := personGH("api", "--paginate", fmt.Sprintf("repos/%s/pulls/%d/files", c.Repository, c.Number), "--jq", ".[].filename")
	if err != nil {
		return "", err
	}
	changed := strings.Fields(files)
	if len(changed) == 0 {
		return "", fmt.Errorf("pull request %s changes no file", c.PullRequest)
	}
	if outside := outsidePath(changed, public); len(outside) > 0 {
		return "", fmt.Errorf("pull request %s of a public write changes %v outside the public path %s", c.PullRequest, outside, public)
	}
	raw, err := repoFile(c.Repository, c.Branch, path.Join(content, kustomization))
	if err != nil {
		return "", err
	}
	lists, err := kustomizationListsPublic(raw)
	if err != nil {
		return "", err
	}
	if lists {
		return "", fmt.Errorf("%s/%s on the branch %s of %s lists %s", content, kustomization, c.Branch, c.PullRequest, publicSpaceValue)
	}
	gvr, err := gvrFor(fluxHelmReleaseResource)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	if live, err := objectExists(ctx, gvr, publicB, organizationsPublicCommitAgent); err != nil || live {
		return "", fmt.Errorf("HelmRelease %s/%s after the write in mode commit: live %v (%v)", publicB, organizationsPublicCommitAgent, live, err)
	}
	return fmt.Sprintf("%s's create_agent %s with public: true in mode commit opened %s on %s: its %d file(s) all under %s; %s/%s on its branch does not list %s; nothing live; the pull request closed",
		p.admin.Email, organizationsPublicCommitAgent, c.PullRequest, c.Repository, len(changed), public, content, kustomization, publicSpaceValue), nil
}

// agentManagerFlags are the agent-manager Deployment's flags.
func agentManagerFlags() (map[string]string, error) {
	k, err := labKube()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	d, err := k.clientset.AppsV1().Deployments(platformNamespace).Get(ctx, agentManagerMCPServer, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading Deployment %s/%s: %w", platformNamespace, agentManagerMCPServer, err)
	}
	args, err := containerArgs(d.Spec.Template.Spec.Containers, agentManagerMCPServer)
	if err != nil {
		return nil, fmt.Errorf("reading the flags of Deployment %s/%s: %w", platformNamespace, agentManagerMCPServer, err)
	}
	return containerFlags(args), nil
}

// repoDirectory reads the entries of a repository's directory at ref with
// the person's gh login; none when the directory does not exist.
func repoDirectory(repo, ref, dir string) ([]repoEntry, error) {
	out, err := personGH("api", "repos/"+repo+"/contents/"+dir+"?ref="+url.QueryEscape(ref), "--jq", `.[] | "\(.type) \(.name)"`)
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return nil, nil
		}
		return nil, err
	}
	return parseRepoEntries(out), nil
}

// mergeRepoChange writes file (content), or deletes it (nil), on base of
// repo through a pull request that the person opens and merges with their gh
// login, as the credentials part merges its own, also where the base
// requires a merge queue; it returns the pull request's URL once it is
// merged. A branch or pull request left by a failed step is removed.
func mergeRepoChange(repo, base, file string, content []byte, title string) (string, error) {
	branch := "agentlab/organizations-public-" + randomSuffix()
	sha, err := personGH("api", "repos/"+repo+"/git/ref/heads/"+base, "--jq", ".object.sha")
	if err != nil {
		return "", err
	}
	if _, err := personGH("api", "-X", "POST", "repos/"+repo+"/git/refs", "-f", "ref=refs/heads/"+branch, "-f", "sha="+sha); err != nil {
		return "", err
	}
	merged := false
	pullRequest := ""
	defer func() {
		switch {
		case merged:
		case pullRequest != "":
			if _, err := personGH("pr", "close", pullRequest, "--repo", repo, "--delete-branch"); err != nil {
				note("cleanup: closing %s: %v", pullRequest, err)
			}
		default:
			if _, err := personGH("api", "-X", "DELETE", "repos/"+repo+"/git/refs/heads/"+branch); err != nil {
				note("cleanup: the branch %s of %s: %v", branch, repo, err)
			}
		}
	}()
	contents := "repos/" + repo + "/contents/" + file
	if content != nil {
		_, err = personGH("api", "-X", "PUT", contents, "-f", "message="+title, "-f", "content="+base64.StdEncoding.EncodeToString(content), "-f", "branch="+branch)
	} else {
		var blob string
		if blob, err = personGH("api", contents+"?ref="+url.QueryEscape(branch), "--jq", ".sha"); err == nil {
			_, err = personGH("api", "-X", "DELETE", contents, "-f", "message="+title, "-f", "sha="+blob, "-f", "branch="+branch)
		}
	}
	if err != nil {
		return "", err
	}
	if pullRequest, err = personGH("pr", "create", "--repo", repo, "--base", base, "--head", branch, "--title", title,
		"--body", "Test setup of `agentlab organizations-test --part public`: "+file+"."); err != nil {
		return "", err
	}
	// mergeAsPerson merges without --delete-branch: the part deletes the
	// branch itself once the pull request is merged.
	if err := mergeAsPerson(repo, pullRequest); err != nil {
		return "", err
	}
	merged = true
	// A repository that deletes head branches on merge has removed it already.
	if _, err := personGH("api", "-X", "DELETE", "repos/"+repo+"/git/refs/heads/"+branch); err != nil && !strings.Contains(err.Error(), "Reference does not exist") {
		note("cleanup: the branch %s of %s: %v", branch, repo, err)
	}
	return pullRequest, nil
}

// mergeAsPerson squash-merges the pull request (its URL or number) of repo
// with the person's gh login and returns once it reads MERGED. It passes no
// --delete-branch: where the base requires a merge queue, gh refuses that
// flag, and its merge only queues the pull request (waitPullRequestMerged).
func mergeAsPerson(repo, pullRequest string) error {
	if _, err := personGH("pr", "merge", pullRequest, "--repo", repo, "--squash"); err != nil {
		return err
	}
	return waitPullRequestMerged(repo, pullRequest)
}

// waitPullRequestMerged waits until the pull request reads MERGED, bounded
// by proofMergeWait: at once after a direct merge, and once the queue has
// merged it where the base requires a merge queue. One that reads CLOSED
// fails at once.
func waitPullRequestMerged(repo, pullRequest string) error {
	var state string
	var readErr error
	waitFor(int(proofMergeWait/proofMergePoll), proofMergePoll, func() bool {
		state, readErr = personGH("pr", "view", pullRequest, "--repo", repo, "--json", "state", "--jq", ".state")
		return readErr == nil && (state == prStateMerged || state == prStateClosed)
	})
	switch {
	case readErr != nil:
		return fmt.Errorf("the state of %s after its merge: %w", pullRequest, readErr)
	case state == prStateClosed:
		return fmt.Errorf("%s was closed without a merge", pullRequest)
	case state != prStateMerged:
		return fmt.Errorf("%s still reads %s %s after its merge: a merge queue merges it only once its checks pass, and removes it from the queue, open, when they fail (its timeline says why)", pullRequest, state, proofMergeWait)
	}
	return nil
}

// repoFile reads a repository's file at ref with the person's gh login.
func repoFile(repo, ref, file string) ([]byte, error) {
	out, err := personGH("api", "repos/"+repo+"/contents/"+file+"?ref="+url.QueryEscape(ref), "--jq", ".content")
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(strings.ReplaceAll(out, "\n", ""))
}

// slackStart: alice's roster in Slack lists agentlab-b's public agent as
// "<organization> · Public", and her pick of it from the roster starts a
// conversation that answers in a Session she created on that agent.
func (pub *organizationsPublic) slackStart() (string, error) {
	p := pub.p
	_, b, _, _, _, publicB := pub.names()
	alice := p.members[0]
	if skip := publicSlackSkip(p.opts.SkipSlack, p.cfg.KlausGatewayEnabled(), p.opts.GatewayImage, p.opts.GatewayBinary); skip != "" {
		return "", skipCheck("%s", skip)
	}
	if skip, err := modelKeySkip(publicB); err != nil {
		return "", err
	} else if skip != "" {
		return "", skipCheck("%s", skip)
	}
	ref := publicB + "/" + organizationsPublicAgent
	slack := &organizationsSlack{cfg: p.cfg, opts: KlausGatewayTestOptions{GatewayImage: p.opts.GatewayImage, GatewayBinary: p.opts.GatewayBinary},
		names: p.names, namespaces: p.namespaces, users: p.members, admin: p.adminAPI}
	g, err := slack.start(ref)
	if err != nil {
		return "", err
	}
	defer g.close()
	roster, err := g.p.roster(g.slackUsers[0])
	if err != nil {
		return "", err
	}
	rows := rosterRows(roster)
	text, ok := rows[ref]
	if !ok {
		return "", fmt.Errorf("%s's roster has no row of %s (%s) — the gateway (%s) needs klaus-gateway %s or later", alice.Email, ref, strings.Join(slices.Sorted(maps.Keys(rows)), ", "), g.gw.describe(), OrganizationPublicGatewayFloor)
	}
	if problem := publicRowProblem(text, b); problem != "" {
		return "", fmt.Errorf("%s's roster: %s", alice.Email, problem)
	}
	thread := &slackThread{ts: roster.ThreadTS, user: g.slackUsers[0]}
	turn, err := g.p.firstTurnBy(func(t *slackThread, text string) (*slackTurn, error) {
		return g.p.pickStarted(t, roster, ref, text)
	}, thread, klausGatewayWordPrompt)
	if err != nil {
		return "", err
	}
	if err := assertSlackTurnSaid(turn, klausGatewayWord); err != nil {
		return "", err
	}
	session, err := g.p.boundSession(g.apis[0], thread)
	if err != nil {
		return "", err
	}
	p.sessions[0] = append(p.sessions[0], session.GetId())
	if got := session.GetAgent().GetRef(); got.GetNamespace() != publicB || got.GetName() != organizationsPublicAgent || session.GetCreator() != alice.Email {
		return "", fmt.Errorf("the thread is bound to Session %s of %s/%s created by %q, want %s created by %s", session.GetId(), got.GetNamespace(), got.GetName(), session.GetCreator(), ref, alice.Email)
	}
	first, _, _ := strings.Cut(text, "\n")
	return fmt.Sprintf("%s's roster row %q; their pick of %s answered %q in Session %s, created by them", alice.Email, first, ref, excerpt(turn.answer, 60), session.GetId()), nil
}
