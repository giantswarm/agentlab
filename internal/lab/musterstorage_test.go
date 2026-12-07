package lab

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/giantswarm/agentlab/internal/config"
)

func TestPlatformValuesMusterStorageUsesChartDefaults(t *testing.T) {
	for _, chartVersion := range []string{legacyChartVersion, "4.193.0", routeNamespacesTestChartVersion, "5.0.0"} {
		t.Run(chartVersion, func(t *testing.T) {
			configuration := config.Default()
			configuration.Platform.ChartVersion = chartVersion
			output, err := renderTemplate(configuration, platformValuesTemplate, nil)
			require.NoError(t, err)

			var values map[string]any
			require.NoError(t, yaml.Unmarshal(output, &values))
			muster := values["muster"].(map[string]any)["muster"].(map[string]any)
			server := muster["oauth"].(map[string]any)["server"].(map[string]any)
			require.NotContains(t, server, "storage")
		})
	}
}
