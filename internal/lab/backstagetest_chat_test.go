package lab

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoggedAcceptedToken(t *testing.T) {
	const jane = "jane@example.com"
	const accepted = `{"level":"INFO","msg":"security event","event_type":"forwarded_id_token_accepted","user_id_hash":"0f1e2d3c4b5a6978","details":{"email_hash":"8c87b489ce35cf2e","validation_method":"trusted_issuer_jwks"}}`
	tests := []struct {
		name  string
		logs  string
		email string
		want  bool
	}{
		{"the person's hashed email", "other line\n" + accepted + "\n", jane, true},
		{"another person's hashed email", accepted, "john@example.com", false},
		{"the plain email is not the field", `{"event_type":"forwarded_id_token_accepted","email":"` + jane + `"}`, jane, false},
		{"the hash on another event", `{"event_type":"token_refreshed","details":{"email_hash":"8c87b489ce35cf2e"}}`, jane, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, loggedAcceptedToken(tt.logs, tt.email))
		})
	}
}

func TestPortalInstanceAgent(t *testing.T) {
	const ns = "team-a"
	tests := []struct {
		name string
		wire string
		want portalAgentRef
	}{
		{"kagent 2 names the agent under ref", `{"id":"s","agent":{"ref":{"namespace":"` + ns + `","name":"a"},"uid":"u"}}`, portalAgentRef{Namespace: ns, Name: "a"}},
		{"kagent 1.x names the agent flat", `{"id":"s","agent":{"namespace":"` + ns + `","name":"a"}}`, portalAgentRef{Namespace: ns, Name: "a"}},
		{"no agent", `{"id":"s"}`, portalAgentRef{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var i portalInstance
			require.NoError(t, json.Unmarshal([]byte(tt.wire), &i))
			require.Equal(t, tt.want, i.agent())
		})
	}
}
