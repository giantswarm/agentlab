package lab

import (
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1alpha1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1alpha1"
)

// TestRosterLine: a roster entry names the Agent, its template and Harness,
// the display name, and why it cannot start a conversation when it cannot.
func TestRosterLine(t *testing.T) {
	for _, tc := range []struct {
		in   agentListing
		want string
	}{
		{
			in:   agentListing{Namespace: kagentNamespace, Name: "sre", Template: "sre", Harness: platformHarness, DisplayName: "SRE"},
			want: `  kagent/sre  template=sre  harness=kagent  "SRE"`,
		},
		{
			in:   agentListing{Namespace: kagentNamespace, Name: fakeNarrowAgent, Template: fakeNarrowAgent, Harness: platformHarness, Unavailable: "Agent narrow has not compiled a ready revision: booting"},
			want: "  kagent/narrow  template=narrow  harness=kagent  unavailable: Agent narrow has not compiled a ready revision: booting",
		},
		{
			in:   agentListing{Namespace: kagentNamespace, Name: "inline"},
			want: "  kagent/inline",
		},
	} {
		if got := rosterEntry(tc.in); got != tc.want {
			t.Errorf("rosterEntry(%+v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestSelectAgent: a turn is created of the Agent pairing the template with
// the named Harness, else of the template's Agent that reports Ready; a
// template without an Agent, an Agent that is not Ready, and a Harness no
// Agent pairs the template with are refused with the reason.
func TestSelectAgent(t *testing.T) {
	listings := []agentListing{
		{Namespace: kagentNamespace, Name: a2aTestAgent, Template: a2aTestAgent, Harness: kagentHarness},
		{Namespace: kagentNamespace, Name: fakeCodingAgent, Template: fakeCodingAgent, Harness: testOtherHarness},
		{Namespace: kagentNamespace, Name: "coding-snapshotting", Template: fakeCodingAgent, Harness: "snapshotting", Unavailable: "waiting for the golden snapshot"},
		{Namespace: kagentNamespace, Name: fakeNarrowAgent, Template: fakeNarrowAgent, Harness: kagentHarness, Unavailable: "booting"},
	}
	for name, want := range map[string]string{a2aTestAgent: a2aTestAgent, fakeCodingAgent: fakeCodingAgent} {
		if got, err := selectAgent(listings, "", name, ""); err != nil || got.Name != want {
			t.Errorf("selectAgent(%s) = %q, %v; want %q", name, got.Name, err, want)
		}
	}
	if _, err := selectAgent(listings, "", fakeCodingAgent, "snapshotting"); err == nil || !strings.Contains(err.Error(), "waiting for the golden snapshot") {
		t.Errorf("an Agent pinned by Harness that is not Ready: %v", err)
	}
	if got, err := selectAgent(listings, "", fakeCodingAgent, testOtherHarness); err != nil || got.Name != fakeCodingAgent {
		t.Errorf("the Agent of the named Harness: %q, %v", got.Name, err)
	}
	for name, reason := range map[string]string{
		fakeNarrowAgent: "booting",
		"nobody":        "not in this user's roster",
	} {
		if _, err := selectAgent(listings, "", name, ""); err == nil || !strings.Contains(err.Error(), reason) {
			t.Errorf("selectAgent(%s) error = %v, want %q", name, err, reason)
		}
	}
	if _, err := selectAgent(listings, "", a2aTestAgent, "nowhere"); err == nil || !strings.Contains(err.Error(), "no Agent pairs AgentTemplate "+a2aTestAgent+" with Harness nowhere") {
		t.Errorf("a Harness no Agent pairs the template with: %v", err)
	}
}

// The namespaces of the multi-namespace roster tests: the platform public
// namespace and an organization's.
const (
	testPublicNamespace       = "public-agents"
	testOrganizationNamespace = "agents-default"
	// testRosterTemplate is a template name of more than one namespace;
	// testInlineAgent an Agent written inline, with no template.
	testRosterTemplate = "sre"
	testInlineAgent    = "helper"
)

// TestSelectAgentAcrossNamespaces: a name whose Agents are in two
// namespaces is refused without --namespace, naming both, also when a
// Harness or the readiness could tell them apart; with --namespace the Agent
// of that namespace is chosen, and an inline Agent of public-agents by its
// name.
func TestSelectAgentAcrossNamespaces(t *testing.T) {
	listings := []agentListing{
		{Namespace: kagentNamespace, Name: testRosterTemplate, Template: testRosterTemplate, Harness: kagentHarness, Unavailable: "no ready revision"},
		{Namespace: testPublicNamespace, Name: testRosterTemplate, Template: testRosterTemplate, Harness: testOtherHarness},
		{Namespace: testPublicNamespace, Name: testInlineAgent, Harness: kagentHarness},
	}
	for _, harness := range []string{"", testOtherHarness} {
		_, err := selectAgent(listings, "", testRosterTemplate, harness)
		if err == nil || !strings.Contains(err.Error(), "("+kagentNamespace+", "+testPublicNamespace+")") || !strings.Contains(err.Error(), "--namespace") {
			t.Errorf("a name in two namespaces with --harness %q: %v, want a refusal naming both and --namespace", harness, err)
		}
	}
	for _, tc := range []struct {
		namespace, template, wantNamespace, wantName string
	}{
		{testPublicNamespace, testRosterTemplate, testPublicNamespace, testRosterTemplate},
		{"", testInlineAgent, testPublicNamespace, testInlineAgent},
	} {
		got, err := selectAgent(listings, tc.namespace, tc.template, "")
		if err != nil {
			t.Errorf("selectAgent(--namespace %q, %s): %v", tc.namespace, tc.template, err)
			continue
		}
		if got.Namespace != tc.wantNamespace || got.Name != tc.wantName {
			t.Errorf("selectAgent(--namespace %q, %s) = %s, want %s/%s", tc.namespace, tc.template, got.qualifiedName(), tc.wantNamespace, tc.wantName)
		}
	}
	if _, err := selectAgent(listings, kagentNamespace, testInlineAgent, ""); err == nil || !strings.Contains(err.Error(), "not in this user's roster in namespace "+kagentNamespace) {
		t.Errorf("an Agent of another namespace than --namespace: %v", err)
	}
}

// TestStartTurnSessionInTheAgentsNamespace: `turn --template --namespace
// public-agents` starts its Session through start_session with the chosen
// Agent's own namespace, not kagent, though an Agent of the same name is in
// kagent too.
func TestStartTurnSessionInTheAgentsNamespace(t *testing.T) {
	controller := newFakeKagent()
	controller.agents = []*apiv1alpha1.Agent{
		fakeAgentIn(t, kagentNamespace, testRosterTemplate, testRosterTemplate, kagentHarness, nil, fakeReady(true, "")),
		fakeAgentIn(t, testPublicNamespace, testRosterTemplate, testRosterTemplate, kagentHarness, nil, fakeReady(true, "")),
	}
	session := fakeSession(fakeSessionID, fakeToken, testRosterTemplate)
	session.Agent.Namespace = testPublicNamespace
	controller.sessions[fakeSessionID] = session
	api := controller.serve(t, fakeToken)
	server, captured := fakeMuster(t, agentManagerToolPrefix+"start_session", `{"session":{"id":"`+fakeSessionID+`"}}`, false)
	ms := &musterSession{client: server.Client(), url: server.URL, token: fakeToken}

	agent, started, err := startTurnSession(t.Context(), ms, api, testPublicNamespace, testRosterTemplate, "")
	if err != nil {
		t.Fatal(err)
	}

	if (*captured)[nameKey] != testRosterTemplate || (*captured)[namespaceKey] != testPublicNamespace {
		t.Errorf("start_session arguments = %v, want name %s in namespace %s", *captured, testRosterTemplate, testPublicNamespace)
	}
	if agent.qualifiedName() != testPublicNamespace+"/"+testRosterTemplate || started.GetId() != fakeSessionID {
		t.Errorf("started %s of %s, want %s of %s/%s", started.GetId(), agent.qualifiedName(), fakeSessionID, testPublicNamespace, testRosterTemplate)
	}
}

// TestRosterListingsOfEveryNamespace: the roster `turn` reads lists the
// Agents of every namespace the person may list, each line naming
// <namespace>/<name>, and pairs each Agent with the AgentTemplate of its own
// namespace: a template name in two namespaces gives each its own display
// name, and an Agent whose namespace has no template of that name gets
// none.
func TestRosterListingsOfEveryNamespace(t *testing.T) {
	f := newFakeKagent()
	f.templates = []*apiv1alpha1.AgentTemplate{
		fakeTemplateIn(t, kagentNamespace, testRosterTemplate, map[string]any{displayNameAnnotation: "SRE"}),
		fakeTemplateIn(t, testPublicNamespace, testRosterTemplate, map[string]any{displayNameAnnotation: "Public SRE"}),
	}
	f.agents = []*apiv1alpha1.Agent{
		fakeAgentIn(t, kagentNamespace, testRosterTemplate, testRosterTemplate, kagentHarness, nil, fakeReady(true, "")),
		fakeAgentIn(t, testPublicNamespace, testRosterTemplate, testRosterTemplate, kagentHarness, nil, fakeReady(true, "")),
		fakeAgentIn(t, testPublicNamespace, testInlineAgent, "", kagentHarness, nil, fakeReady(true, "")),
		fakeAgentIn(t, testOrganizationNamespace, "k11-proof", testRosterTemplate, kagentHarness, nil, fakeReady(true, "")),
	}

	listings, err := f.serve(t, fakeToken).rosterListings(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, l := range listings {
		got = append(got, rosterEntry(l))
	}
	want := []string{
		`  kagent/sre  template=sre  harness=kagent  "SRE"`,
		`  public-agents/sre  template=sre  harness=kagent  "Public SRE"`,
		`  public-agents/helper  harness=kagent`,
		`  agents-default/k11-proof  template=sre  harness=kagent`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("roster =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestEndTurnRevokesTheShareFirst: a shared turn's cleanup revokes the share
// while its Session still exists, closes the shared client, then deletes the
// Session.
func TestEndTurnRevokesTheShareFirst(t *testing.T) {
	f := readyFake(t)
	f.shares["share-1"] = fakeSessionID
	share := servedShare(t, f, "share-1")

	out := stdoutOf(t, func() {
		if err := endTurn(share.owner.deleteSession, share, fakeSessionID, true); err != nil {
			t.Fatal(err)
		}
	})

	if want := []string{"RevokeSessionShare", "close", "DeleteSession"}; !slices.Equal(f.order, want) {
		t.Errorf("cleanup order = %v, want %v", f.order, want)
	}
	if want := "share revoked: share-1\ndeleted: " + fakeSessionID + "\n"; out != want {
		t.Errorf("output = %q, want %q", out, want)
	}
}

// TestShareRevokeAfterDeletionIsDone: a revoke the controller answers
// NotFound, its Session gone, is withdrawn already and says nothing.
func TestShareRevokeAfterDeletionIsDone(t *testing.T) {
	f := readyFake(t)
	f.shares["share-1"] = fakeSessionID
	share := servedShare(t, f, "share-1")
	if err := share.owner.deleteSession(t.Context(), fakeSessionID); err != nil {
		t.Fatal(err)
	}

	out := stdoutOf(t, share.end)

	if want := []string{"DeleteSession", "RevokeSessionShare", "close"}; !slices.Equal(f.order, want) {
		t.Errorf("calls = %v, want %v", f.order, want)
	}
	if out != "" {
		t.Errorf("a NotFound revoke printed %q, want nothing", out)
	}
}

// servedShare is a share of the fake's session: the owner and the shared
// client on the fake, the shared client's close recorded in its call order.
func servedShare(t *testing.T, f *fakeKagent, id string) *sessionShare {
	t.Helper()
	share := &sessionShare{owner: f.serve(t, fakeToken), client: f.serve(t, "shared-jwt"), id: id}
	share.client.closeConn = func() error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.order = append(f.order, "close")
		return nil
	}
	return share
}

// stdoutOf is what fn prints on stdout.
func stdoutOf(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()
	fn()
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// TestDeleteKeptSession: a Session kept for its creator is deleted the way a
// turn's own cleanup deletes it, retried while its runtime work settles, and
// read back gone.
func TestDeleteKeptSession(t *testing.T) {
	backoff := sessionSettleBackoff
	t.Cleanup(func() { sessionSettleBackoff = backoff })
	sessionSettleBackoff = 10 * time.Millisecond
	f := readyFake(t)
	f.settling = 2

	out := stdoutOf(t, func() {
		api := f.serve(t, fakeToken)
		if err := deleteKeptSession(api, api.deleteSession, "admin@lab.local", fakeSessionID); err != nil {
			t.Fatal(err)
		}
	})

	if _, ok := f.sessions[fakeSessionID]; ok {
		t.Errorf("session %s still in the controller", fakeSessionID)
	}
	if want := "deleted: " + fakeSessionID + " of Agent " + a2aTestAgent + " (creator " + fakeToken + ", was READY)\n"; !strings.HasSuffix(out, want) {
		t.Errorf("output = %q, want it to end with %q", out, want)
	}
	if got := strings.Count(strings.Join(f.order, " "), "DeleteSession"); got != 3 {
		t.Errorf("DeleteSession called %d times, want 3 (two while settling): %v", got, f.order)
	}
}

// TestDeleteSessionOfAnotherUserIsRefused: the controller answers NotFound
// for another user's Session, which is refused rather than reported deleted,
// and the Session stays.
func TestDeleteSessionOfAnotherUserIsRefused(t *testing.T) {
	f := readyFake(t)

	api := f.serve(t, "other-jwt")
	err := deleteKeptSession(api, api.deleteSession, "user@lab.local", fakeSessionID)

	if err == nil || !strings.Contains(err.Error(), "user@lab.local has no Session "+fakeSessionID+" to delete") {
		t.Errorf("deleting another user's Session: %v", err)
	}
	if _, ok := f.sessions[fakeSessionID]; !ok {
		t.Errorf("another user's Session was deleted")
	}
	if slices.Contains(f.order, "DeleteSession") {
		t.Errorf("DeleteSession called for another user's Session: %v", f.order)
	}
}

// TestKeptLineNamesTheDelete: the line `turn --keep` prints names both the
// continuing turn and the delete of the kept Session.
func TestKeptLineNamesTheDelete(t *testing.T) {
	got := keptLine(fakeSessionID)
	for _, want := range []string{"agentlab turn --session " + fakeSessionID + " …", "agentlab turn --session " + fakeSessionID + " --delete"} {
		if !strings.Contains(got, want) {
			t.Errorf("kept line %q does not name %q", got, want)
		}
	}
}
