package lab

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/giantswarm/agentlab/internal/config"
)

func a2aEntryConfig() *config.Config {
	cfg := config.Default()
	cfg.Platform.KlausGateway.Enabled = true
	cfg.Platform.KlausGateway.A2AEntry = true
	return cfg
}

type dexConfigDoc struct {
	EnablePasswordDB bool `yaml:"enablePasswordDB"`
	OAuth2           struct {
		GrantTypes []string `yaml:"grantTypes"`
	} `yaml:"oauth2"`
	Connectors []struct {
		ID         string   `yaml:"id"`
		GrantTypes []string `yaml:"grantTypes"`
		Config     struct {
			Issuer             string            `yaml:"issuer"`
			AllowedGroups      []string          `yaml:"allowedGroups"`
			ClaimModifications map[string]any    `yaml:"claimModifications"`
			ClaimMapping       map[string]string `yaml:"claimMapping"`
		} `yaml:"config"`
	} `yaml:"connectors"`
	StaticClients []struct {
		ID                      string              `yaml:"id"`
		TrustedPeers            []string            `yaml:"trustedPeers"`
		AllowedConnectors       []string            `yaml:"allowedConnectors"`
		ClientCredentialsClaims map[string][]string `yaml:"clientCredentialsClaims"`
	} `yaml:"staticClients"`
}

// configOf decodes the config.yaml of the named Secret in a rendered stream.
func configOf(t *testing.T, rendered []byte, secret string) dexConfigDoc {
	t.Helper()
	for _, doc := range splitYAMLDocs(t, rendered) {
		var obj struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			StringData map[string]string `yaml:"stringData"`
		}
		require.NoError(t, yaml.Unmarshal(doc, &obj))
		if obj.Kind != kindSecret || obj.Metadata.Name != secret {
			continue
		}
		var cfg dexConfigDoc
		require.NoError(t, yaml.Unmarshal([]byte(obj.StringData["config.yaml"]), &cfg), obj.StringData["config.yaml"])
		return cfg
	}
	t.Fatalf("no Secret %s in the render", secret)
	return dexConfigDoc{}
}

func splitYAMLDocs(t *testing.T, rendered []byte) [][]byte {
	t.Helper()
	var docs [][]byte
	dec := yaml.NewDecoder(bytes.NewReader(rendered))
	for {
		var node yaml.Node
		if err := dec.Decode(&node); err != nil {
			break
		}
		out, err := yaml.Marshal(&node)
		require.NoError(t, err)
		docs = append(docs, out)
	}
	return docs
}

// The lab Dex exchanges both issuers' tokens through its own connector,
// token exchange only, and lets only the exchange client use them; the
// outside issuer's groups are prefixed.
func TestA2AEntryDexConfig(t *testing.T) {
	cfg := a2aEntryConfig()
	require.True(t, cfg.A2AEntryEnabled())
	rendered, err := renderTemplate(cfg, "dex.yaml.tmpl", nil)
	require.NoError(t, err)
	dex := configOf(t, rendered, "dex-config")

	require.Contains(t, dex.OAuth2.GrantTypes, "client_credentials")
	require.Contains(t, dex.OAuth2.GrantTypes, "urn:ietf:params:oauth:grant-type:token-exchange")
	require.Contains(t, dex.OAuth2.GrantTypes, "password")

	connectors := map[string]int{}
	for i, c := range dex.Connectors {
		connectors[c.ID] = i
		require.Equal(t, []string{"urn:ietf:params:oauth:grant-type:token-exchange"}, c.GrantTypes, c.ID)
	}
	lab := dex.Connectors[connectors[a2aEntryLabConnector]]
	outside := dex.Connectors[connectors[a2aEntryOutsideConnector]]
	require.Equal(t, cfg.Issuer(), lab.Config.Issuer)
	require.Equal(t, cfg.GatewayURL(a2aEntryIdPPrefix), outside.Config.Issuer)
	require.Nil(t, lab.Config.ClaimModifications)
	require.Equal(t, map[string]any{"modifyGroupNames": map[string]any{"prefix": a2aEntryOutsidePrefix}}, outside.Config.ClaimModifications)
	require.ElementsMatch(t, []string{a2aEntryAppsGroup, a2aEntryOrgAGroup, a2aEntryOrgBGroup}, lab.Config.AllowedGroups)

	clients := map[string]int{}
	for i, c := range dex.StaticClients {
		clients[c.ID] = i
	}
	exchange := dex.StaticClients[clients[a2aEntryExchangeClient]]
	require.Equal(t, []string{a2aEntryLabConnector, a2aEntryOutsideConnector}, exchange.AllowedConnectors)
	for _, audience := range []string{config.KubernetesClientID, config.AgentPlatformClientID, config.DexK8sAuthenticatorClientID, a2aEntryPlatformAudience} {
		require.Contains(t, dex.StaticClients[clients[audience]].TrustedPeers, a2aEntryExchangeClient, audience)
	}
	require.Equal(t, []string{a2aEntryOrgBGroup}, dex.StaticClients[clients[a2aEntryAppBID]].ClientCredentialsClaims["groups"])
}

// The outside issuer is a Dex of its own with client_credentials only.
func TestA2AEntryOutsideIssuer(t *testing.T) {
	cfg := a2aEntryConfig()
	rendered, err := renderTemplate(cfg, a2aEntryTemplate, nil)
	require.NoError(t, err)
	idp := configOf(t, rendered, a2aEntryIdPName)
	require.Equal(t, []string{"client_credentials"}, idp.OAuth2.GrantTypes)
	require.True(t, idp.EnablePasswordDB, "Dex refuses to start without a connector")
	var ids []string
	for _, c := range idp.StaticClients {
		ids = append(ids, c.ID)
	}
	require.ElementsMatch(t, []string{a2aEntryAppID, a2aEntryAppAID, a2aEntryAppOtherID, a2aEntryAudience}, ids)
}

// The values turn the entry on with both issuers, the exchange's audiences
// muster and the API server need, and only the accepted clients.
func TestA2AEntryValues(t *testing.T) {
	cfg := a2aEntryConfig()
	out, err := renderTemplate(cfg, platformValuesTemplate, nil)
	require.NoError(t, err)
	var values struct {
		KlausGateway struct {
			AgentgatewayRoute struct {
				A2AServer struct {
					Enabled  bool   `yaml:"enabled"`
					Hostname string `yaml:"hostname"`
					Issuers  []struct {
						Name           string   `yaml:"name"`
						Issuer         string   `yaml:"issuer"`
						AllowedClients []string `yaml:"allowedClients"`
						ConnectorID    string   `yaml:"connectorId"`
					} `yaml:"issuers"`
					Exchange struct {
						ClientID   string   `yaml:"clientId"`
						SecretName string   `yaml:"secretName"`
						Audiences  []string `yaml:"audiences"`
					} `yaml:"exchange"`
				} `yaml:"a2aServer"`
			} `yaml:"agentgatewayRoute"`
		} `yaml:"klausGateway"`
	}
	require.NoError(t, yaml.Unmarshal(out, &values))
	entry := values.KlausGateway.AgentgatewayRoute.A2AServer
	require.True(t, entry.Enabled)
	require.Equal(t, "a2a."+cfg.Platform.Domain, entry.Hostname)
	require.Len(t, entry.Issuers, 2)
	require.Equal(t, []string{a2aEntryAppID, a2aEntryAppAID, a2aEntryAppBID}, entry.Issuers[0].AllowedClients)
	require.Equal(t, []string{a2aEntryAppID, a2aEntryAppAID}, entry.Issuers[1].AllowedClients)
	require.Equal(t, a2aEntryOutsideConnector, entry.Issuers[1].ConnectorID)
	require.Equal(t, []string{a2aEntryPlatformAudience, config.AgentPlatformClientID, config.KubernetesClientID}, entry.Exchange.Audiences)
	require.Equal(t, a2aEntryExchangeSecretName, entry.Exchange.SecretName)
}

// Off, nothing of the entry renders.
func TestA2AEntryOff(t *testing.T) {
	cfg := config.Default()
	cfg.Platform.KlausGateway.Enabled = true
	require.False(t, cfg.A2AEntryEnabled())
	rendered, err := renderTemplate(cfg, "dex.yaml.tmpl", nil)
	require.NoError(t, err)
	dex := configOf(t, rendered, "dex-config")
	require.Empty(t, dex.Connectors)
	require.Empty(t, dex.OAuth2.GrantTypes)
	idp, err := renderTemplate(cfg, a2aEntryTemplate, nil)
	require.NoError(t, err)
	require.Empty(t, splitYAMLDocs(t, idp))
}

// The stand-in records each request's application _meta, never MCP's own.
func TestA2AEntryRecorderKeepsApplicationMeta(t *testing.T) {
	rec := &a2aEntryRecorder{}
	rec.add(mcpToolsCall, map[string]any{a2aEntryMetaKey: "v", "io.modelcontextprotocol/clientInfo": "x"})
	rec.add("tools/list", map[string]any{"IO.ModelContextProtocol/protocolVersion": "2026-07-28"})
	require.Equal(t, []a2aEntryObservation{
		{Method: mcpToolsCall, Meta: map[string]any{a2aEntryMetaKey: "v"}},
		{Method: "tools/list"},
	}, rec.list())
}
