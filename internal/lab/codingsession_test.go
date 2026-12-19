package lab

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1"
)

// actorJWTHostsAre makes the Sessions' actors carry their JWT to hosts.
func actorJWTHostsAre(t *testing.T, hosts []string) {
	t.Helper()
	original := sessionActorJWTHostsFn
	t.Cleanup(func() { sessionActorJWTHostsFn = original })
	sessionActorJWTHostsFn = func(context.Context, *apiv1.Session) ([]string, error) { return hosts, nil }
}

func TestCodingSessionBindsEveryRuntime(t *testing.T) {
	actorJWTHostsAre(t, []string{testMusterHost})
	for runtime, settings := range codingRuntimes {
		t.Run(runtime, func(t *testing.T) {
			controller := newFakeKagent()
			const sessionID = "0192f1c2-7d1e-7a3b-9c4d-000000000001"
			controller.sessions[sessionID] = &apiv1.Session{
				Id: sessionID, Creator: fakeToken, Agent: &apiv1.AgentProvenance{Ref: agentRef(codingTestAgent)},
				State: apiv1.RuntimeState_RUNTIME_STATE_READY,
			}
			api := controller.serve(t, fakeToken)
			answer, err := json.Marshal(map[string]any{"session": map[string]string{"id": sessionID}})
			if err != nil {
				t.Fatal(err)
			}
			server, captured := fakeMuster(t, agentManagerToolPrefix+"start_session", string(answer), false)
			muster := &musterSession{client: server.Client(), url: server.URL, token: fakeToken}
			proof := codingProof{rt: settings, timeout: time.Second, muster: muster, api: api, sessions: &sessionSet{api: api, manager: muster}}
			session, err := proof.createSession(t.Context(), codingTestAgent)
			if err != nil {
				t.Fatal(err)
			}
			if session.GetId() != sessionID || !slices.Equal(proof.sessions.ids, []string{sessionID}) {
				t.Fatalf("Session %s, tracked %v, want %s", session.GetId(), proof.sessions.ids, sessionID)
			}
			if (*captured)[nameKey] != codingTestAgent || (*captured)[namespaceKey] != kagentNamespace || (*captured)[startSessionRequestIDArg] == "" {
				t.Errorf("start_session arguments = %v", *captured)
			}
			if len(controller.calls["CreateSession"]) != 0 {
				t.Error("created an unbound Session through the controller")
			}
		})
	}
}

// TestCodingSessionRefusesMissingActorJWT: a Session whose actor carries its
// JWT to no host is refused, and tracked for its cleanup.
func TestCodingSessionRefusesMissingActorJWT(t *testing.T) {
	actorJWTHostsAre(t, nil)
	controller := newFakeKagent()
	const sessionID = "0192f1c2-7d1e-7a3b-9c4d-000000000001"
	controller.sessions[sessionID] = &apiv1.Session{Id: sessionID, State: apiv1.RuntimeState_RUNTIME_STATE_READY}
	api := controller.serve(t, fakeToken)
	server, _ := fakeMuster(t, agentManagerToolPrefix+"start_session", `{"session":{"id":"`+sessionID+`"}}`, false)
	muster := &musterSession{client: server.Client(), url: server.URL, token: fakeToken}
	proof := codingProof{rt: codingRuntimes[claudeRuntime], timeout: time.Second, muster: muster, api: api, sessions: &sessionSet{api: api, manager: muster}}
	_, err := proof.createSession(t.Context(), codingTestAgent)
	if err == nil || !strings.Contains(err.Error(), "carries the actor's JWT to no host") {
		t.Fatalf("createSession = %v, want missing actor JWT destination", err)
	}
	if !slices.Equal(proof.sessions.ids, []string{sessionID}) {
		t.Errorf("tracked Sessions = %v, want refused Session %s", proof.sessions.ids, sessionID)
	}
}

func TestCodingSessionManagerRefusal(t *testing.T) {
	controller := newFakeKagent()
	api := controller.serve(t, fakeToken)
	server, _ := fakeMuster(t, agentManagerToolPrefix+"start_session", "binding refused", true)
	muster := &musterSession{client: server.Client(), url: server.URL, token: fakeToken}
	proof := codingProof{rt: codingRuntimes[claudeRuntime], timeout: time.Second, muster: muster, api: api, sessions: &sessionSet{api: api, manager: muster}}
	_, err := proof.createSession(t.Context(), codingTestAgent)
	if err == nil || !strings.Contains(err.Error(), "binding refused") {
		t.Fatalf("createSession = %v, want manager refusal", err)
	}
	if len(proof.sessions.ids) != 0 || len(controller.calls["CreateSession"]) != 0 {
		t.Fatalf("manager refusal created Sessions: %v, controller calls %v", proof.sessions.ids, controller.calls)
	}
}
