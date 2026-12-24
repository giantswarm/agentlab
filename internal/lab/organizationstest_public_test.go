package lab

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	sigsyaml "sigs.k8s.io/yaml"
)

// The public part stands on agent-platform-operator 0.7 and agent-manager
// 4.2.0-rc.3: a release before either is refused, naming it, the chart that
// runs the operator's line and the overlay that admits the agent-manager
// candidate; the floors themselves, later releases and builds whose tag
// cannot tell pass.
func TestPublicFloorProblem(t *testing.T) {
	const (
		operator = "gsoci.azurecr.io/giantswarm/agent-platform-operator:"
		manager  = "gsoci.azurecr.io/giantswarm/agent-manager:"
	)
	for name, tc := range map[string]struct {
		operator, manager string
		named, notNamed   []string
	}{
		"the floors":                     {operator: operator + "0.7.0-rc.1", manager: manager + "4.2.0-rc.3"},
		"later releases and a dev build": {operator: operator + "0.7.1", manager: manager + "4.2.0-r1a2b3c4dt20261201120000h1234567"},
		"the operator's 0.6 line": {operator: operator + "0.6.4", manager: manager + "4.2.0-rc.6",
			named: []string{operator + "0.6.4", "before " + OrganizationPublicOperatorFloor, organizationPublicChart}, notNamed: []string{manager + "4.2.0-rc.6"}},
		"agent-manager's stable 4.1": {operator: operator + "0.7.0", manager: manager + "4.1.6",
			named: []string{manager + "4.1.6", "before " + OrganizationPublicManagerFloor, "components.agent-manager.versionRange"}, notNamed: []string{operator + "0.7.0"}},
	} {
		problem := publicFloorProblem(map[string]string{agentPlatformOperator: tc.operator, agentManagerMCPServer: tc.manager})
		if len(tc.named) == 0 {
			if problem != "" {
				t.Errorf("%s: refused:\n%s", name, problem)
			}
			continue
		}
		for _, want := range tc.named {
			if !strings.Contains(problem, want) {
				t.Errorf("%s: the problem does not name %q:\n%s", name, want, problem)
			}
		}
		for _, never := range tc.notNamed {
			if strings.Contains(problem, never) {
				t.Errorf("%s: the problem names %q, which is from its floor:\n%s", name, never, problem)
			}
		}
	}
}

// An organization's two namespaces, as agent-platform-operator 0.7 keeps
// them: both reported and distinct, both labelled with its name and UID,
// and only the public one with the space label.
func TestPublicNamespacesProblem(t *testing.T) {
	const (
		org, uid  = "agentlab-b", "7d1f"
		namespace = "agents-agentlab-b"
		public    = "public-agents-agentlab-b"
	)
	own := func(extra ...string) map[string]string {
		l := map[string]string{organizationLabel: org, organizationUIDLabel: uid}
		for i := 0; i+1 < len(extra); i += 2 {
			l[extra[i]] = extra[i+1]
		}
		return l
	}
	for name, tc := range map[string]struct {
		namespace, public             string
		namespaceLabels, publicLabels map[string]string
		want                          string
	}{
		"both kept":                   {namespace, public, own(), own(publicSpaceLabel, publicSpaceValue), ""},
		"no public namespace":         {namespace, "", own(), nil, "no public namespace"},
		"one namespace for both":      {namespace, namespace, own(), own(), "one namespace"},
		"the public one unlabelled":   {namespace, public, own(), own(), publicSpaceLabel + `=""`},
		"the organization's labelled": {namespace, public, own(publicSpaceLabel, publicSpaceValue), own(publicSpaceLabel, publicSpaceValue), "want none"},
		"another organization's public namespace": {namespace, public, own(),
			map[string]string{organizationLabel: organizationsTestA, organizationUIDLabel: uid, publicSpaceLabel: publicSpaceValue}, strconv.Quote(organizationsTestA)},
		"an earlier organization's UID": {namespace, public, own(),
			map[string]string{organizationLabel: org, organizationUIDLabel: "0001", publicSpaceLabel: publicSpaceValue}, "the organization's UID"},
	} {
		got := publicNamespacesProblem(org, uid, tc.namespace, tc.public, tc.namespaceLabels, tc.publicLabels)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want a problem naming %q", name, got, tc.want)
		}
	}
}

// The operator's everyone binding gives agent-platform:platform-user to the
// installation's everyone, at least one subject.
func TestEveryoneBindingProblem(t *testing.T) {
	binding := func(kind, role string, subjects ...rbacv1.Subject) *rbacv1.RoleBinding {
		return &rbacv1.RoleBinding{RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: role}, Subjects: subjects}
	}
	// The chart's default everyone (tenants.platform.users).
	const everyoneGroup = "system:authenticated"
	everyone := rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: rbacv1.GroupKind, Name: everyoneGroup}
	for name, tc := range map[string]struct {
		binding *rbacv1.RoleBinding
		want    string
	}{
		"the operator's":      {binding(clusterRoleKind, platformUserRole, everyone), ""},
		"no binding":          {nil, "no RoleBinding " + everyoneBinding},
		"another role":        {binding(clusterRoleKind, organizationUserRole, everyone), "want ClusterRole " + platformUserRole},
		"nobody bound":        {binding(clusterRoleKind, platformUserRole), "binds nobody"},
		"a Role of that name": {binding("Role", platformUserRole, everyone), "want ClusterRole"},
	} {
		got := everyoneBindingProblem(tc.binding)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want a problem naming %q", name, got, tc.want)
		}
	}
}

// list_agents with public: true lists a public agent with its organization
// and public: true, and names its namespace under publicNamespaces; a
// namespace is named by an agent of it or by that entry.
func TestPublicListing(t *testing.T) {
	const (
		org, public, agent = "agentlab-b", "public-agents-agentlab-b", "triage"
		empty              = "public-agents-agentlab-a"
	)
	listed := publicListing{
		Agents:           []publicListedAgent{{Name: agent, Namespace: public, Organization: org, Public: true}},
		PublicNamespaces: []publicListedNamespace{{Namespace: public, Organization: org}},
	}
	for name, tc := range map[string]struct {
		listing publicListing
		want    string
	}{
		"listed":     {listed, ""},
		"not listed": {publicListing{PublicNamespaces: listed.PublicNamespaces}, "no agent " + public + "/" + agent},
		"without public": {publicListing{Agents: []publicListedAgent{{Name: agent, Namespace: public, Organization: org}}, PublicNamespaces: listed.PublicNamespaces},
			"public false"},
		"of another organization": {publicListing{Agents: []publicListedAgent{{Name: agent, Namespace: public, Organization: organizationsTestA, Public: true}}, PublicNamespaces: listed.PublicNamespaces},
			"organization " + strconv.Quote(organizationsTestA)},
		"its namespace not named": {publicListing{Agents: listed.Agents}, "publicNamespaces"},
	} {
		got := publicAgentProblem(tc.listing, public, agent, org)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want a problem naming %q", name, got, tc.want)
		}
	}
	if !namesNamespace(publicListing{Agents: listed.Agents}, public) || !namesNamespace(publicListing{PublicNamespaces: listed.PublicNamespaces}, public) {
		t.Error("a namespace named by an agent of it, or under publicNamespaces, does not read as named")
	}
	if namesNamespace(listed, empty) {
		t.Errorf("%s, named nowhere in %+v, reads as named", empty, listed)
	}
}

// klaus-gateway names a public agent's tenant as its organization followed
// by Public; the organization's own agent of that name, or a tenant worded
// by namespace, is not a public row.
func TestPublicRowProblem(t *testing.T) {
	for row, wantProblem := range map[string]bool{
		"*agentlab-organizations-public* · agentlab-b · Public · default\nAn agent":     false,
		"*agentlab-organizations-public* · agentlab-b · Public":                         false,
		"*agentlab-organizations-public* · agentlab-b":                                  true,
		"*agentlab-organizations-public* · agentlab-b · default":                        true,
		"*agentlab-organizations-public* · agentlab-a · Public":                         true,
		"*agentlab-organizations-public* · namespace public-agents-agentlab-b · Public": true,
	} {
		if got := publicRowProblem(row, "agentlab-b"); (got != "") != wantProblem {
			t.Errorf("%q: problem %q, want one %v", row, got, wantProblem)
		}
	}
}

// A public write's pull request changes files under the public path only:
// the content path's own files, and a sibling directory whose name starts
// like the public path's, are outside it.
func TestOutsidePath(t *testing.T) {
	const public = "agent-platform/organizations/agentlab-b/public"
	files := []string{
		public + "/agent-manager/helmrelease-triage.yaml",
		public + "/kustomization.yaml",
		"agent-platform/organizations/agentlab-b/kustomization.yaml",
		"agent-platform/organizations/agentlab-b/public-old/helmrelease.yaml",
	}
	got := outsidePath(files, public+"/")
	want := files[2:]
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("outside %s: %v, want %v", public, got, want)
	}
}

// The content path's kustomization takes in the public path when an entry
// of its resources, bases or components is the public path or a path under
// it, in any spelling; another entry that starts like it does not.
func TestKustomizationListsPublic(t *testing.T) {
	for name, tc := range map[string]struct {
		file string
		want bool
	}{
		"not listed":          {"resources:\n  - agent-manager\n  - modelconfig-anthropic.yaml\n", false},
		"no resources":        {"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n", false},
		"a lookalike":         {"resources:\n  - public-old\n  - publication.yaml\n", false},
		"listed":              {"resources:\n  - agent-manager\n  - public\n", true},
		"listed with ./":      {"resources:\n  - ./public/\n", true},
		"as a component":      {"components:\n  - public\n", true},
		"as a base":           {"bases:\n  - public\n", true},
		"a path under public": {"resources:\n  - ./public/agent-manager\n", true},
	} {
		got, err := kustomizationListsPublic([]byte(tc.file))
		if err != nil || got != tc.want {
			t.Errorf("%s: lists public %v (%v), want %v", name, got, err, tc.want)
		}
	}
	if _, err := kustomizationListsPublic([]byte("resources: [")); err == nil {
		t.Error("an unreadable kustomization reads as not listing public")
	}
}

// The Slack check runs where the lab runs klaus-gateway or the run names
// one, and never with --skip-slack; each skip says why.
func TestPublicSlackSkip(t *testing.T) {
	for name, tc := range map[string]struct {
		skipSlack, klausGateway bool
		image, binary           string
		want                    string
	}{
		"the lab's klaus-gateway":         {klausGateway: true},
		"a named image":                   {image: "gsoci.azurecr.io/giantswarm/klaus-gateway:4.21.0"},
		"a local binary":                  {binary: "/tmp/klaus-gateway"},
		"no klaus-gateway":                {want: "platform.klausGateway off"},
		"--skip-slack with klaus-gateway": {skipSlack: true, klausGateway: true, want: "--skip-slack"},
	} {
		got := publicSlackSkip(tc.skipSlack, tc.klausGateway, tc.image, tc.binary)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: skip %q, want %q", name, got, tc.want)
		}
	}
}

// The agent's turn is judged in its own window: the records of the proof's
// own calls as the person before it (start_session) and well after it
// (delete_session) do not count, nor another person's calls in it. muster's
// clock, the kind VM's, may run a few seconds ahead of this host's: the
// records of a short turn stamped two seconds after its end by the host's
// clock count, and the proof's start_session stamped eight seconds ahead
// does not.
func TestMusterWindow(t *testing.T) {
	const (
		alice   = "alice@lab.local"
		subject = "CiRhbGljZS1zdWJqZWN0LTEyMw"
	)
	since := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	accepted := func(stamp string) string {
		return `{"time":"` + stamp + `","level":"INFO","msg":"security_audit","audit":{"event_type":"` + musterTokenAcceptedLog + `","details":{"email":"` + alice + `"}}}`
	}
	actor := func(stamp, who string) string {
		return `{"time":"` + stamp + `","level":"INFO","msg":"[AUDIT] ` + musterActorBearerAccepted + ` subject=` + who + `... target=muster","subsystem":"AUDIT"}`
	}
	call := func(stamp, who string) string {
		return `{"time":"` + stamp + `","level":"INFO","msg":"tools/call request","subsystem":"MCP-Protocol","subject":"` + who + `...","tool":"call_tool"}`
	}
	// The proof's start_session before a turn of a minute, and its
	// delete_session half a minute after it.
	lifecycle := []string{
		accepted("2026-12-02T09:59:58Z"), call("2026-12-02T09:59:59Z", subject[:8]),
		accepted("2026-12-02T10:01:30Z"), call("2026-12-02T10:01:31Z", subject[:8]),
	}
	for name, tc := range map[string]struct {
		lines                   []string
		turn                    time.Duration
		wantAccepted, wantCalls int
	}{
		"the proof's own calls only": {lifecycle, time.Minute, 0, 0},
		"another person's call in the window": {append(slices.Clone(lifecycle),
			actor("2026-12-02T10:00:10Z", "Cg9ib2It"), call("2026-12-02T10:00:11Z", "Cg9ib2It")), time.Minute, 0, 0},
		"the runtime's call as the person": {append(slices.Clone(lifecycle),
			actor("2026-12-02T10:00:10Z", subject[:8]), call("2026-12-02T10:00:11Z", subject[:8])), time.Minute, 1, 1},
		"a short turn, muster's clock two seconds ahead": {append(slices.Clone(lifecycle),
			actor("2026-12-02T10:00:02.2Z", subject[:8]), call("2026-12-02T10:00:02.3Z", subject[:8])), 400 * time.Millisecond, 1, 1},
	} {
		gotAccepted, gotCalls := musterWindow(strings.Join(tc.lines, "\n"), alice, subject, since, since.Add(tc.turn))
		if gotAccepted != tc.wantAccepted || gotCalls != tc.wantCalls {
			t.Errorf("%s: accepted %d, calls %d; want %d and %d", name, gotAccepted, gotCalls, tc.wantAccepted, tc.wantCalls)
		}
	}
	// The proof's start_session ends at setup by this host's clock, and
	// muster's clock runs eight seconds ahead: the window opens after its
	// records, which do not count for a short turn that made no call as the
	// person.
	setup := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)
	opens := turnWindowOpens(setup)
	ahead := strings.Join([]string{accepted("2026-12-02T11:00:08Z"), call("2026-12-02T11:00:08.5Z", subject[:8])}, "\n")
	if gotAccepted, gotCalls := musterWindow(ahead, alice, subject, opens, opens.Add(2*time.Second)); gotAccepted != 0 || gotCalls != 0 {
		t.Errorf("the proof's start_session stamped eight seconds ahead: accepted %d, calls %d in the window from %s; want none", gotAccepted, gotCalls, opens.Format(time.RFC3339))
	}
}

// muster serves the fixture to an organization's namespaces only with its
// host in outbound.privateHosts; the problem names the host and the fix.
func TestMusterTenancyPrivateHostProblem(t *testing.T) {
	listed, err := parseMusterConfig("outbound:\n  privateHosts:\n    - " + publicMCPHost + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if problem := listed.privateHostProblem(publicMCPHost); problem != "" {
		t.Errorf("a listed host: %s", problem)
	}
	for name, file := range map[string]string{
		"no outbound":  "aggregator: {}\n",
		"another host": "outbound:\n  privateHosts:\n    - mcp.internal.example.com\n",
	} {
		tenancy, err := parseMusterConfig(file)
		if err != nil {
			t.Fatal(err)
		}
		problem := tenancy.privateHostProblem(publicMCPHost)
		for _, want := range []string{publicMCPHost, "HACKS.md U53", "`agentlab platform`"} {
			if !strings.Contains(problem, want) {
				t.Errorf("%s: the problem does not name %q: %q", name, want, problem)
			}
		}
	}
}

// The kustomization.yaml the part writes into a content path without one,
// from GitHub's listings of the path and its subdirectories, takes in what
// Flux's generated one did: every YAML file of the path and of its plain
// subdirectories at any depth (models/modelconfig-local.yaml), and a
// subdirectory as a whole only where it holds a kustomization file, since
// Kustomize refuses a resource directory without one; sorted, never the
// public path, a kustomization file, a hidden entry or another file; marked
// as the part's own; and a kustomization that does not list public. A
// directory that cannot be read fails the walk instead of shortening it.
func TestContentKustomizationFile(t *testing.T) {
	const (
		// agents is the directory of agent-manager's files, which holds a
		// kustomization; kind is the kustomization's.
		agents, kind = "agent-manager", "Kustomization"
	)
	listings := map[string]string{
		"": "file modelconfig-anthropic.yaml\ndir public\ndir " + agents + "\ndir models\ndir .flux\nfile .gitkeep\nfile README.md\n" +
			"file tenant-credential-anthropic-secret.enc.yaml\nfile " + kind + "\n\nnot-a-line\n",
		agents:         "file kustomization.yaml\nfile helmrelease-triage.yaml\n",
		"models":       "file modelconfig-local.yaml\nfile notes.txt\ndir local\n",
		"models/local": "file secret.enc.yml\n",
	}
	// The public path and a hidden directory have no listing: the walk fails
	// if it enters them.
	list := func(dir string) ([]repoEntry, error) {
		out, ok := listings[dir]
		if !ok {
			return nil, errors.New("no listing of " + dir)
		}
		return parseRepoEntries(out), nil
	}
	resources, err := contentResources(list)
	if err != nil {
		t.Fatalf("the walk: %v", err)
	}
	file := contentKustomizationFile(resources)
	var k struct {
		Kind      string   `json:"kind"`
		Resources []string `json:"resources"`
	}
	if err := sigsyaml.Unmarshal(file, &k); err != nil {
		t.Fatalf("the file is no YAML: %v\n%s", err, file)
	}
	want := []string{agents, "modelconfig-anthropic.yaml", "models/local/secret.enc.yml", "models/modelconfig-local.yaml", "tenant-credential-anthropic-secret.enc.yaml"}
	if k.Kind != kind || !slices.Equal(k.Resources, want) {
		t.Errorf("kind %q, resources %v; want %s and %v:\n%s", k.Kind, k.Resources, kind, want, file)
	}
	delete(listings, "models/local")
	if _, err := contentResources(list); err == nil {
		t.Error("a subdirectory that cannot be read leaves the walk without an error")
	}
	if lists, err := kustomizationListsPublic(file); err != nil || lists {
		t.Errorf("the part's kustomization lists public %v (%v):\n%s", lists, err, file)
	}
	if !isProofKustomization(file) {
		t.Errorf("the part's kustomization does not read as its own:\n%s", file)
	}
	if isProofKustomization([]byte("resources:\n  - " + agents + "\n")) {
		t.Error("a person's kustomization reads as the part's own")
	}
	empty := contentKustomizationFile(nil)
	if err := sigsyaml.Unmarshal(empty, &k); err != nil || len(k.Resources) != 0 || k.Kind != kind {
		t.Errorf("an empty content path's kustomization: kind %q, resources %v (%v):\n%s", k.Kind, k.Resources, err, empty)
	}
}

// The setup's pull request merges where the proof repository's base requires
// a merge queue: gh refuses --delete-branch there, and its merge only queues
// the pull request. The part merges without it and deletes the branch only
// once the pull request reads MERGED; one that reads CLOSED fails at once,
// and the part's close removes its branch.
func TestMergeRepoChangeMergeQueue(t *testing.T) {
	const (
		repo        = "giantswarm/agentlab-proof"
		pullRequest = "https://github.com/" + repo + "/pull/7"
		branchRef   = "api -X DELETE repos/" + repo + "/git/refs/heads/"
	)
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	// gh on a base that requires a merge queue, in shell builtins only: the
	// PATH holds nothing else. The pull request reads AGENTLAB_FAKE_PR_STATE.
	script := "#!/bin/sh\necho \"$*\" >> '" + calls + "'\n" + `case "$1 $2" in
"pr merge")
	case "$*" in *--delete-branch*) echo 'X Cannot use ` + "`-d` or `--delete-branch`" + ` when merge queue enabled' >&2; exit 1;; esac
	echo '! The merge strategy for main is set by the merge queue';;
"pr create") echo ` + pullRequest + `;;
"pr view") echo "$AGENTLAB_FAKE_PR_STATE";;
"api repos/` + repo + `/git/ref/heads/main") echo 0123abcd;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700); err != nil { // #nosec G306 -- a test's fake CLI
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	run := func(state string) ([]string, string, error) {
		t.Setenv("AGENTLAB_FAKE_PR_STATE", state)
		if err := os.RemoveAll(calls); err != nil {
			t.Fatal(err)
		}
		got, err := mergeRepoChange(repo, "main", "agent-platform/organizations/agentlab-b/kustomization.yaml", []byte("resources: []\n"), "chore: test setup")
		raw, readErr := os.ReadFile(calls) // #nosec G304 -- the test's own file in its temporary directory
		if readErr != nil {
			t.Fatal(readErr)
		}
		return strings.Split(strings.TrimSpace(string(raw)), "\n"), got, err
	}
	index := func(lines []string, prefix string) int {
		return slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, prefix) })
	}

	lines, got, err := run("MERGED")
	if err != nil || got != pullRequest {
		t.Fatalf("merged by the queue: %q, %v; want %s\n%s", got, err, pullRequest, strings.Join(lines, "\n"))
	}
	merge, view, deleted := index(lines, "pr merge "), index(lines, "pr view "), index(lines, branchRef)
	switch {
	case merge < 0 || strings.Contains(lines[merge], "--delete-branch"):
		t.Errorf("the merge is not one without --delete-branch:\n%s", strings.Join(lines, "\n"))
	case view < merge || deleted < view:
		t.Errorf("the branch is not deleted after the pull request reads merged:\n%s", strings.Join(lines, "\n"))
	case index(lines, "pr close ") >= 0:
		t.Errorf("a merged pull request is closed:\n%s", strings.Join(lines, "\n"))
	}

	lines, _, err = run("CLOSED")
	if err == nil || !strings.Contains(err.Error(), "closed without a merge") {
		t.Errorf("closed without a merge: %v, want the closed pull request named", err)
	}
	if index(lines, "pr close "+pullRequest) < 0 {
		t.Errorf("the closed pull request's branch is not removed through its close:\n%s", strings.Join(lines, "\n"))
	}
}

// The part writes only in a proof repository, whose name GitHub compares
// without case.
func TestIsProofRepository(t *testing.T) {
	proofRepos := []string{"giantswarm/agentlab-proof", "giantswarm/agentlab-proof-still"}
	for repo, want := range map[string]bool{
		"giantswarm/agentlab-proof":       true,
		"GiantSwarm/AgentLab-Proof":       true,
		"giantswarm/agentlab-proof-other": false,
		"giantswarm/giantswarm":           false,
	} {
		if got := isProofRepository(proofRepos, repo); got != want {
			t.Errorf("%s: a proof repository %v, want %v", repo, got, want)
		}
	}
	if isProofRepository(nil, "giantswarm/agentlab-proof") {
		t.Error("a lab without proof repositories has one")
	}
}
