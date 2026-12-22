package lab

import (
	"bytes"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/giantswarm/agentlab/internal/config"
)

func a2aEntryConfig() *config.Config {
	cfg := config.Default()
	cfg.Platform.ChartVersion = config.A2AEntryChartFloor.String()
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
			RedirectURI        string            `yaml:"redirectURI"`
			RootCAs            []string          `yaml:"rootCAs"`
			ClaimModifications map[string]any    `yaml:"claimModifications"`
			ClaimMapping       map[string]string `yaml:"claimMapping"`
		} `yaml:"config"`
	} `yaml:"connectors"`
	StaticPasswords []struct {
		Email string `yaml:"email"`
	} `yaml:"staticPasswords"`
	StaticClients []struct {
		ID                string   `yaml:"id"`
		Public            bool     `yaml:"public"`
		Secret            string   `yaml:"secret"`
		RedirectURIs      []string `yaml:"redirectURIs"`
		TrustedPeers      []string `yaml:"trustedPeers"`
		AllowedConnectors []string `yaml:"allowedConnectors"`
	} `yaml:"staticClients"`
	Expiry struct {
		IDTokens string `yaml:"idTokens"`
	} `yaml:"expiry"`
}

// configOf decodes the config.yaml of the named Secret in a rendered stream.
func configOf(t *testing.T, rendered []byte, secret string) dexConfigDoc {
	t.Helper()
	raw := rawConfigOf(t, rendered, secret)
	var cfg dexConfigDoc
	require.NoError(t, yaml.Unmarshal([]byte(raw), &cfg), raw)
	return cfg
}

// rawConfigOf is the config.yaml of the named Secret in a rendered stream.
func rawConfigOf(t *testing.T, rendered []byte, secret string) string {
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
		return obj.StringData["config.yaml"]
	}
	t.Fatalf("no Secret %s in the render", secret)
	return ""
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

func clientsByID(dex dexConfigDoc) map[string]int {
	clients := map[string]int{}
	for i, c := range dex.StaticClients {
		clients[c.ID] = i
	}
	return clients
}

// The lab Dex runs giantswarm-platform-manager's connectors and clients:
// the own issuer at the lab's issuer URL with the application's name as its
// email, the outside issuer's groups prefixed, both with the lab CA; the
// exchange client limited to the two connectors, the lab's own clients to
// the staff connector.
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
		require.Equal(t, []string{a2aEntryDexCAMountDir + "/" + caCertKey}, c.Config.RootCAs, c.ID)
		require.Equal(t, cfg.Issuer()+"/callback", c.Config.RedirectURI, c.ID)
	}
	lab := dex.Connectors[connectors[a2aEntryLabConnector]]
	outside := dex.Connectors[connectors[a2aEntryOutsideConnector]]
	require.Equal(t, cfg.Issuer(), lab.Config.Issuer)
	require.Equal(t, map[string]string{emailClaim: "preferred_username"}, lab.Config.ClaimMapping)
	require.Equal(t, cfg.GatewayURL(a2aEntryIdPPrefix), outside.Config.Issuer)
	require.Nil(t, outside.Config.ClaimMapping)
	require.Equal(t, map[string]any{"modifyGroupNames": map[string]any{"prefix": a2aEntryOutsidePrefix}}, outside.Config.ClaimModifications)

	clients := clientsByID(dex)
	exchange := dex.StaticClients[clients[a2aEntryExchangeClient]]
	require.Equal(t, []string{a2aEntryLabConnector, a2aEntryOutsideConnector}, exchange.AllowedConnectors)
	require.Equal(t, a2aEntryExchangeSecret, exchange.Secret)
	audience := dex.StaticClients[clients[gpmA2AApplicationAudience]]
	require.True(t, audience.Public)
	require.Equal(t, []string{a2aEntryAppID, a2aEntryAppAID, a2aEntryAppBID}, audience.TrustedPeers)
	require.Contains(t, dex.StaticClients[clients[config.KubernetesClientID]].TrustedPeers, a2aEntryExchangeClient)
	for _, id := range []string{config.KubernetesClientID, config.AgentPlatformClientID} {
		require.Equal(t, []string{gpmStaffConnector}, dex.StaticClients[clients[id]].AllowedConnectors, id)
	}
	require.Contains(t, clients, a2aEntryAppOtherID)
	require.Contains(t, clients, kagentNamespace)
}

// On a chart with the portal's own client, the platform client keeps one
// trustedPeers list carrying the portal and the entry's peers, and the
// portal's client is limited to the staff connector like the lab's others.
func TestA2AEntryDexConfigWithPortalClient(t *testing.T) {
	cfg := a2aEntryConfig()
	cfg.Platform.ChartVersion = "4.188.0"
	require.True(t, cfg.DedicatedPortalClientChart())
	rendered, err := renderTemplate(cfg, "dex.yaml.tmpl", nil)
	require.NoError(t, err)
	dex := configOf(t, rendered, "dex-config")
	clients := clientsByID(dex)
	platform := dex.StaticClients[clients[config.AgentPlatformClientID]]
	require.Contains(t, platform.TrustedPeers, config.BackstageClientID)
	require.Equal(t, []string{gpmStaffConnector}, platform.AllowedConnectors)
	require.Contains(t, clients, config.BackstageClientID)
	require.Equal(t, []string{gpmStaffConnector}, dex.StaticClients[clients[config.BackstageClientID]].AllowedConnectors)
	require.Contains(t, dex.StaticClients[clients[config.KubernetesClientID]].TrustedPeers, config.BackstageClientID)
	require.Contains(t, dex.StaticClients[clients[config.KubernetesClientID]].TrustedPeers, a2aEntryExchangeClient)
}

// The outside issuer issues its users' tokens through the password grant.
func TestA2AEntryOutsideIssuer(t *testing.T) {
	cfg := a2aEntryConfig()
	rendered, err := renderTemplate(cfg, a2aEntryTemplate, nil)
	require.NoError(t, err)
	idp := configOf(t, rendered, a2aEntryIdPName)
	require.Equal(t, []string{"password"}, idp.OAuth2.GrantTypes)
	require.True(t, idp.EnablePasswordDB, "Dex refuses to start without a connector")
	require.Len(t, idp.StaticPasswords, len(a2aEntryOutsideUsers))
	var ids []string
	for _, c := range idp.StaticClients {
		ids = append(ids, c.ID)
	}
	require.ElementsMatch(t, []string{a2aEntryAppID, a2aEntryAppOtherID, a2aEntryAudience}, ids)
}

// The platform values carry gpm's entry, with the lab's issuer and API
// server audience, and the audiences kagent and muster accept added to the
// lab's.
func TestA2AEntryValues(t *testing.T) {
	cfg := a2aEntryConfig()
	out, err := renderTemplate(cfg, platformValuesTemplate, nil)
	require.NoError(t, err)
	var values map[string]any
	require.NoError(t, yaml.Unmarshal(out, &values))
	issuers, ok := lookupPath(values, append(slices.Clone(a2aEntryRoutePath), "a2aServer", "issuers"))
	require.True(t, ok)
	require.Len(t, issuers, 2)
	lab := issuers.([]any)[0].(map[string]any)
	require.Equal(t, cfg.Issuer(), lab["issuer"])
	require.Equal(t, gpmA2AApplicationAudience, lab["audience"])
	audiences, _ := lookupPath(values, a2aEntryExchangeAudiencesPath)
	require.Equal(t, []any{"klaus-gateway", config.KubernetesClientID, kagentNamespace}, audiences)
	trusted, _ := lookupPath(values, a2aEntryMusterAudiencesPath)
	require.Subset(t, trusted, []any{config.AgentPlatformClientID, config.DexK8sAuthenticatorClientID, config.KubernetesClientID, kagentNamespace})
	kagent, _ := lookupPath(values, a2aEntryKagentAudiencesPath)
	require.Equal(t, []any{config.AgentPlatformClientID, componentMuster, config.KubernetesClientID}, kagent)
	_, ok = lookupPath(values, append(slices.Clone(a2aEntryKagentAudiencesPath[:3]), "jwksURL"))
	require.True(t, ok, "the lab's own kagent values stay")
}

// The rewrite replaces whole scalar values in every style, never keys or
// other names.
func TestGPMRewriter(t *testing.T) {
	cfg := a2aEntryConfig()
	own := "https://dex." + cfg.Platform.Domain
	in := "ownIssuer: " + own + "\n" +
		"quoted: \"" + own + "\"\n" +
		"redirectURI: " + own + "/callback\n" +
		"audiences:\n  - dex-k8s-authenticator\n  - kagent\n" +
		"flow: [dex-k8s-authenticator, kagent]\n" +
		"commented: dex-k8s-authenticator # the API server\n" +
		"dexK8SAuthenticator:\n  trustedPeers: [dex-k8s-authenticator-x]\n" +
		"dex-k8s-authenticator: key\n" +
		"apiServer: dex-k8s-authenticator\n"
	out, err := gpmRewriter(cfg)([]byte(in))
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, yaml.Unmarshal(out, &got))
	require.Equal(t, map[string]any{
		"ownIssuer":             cfg.Issuer(),
		"quoted":                cfg.Issuer(),
		"redirectURI":           cfg.Issuer() + "/callback",
		"audiences":             []any{config.KubernetesClientID, kagentNamespace},
		"flow":                  []any{config.KubernetesClientID, kagentNamespace},
		"commented":             config.KubernetesClientID,
		"dexK8SAuthenticator":   map[string]any{"trustedPeers": []any{"dex-k8s-authenticator-x"}},
		"dex-k8s-authenticator": "key",
		"apiServer":             config.KubernetesClientID,
	}, got)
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
	rec.add(mcpToolsCall, map[string]any{a2aEntryMetaKey: "v", "io.modelcontextprotocol/clientInfo": "x"}, map[string]any{"a": "b"})
	rec.add("tools/list", map[string]any{"IO.ModelContextProtocol/protocolVersion": "2026-07-28"}, nil)
	require.Equal(t, []a2aEntryObservation{
		{Method: mcpToolsCall, Meta: map[string]any{a2aEntryMetaKey: "v"}, Arguments: map[string]any{"a": "b"}},
		{Method: "tools/list"},
	}, rec.list())
}

func TestStartedSessionID(t *testing.T) {
	require.Equal(t, "s-1", startedSessionID(`{"session":{"id":"s-1","state":"running"}}`))
	require.Empty(t, startedSessionID(`not json`))
}
