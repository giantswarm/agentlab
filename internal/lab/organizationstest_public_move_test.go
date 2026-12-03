package lab

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	apiv1alpha1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1alpha1"

	"github.com/giantswarm/agentlab/internal/config"
)

// The move's checks run where muster lists agent-manager's move_agent and
// are a skip where it does not, whatever agent-manager's image tag says: a
// digest only or a local tag without the tool skips too. The skip names the
// image and the release the move needs.
func TestMoveSkip(t *testing.T) {
	const manager = "gsoci.azurecr.io/giantswarm/agent-manager"
	for name, tc := range map[string]struct {
		image           string
		listed, skipped bool
	}{
		"a release with the tool":          {image: manager + ":4.2.0-rc.9", listed: true},
		"a local tag with the tool":        {image: "localhost/agent-manager:dev", listed: true},
		"a digest only with the tool":      {image: manager + "@sha256:0f1e2d3c", listed: true},
		"a digest only without the tool":   {image: manager + "@sha256:0f1e2d3c", skipped: true},
		"a local tag without the tool":     {image: "localhost/agent-manager:dev", skipped: true},
		"a dev build without the tool":     {image: manager + ":4.2.0-r1a2b3c4dt20261201120000h1234567", skipped: true},
		"a release before the move":        {image: manager + ":4.2.0-rc.8", skipped: true},
		"a stable release before the move": {image: manager + ":4.1.6", skipped: true},
		"a stable release after the floor": {image: manager + ":4.3.0", skipped: true},
	} {
		skip := moveSkip(tc.image, tc.listed)
		if (skip != "") != tc.skipped {
			t.Errorf("%s: skip %q, want one %v", name, skip, tc.skipped)
			continue
		}
		for _, want := range []string{tc.image, OrganizationPublicMoveFloor} {
			if tc.skipped && !strings.Contains(skip, want) {
				t.Errorf("%s: the skip does not name %s: %q", name, want, skip)
			}
		}
	}
}

// muster's listing of agent-manager's tools tells whether move_agent is
// there; a listing without any of agent-manager's tools cannot tell, as
// muster has not connected agent-manager, and is an error, not a skip.
func TestMoveToolListed(t *testing.T) {
	const prefix = "x_agent-manager_"
	for name, tc := range map[string]struct {
		names          []string
		listed, failed bool
	}{
		"with move_agent":           {names: []string{prefix + "create_agent", prefix + "move_agent"}, listed: true},
		"without move_agent":        {names: []string{prefix + "create_agent", prefix + "list_agents"}},
		"none of agent-manager's":   {names: []string{"x_mcp-prometheus_execute_query"}, failed: true},
		"an empty listing":          {failed: true},
		"a lookalike of move_agent": {names: []string{prefix + "create_agent", "x_agent-manager-v2_move_agent"}},
	} {
		listed, err := moveToolListed(tc.names)
		if listed != tc.listed || (err != nil) != tc.failed {
			t.Errorf("%s: listed %v (%v), want %v and an error %v", name, listed, err, tc.listed, tc.failed)
		}
	}
}

// move_agent's answer, as agent-manager writes it (internal/agents/move.go),
// is the agent moved from the namespace to the other with its public mark,
// moved unless it was a dry run.
func TestMoveProblem(t *testing.T) {
	const (
		name      = "agentlab-organizations-moved"
		namespace = "agents-agentlab-b"
		public    = "public-agents-agentlab-b"
	)
	answer := func(raw string) moveAnswer {
		var a moveAnswer
		if err := json.Unmarshal([]byte(raw), &a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	toPublic := `{"name":"` + name + `","from":{"namespace":"` + namespace + `","public":false},"to":{"namespace":"` + public + `","public":true},"moved":true,"sessions":{"yours":[],"others":null,"note":"x"}}`
	toPrivate := `{"name":"` + name + `","from":{"namespace":"` + public + `","public":true},"to":{"namespace":"` + namespace + `","public":false},"moved":true}`
	for label, tc := range map[string]struct {
		raw              string
		from, to         string
		toPublic, dryRun bool
		want             string
	}{
		"to the public namespace":  {toPublic, namespace, public, true, false, ""},
		"back":                     {toPrivate, public, namespace, false, false, ""},
		"a dry run that moved":     {toPublic, namespace, public, true, true, "moved true"},
		"the other way":            {toPrivate, namespace, public, true, false, "moves from"},
		"a dry run":                {strings.Replace(toPublic, `"moved":true`, `"moved":false`, 1), namespace, public, true, true, ""},
		"another agent":            {strings.Replace(toPublic, `"name":"`+name, `"name":"other`, 1), namespace, public, true, false, `"other"`},
		"a move that did not move": {strings.Replace(toPublic, `"moved":true`, `"moved":false`, 1), namespace, public, true, false, "moved false"},
	} {
		got := moveProblem(answer(tc.raw), name, tc.from, tc.to, tc.toPublic, tc.dryRun)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want a problem naming %q", label, got, tc.want)
		}
	}
}

// The dry run names the caller's own Session among theirs, and counts every
// other person's (at least the one they hold) or states that they go.
func TestMoveSessionsProblem(t *testing.T) {
	const yours = "3f6c0a52-9b1d-4c7e-8f20-1d2e3c4b5a69"
	sessions := func(raw string) moveSessions {
		var s moveSessions
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for label, tc := range map[string]struct {
		raw  string
		want string
	}{
		"counted":                {`{"yours":[{"id":"` + yours + `","state":"READY"}],"others":{"running":1,"stopped":0}}`, ""},
		"stated":                 {`{"yours":[{"id":"` + yours + `","state":"READY"}],"others":null,"othersUnavailable":"kagent lists them only to a cluster-wide reader; they go too"}`, ""},
		"not yours":              {`{"yours":[{"id":"another","state":"READY"}],"others":{"running":1,"stopped":0}}`, "do not name " + yours},
		"none of others":         {`{"yours":[{"id":"` + yours + `","state":"READY"}],"others":{"running":0,"stopped":0}}`, "counts no Session"},
		"no count, no statement": {`{"yours":[{"id":"` + yours + `","state":"READY"}],"others":null}`, "neither counts"},
	} {
		got := moveSessionsProblem(sessions(tc.raw), yours)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want a problem naming %q", label, got, tc.want)
		}
	}
}

// After the move back, alice's start with public: true passes as any
// refusal (decision (c)): agent-manager's not_found, or kagent's stale
// conflict for a deleted Agent, which the verdict names; a start that
// started a Session fails.
func TestMoveBackRefusal(t *testing.T) {
	const (
		conflict = "conflict: kagent: a session of agent public-agents-agentlab-b/agentlab-organizations-moved: Agent does not have a ready prepared revision"
		missing  = "not_found: agent agentlab-organizations-moved not found"
	)
	envelope := func(isError bool, text string) *toolEnvelope {
		env := &toolEnvelope{IsError: isError}
		env.Content = append(env.Content, struct {
			Text string `json:"text"`
		}{Text: text})
		return env
	}
	for label, tc := range map[string]struct {
		env        *toolEnvelope
		named, err string
	}{
		"not_found":         {envelope(true, missing), missing, ""},
		"kagent's conflict": {envelope(true, conflict), "kagent's stale answer", ""},
		"a Session started": {envelope(false, `{"session":{"id":"x"}}`), "", "started a Session"},
	} {
		line, err := moveBackRefusal(tc.env)
		switch {
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%s: error %v, want one naming %q", label, err, tc.err)
		case tc.err == "" && (err != nil || !strings.Contains(line, tc.named)):
			t.Errorf("%s: %q (%v), want a pass naming %q", label, line, err, tc.named)
		}
	}
}

// alice's live Sessions of an agent are those of that agent that are not
// DELETED; other agents' are not hers to judge here.
func TestLiveSessionsOf(t *testing.T) {
	const ns, name = "public-agents-agentlab-b", "agentlab-organizations-moved"
	session := func(id, agentNS, agentName string, state apiv1alpha1.RuntimeState) *apiv1alpha1.Session {
		return &apiv1alpha1.Session{Id: id, Agent: &apiv1alpha1.ResourceReference{Namespace: agentNS, Name: agentName}, State: state}
	}
	sessions := []*apiv1alpha1.Session{
		session("deleted", ns, name, apiv1alpha1.RuntimeState_RUNTIME_STATE_DELETED),
		session("ready", ns, name, apiv1alpha1.RuntimeState_RUNTIME_STATE_READY),
		session("suspended", ns, name, apiv1alpha1.RuntimeState_RUNTIME_STATE_SUSPENDED),
		session("other-agent", ns, "agentlab-organizations-public", apiv1alpha1.RuntimeState_RUNTIME_STATE_READY),
		session("private-copy", "agents-agentlab-b", name, apiv1alpha1.RuntimeState_RUNTIME_STATE_READY),
	}
	got := liveSessionsOf(sessions, ns, name)
	if len(got) != 2 || !strings.HasPrefix(got[0], "ready ") || !strings.HasPrefix(got[1], "suspended ") {
		t.Errorf("live Sessions of %s/%s: %v, want ready and suspended", ns, name, got)
	}
	if live := liveSessionsOf(sessions[:1], ns, name); len(live) != 0 {
		t.Errorf("a DELETED Session reads as live: %v", live)
	}
}

// The editor's move passes as agent-manager's forbidden carrying the API
// server's refusal of the editor by name, at whatever step: the read of the
// target as them, or the dry run; another refusal, or a refusal of someone
// else, does not.
func TestEditorMoveRefusal(t *testing.T) {
	const editor = "bob@lab.local"
	bob := &config.User{Email: editor}
	envelope := func(isError bool, text string) *toolEnvelope {
		env := &toolEnvelope{IsError: isError}
		env.Content = append(env.Content, struct {
			Text string `json:"text"`
		}{Text: text})
		return env
	}
	const apiServer = `helmreleases.helm.toolkit.fluxcd.io "agentlab-organizations-moved" is forbidden: User "oidc:` + editor + `" cannot `
	for label, tc := range map[string]struct {
		env    *toolEnvelope
		passes bool
	}{
		"refused at the read of the target": {envelope(true, "forbidden: get helmrelease public-agents-agentlab-b/agentlab-organizations-moved: "+apiServer+`get resource "helmreleases"`), true},
		"refused at the dry run":            {envelope(true, "forbidden: create HelmRelease public-agents-agentlab-b/agentlab-organizations-moved: "+apiServer+`create resource "helmreleases"; nothing was written`), true},
		"agent-manager's own forbidden":     {envelope(true, "forbidden: the member tools do not give the admin role"), false},
		"another person refused":            {envelope(true, "forbidden: get helmrelease x: "+strings.Replace(apiServer, editor, "alice@lab.local", 1)), false},
		"a conflict":                        {envelope(true, "conflict: the target holds agentlab-organizations-moved"), false},
		"the move answered":                 {envelope(false, `{"moved":true}`), false},
	} {
		_, err := editorMoveRefusal(tc.env, bob)
		if (err == nil) != tc.passes {
			t.Errorf("%s: passes %v (%v), want %v", label, err == nil, err, tc.passes)
		}
	}
}

// A refused move changed nothing when the private HelmRelease is the same
// object, not being deleted, and the public namespace holds none of it; a
// read that fails is no proof of that.
func TestEditorMoveStateProblem(t *testing.T) {
	const uid = types.UID("7a1c")
	release := func(uid types.UID, deleting bool) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{}}
		u.SetUID(uid)
		if deleting {
			now := metav1.Now()
			u.SetDeletionTimestamp(&now)
		}
		return u
	}
	for label, tc := range map[string]struct {
		after     *unstructured.Unstructured
		afterErr  error
		public    bool
		publicErr error
		want      string
	}{
		"nothing changed":         {release(uid, false), nil, false, nil, ""},
		"replaced":                {release("other", false), nil, false, nil, "another object"},
		"deleting":                {release(uid, true), nil, false, nil, "being deleted"},
		"gone":                    {nil, errors.New("not found"), false, nil, "cannot be read"},
		"in the public namespace": {release(uid, false), nil, true, nil, "holds the agent's HelmRelease"},
		"public unreadable":       {release(uid, false), nil, false, errors.New("timeout"), "public namespace cannot be read"},
	} {
		got := editorMoveStateProblem(uid, tc.after, tc.afterErr, tc.public, tc.publicErr)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want a problem naming %q", label, got, tc.want)
		}
	}
}
