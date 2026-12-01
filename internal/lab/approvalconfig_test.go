package lab

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agentlab/internal/config"
)

func TestBackstageMusterPublicURLFollowsGatewayPort(t *testing.T) {
	for _, port := range []int{443, 8443} {
		t.Run(fmt.Sprint(port), func(t *testing.T) {
			configuration := config.Default()
			configuration.Platform.GatewayPort = port
			overlay := backstageOverlayAppConfig(t, configuration)
			installations, ok := dig(overlay, "muster", "installations").([]any)
			require.True(t, ok)
			require.Len(t, installations, 1)
			installation := installations[0].(map[string]any)
			require.Equal(t, "agent-platform", installation["name"])
			require.Equal(t, "https://muster."+configuration.Platform.Domain+"/mcp", installation["url"])
			require.Equal(t, configuration.MusterBaseURL()+"/mcp", installation["publicUrl"])
			require.Equal(t, "oidc-agent-platform", installation["authProvider"])
		})
	}
}
