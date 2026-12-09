package lab

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoggedAcceptedToken(t *testing.T) {
	const accepted = `{"level":"INFO","msg":"security event","event_type":"forwarded_id_token_accepted","user_id_hash":"0f1e2d3c4b5a6978","details":{"email_hash":"8c87b489ce35cf2e","validation_method":"trusted_issuer_jwks"}}`
	tests := []struct {
		name  string
		logs  string
		email string
		want  bool
	}{
		{"the person's hashed email", "other line\n" + accepted + "\n", "jane@example.com", true},
		{"another person's hashed email", accepted, "john@example.com", false},
		{"the plain email is not the field", `{"event_type":"forwarded_id_token_accepted","email":"jane@example.com"}`, "jane@example.com", false},
		{"the hash on another event", `{"event_type":"token_refreshed","details":{"email_hash":"8c87b489ce35cf2e"}}`, "jane@example.com", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, loggedAcceptedToken(tt.logs, tt.email))
		})
	}
}
