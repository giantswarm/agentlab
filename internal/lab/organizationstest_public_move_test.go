package lab

import (
	"encoding/json"
	"strings"
	"testing"

	apiv1alpha1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1alpha1"
)

// The move's checks run on agent-manager from 4.2.0-rc.9, which has
// move_agent, and on a build whose tag cannot tell; below it they are a skip
// that names the release they need.
func TestMoveSkip(t *testing.T) {
	const manager = "gsoci.azurecr.io/giantswarm/agent-manager:"
	for image, skipped := range map[string]bool{
		manager + "4.2.0-rc.9": false,
		manager + "4.2.0":      false,
		manager + "4.2.0-r1a2b3c4dt20261201120000h1234567": false,
		"localhost/agent-manager:dev":                      false,
		manager + "4.2.0-rc.8":                             true,
		manager + "4.1.6":                                  true,
	} {
		skip := moveSkip(image)
		if (skip != "") != skipped {
			t.Errorf("%s: skip %q, want one %v", image, skip, skipped)
		}
		if skipped && !strings.Contains(skip, OrganizationPublicMoveFloor) {
			t.Errorf("%s: the skip does not name %s: %q", image, OrganizationPublicMoveFloor, skip)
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
