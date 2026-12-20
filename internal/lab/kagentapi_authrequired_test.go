package lab

import (
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

// TestSetStatusReadsASignInAtAuthRequired: kagent 2 pauses a turn on a single
// URL elicitation at auth-required; the turn carries the request as it does
// at input-required.
func TestSetStatusReadsASignInAtAuthRequired(t *testing.T) {
	msg := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("sign in"))
	msg.Extensions = []string{hitlExtensionURI}
	msg.Metadata = map[string]any{hitlExtensionURI: map[string]any{
		fieldTypeKey: hitlTypeURLElicitationRequest, "id": "tool-1", "server": fixtureName, "message": "Sign in to fixture", "url": "https://muster.example/oauth/start",
	}}
	tr := &turn{}
	tr.setStatus(a2a.TaskStatus{State: a2a.TaskStateAuthRequired, Message: msg})
	if tr.signIn == nil || tr.signIn.Server != "fixture" {
		t.Fatalf("signIn = %+v", tr.signIn)
	}
	if !waitsForPerson(a2a.TaskStateAuthRequired) || !waitsForPerson(a2a.TaskStateInputRequired) || waitsForPerson(a2a.TaskStateCompleted) {
		t.Fatal("waitsForPerson")
	}
}
