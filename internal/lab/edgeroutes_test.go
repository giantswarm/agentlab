package lab

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/giantswarm/agentlab/internal/config"
)

const routeNamespacesTestChartVersion = "4.194.0"

// The observability route's namespace reaches gatewayApi.gateway.routeNamespaces
// from the first release whose edge admits only listed namespaces; an older
// release, or a lab without observability, gets no key.
func TestEdgeRouteNamespacesValues(t *testing.T) {
	for _, tc := range []struct {
		chart         string
		observability bool
		want          []string
	}{
		{chart: routeNamespacesTestChartVersion, observability: true, want: []string{observabilityNamespace}},
		{chart: "4.194.0-rc.2", observability: true, want: []string{observabilityNamespace}},
		{chart: "4.194.0-rc.1", observability: true},
		{chart: routeNamespacesTestChartVersion, observability: false},
	} {
		cfg := config.Default()
		cfg.Platform.ChartVersion = tc.chart
		cfg.Platform.Observability = tc.observability
		out, err := renderTemplate(cfg, platformValuesTemplate, nil)
		require.NoError(t, err, tc.chart)
		var values struct {
			GatewayAPI struct {
				Gateway struct {
					RouteNamespaces []string `yaml:"routeNamespaces"`
				} `yaml:"gateway"`
			} `yaml:"gatewayApi"`
		}
		require.NoError(t, yaml.Unmarshal(out, &values), tc.chart)
		require.Equal(t, tc.want, values.GatewayAPI.Gateway.RouteNamespaces, "%s, observability %v", tc.chart, tc.observability)
	}
}
