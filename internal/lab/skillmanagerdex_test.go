package lab

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agentlab/internal/config"
)

// The lab Dex registers skill-manager's own client at the issuer the chart
// derives, and through the edge's port when the edge is not on 443.
func TestDexSkillManagerClient(t *testing.T) {
	for _, tc := range []struct {
		port int
		want []string
	}{
		{443, []string{"https://skill-manager.127.0.0.1.nip.io/oauth/callback"}},
		{8443, []string{"https://skill-manager.127.0.0.1.nip.io/oauth/callback", "https://skill-manager.127.0.0.1.nip.io:8443/oauth/callback"}},
	} {
		cfg := config.Default()
		cfg.Platform.GatewayPort = tc.port
		rendered, err := renderTemplate(cfg, "dex.yaml.tmpl", nil)
		require.NoError(t, err)
		dex := configOf(t, rendered, "dex-config")
		i, ok := clientsByID(dex)[config.SkillManagerClientID]
		require.True(t, ok, "no skill-manager client")
		require.Equal(t, config.SkillManagerClientSecret, dex.StaticClients[i].Secret)
		require.Equal(t, tc.want, dex.StaticClients[i].RedirectURIs)
	}
}
