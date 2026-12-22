package lab

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/giantswarm/agentlab/internal/config"
)

func TestMCPPrometheusOAuthValues(t *testing.T) {
	manifest, err := renderTemplate(config.Default(), mcpPrometheusTemplate, nil)
	require.NoError(t, err)
	releases, err := fluxReleases(string(manifest))
	require.NoError(t, err)
	require.Len(t, releases, 1)

	var values map[string]any
	require.NoError(t, yaml.Unmarshal(releases[0].Values, &values))
	require.NotContains(t, values, "app")
	oauth, err := yaml.Marshal(values["oauth"])
	require.NoError(t, err)
	cfg := config.Default()
	require.YAMLEq(t, strings.NewReplacer(
		"ISSUER", cfg.Issuer(),
		"HOST", cfg.DexHost(),
		"DOMAIN", cfg.Platform.Domain,
		"CLIENT_ID", config.AgentPlatformClientID,
		"CLIENT_SECRET_NAME", mcpPrometheusClientSecret,
		"CLIENT_SECRET_KEY", mcpPrometheusClientSecretKey,
		"CA_NAME", labCASecret,
		"CA_KEY", filepath.Base(caCertPath),
	).Replace(`
enabled: true
authorizationServer:
  issuer: https://mcp-prometheus.DOMAIN
  openIDProvider:
    type: dex
    issuer: ISSUER
    client:
      id: CLIENT_ID
      secretKeyRef: {name: CLIENT_SECRET_NAME, key: CLIENT_SECRET_KEY}
    certificateAuthority:
      secretKeyRef: {name: CA_NAME, key: CA_KEY}
resourceServer:
  requireResourceAccessTokens: false
  trustedIssuers:
    - issuer: ISSUER
      jwksURI: ISSUER/keys
      openIDProvider: true
      audiences: [CLIENT_ID]
      acceptedTypHeaders: ["", JWT]
      allowPrivateIPJWKSHosts: [HOST]
      certificateAuthority:
        secretKeyRef: {name: CA_NAME, key: CA_KEY}
`), string(oauth))
}
