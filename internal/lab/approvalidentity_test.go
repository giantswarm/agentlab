package lab

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agentlab/internal/config"
)

type portalTestClient struct {
	ID        string   `yaml:"id"`
	Redirects []string `yaml:"redirectURIs"`
	Peers     []string `yaml:"trustedPeers"`
}

func portalTestClients(t *testing.T, configuration *config.Config) []portalTestClient {
	t.Helper()
	raw, err := renderTemplate(configuration, "dex.yaml.tmpl", nil)
	require.NoError(t, err)
	manifests, err := decodeManifests(raw)
	require.NoError(t, err)
	var dexConfiguration string
	for _, manifest := range manifests {
		if manifest.GetKind() == kindSecret {
			dexConfiguration, _, err = unstructured.NestedString(manifest.Object, "stringData", "config.yaml")
			require.NoError(t, err)
		}
	}
	require.NotEmpty(t, dexConfiguration)
	var dex struct {
		Clients []portalTestClient `yaml:"staticClients"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(dexConfiguration), &dex))
	require.NotEmpty(t, dex.Clients)
	return dex.Clients
}

func TestPortalHasDedicatedOIDCClient(t *testing.T) {
	configuration := config.Default()
	configuration.Backstage.LocalDevPort = 7017
	clients := portalTestClients(t, configuration)
	portalFound := false
	for _, client := range clients {
		if client.ID == config.BackstageClientID {
			portalFound = true
			require.NotEqual(t, config.AgentPlatformClientID, client.ID)
			require.Contains(t, client.Redirects, configuration.BackstageBaseURL()+"/api/auth/oidc-agent-platform/handler/frame")
			require.NotContains(t, client.Redirects, configuration.MusterBaseURL()+"/oauth/callback")
		}
		if client.ID == config.AgentPlatformClientID || client.ID == config.KubernetesClientID || client.ID == config.DexK8sAuthenticatorClientID {
			require.Contains(t, client.Peers, config.BackstageClientID)
		}
		if client.ID == config.AgentPlatformClientID {
			require.NotContains(t, client.Redirects, configuration.BackstageBaseURL()+"/api/auth/oidc-agent-platform/handler/frame")
		}
	}
	require.True(t, portalFound)
	raw, err := renderTemplate(configuration, "agent-platform-values.yaml.tmpl", nil)
	require.NoError(t, err)
	var values map[string]any
	require.NoError(t, yaml.Unmarshal(raw, &values))
	require.Equal(t, config.BackstageClientID, dig(values, "backstage", "oidcClientId"))
}

func TestOlderChartKeepsSharedPortalClient(t *testing.T) {
	for _, version := range []string{"3.23.1", "4.187.0", "4.188.0-rc.1"} {
		t.Run(version, func(t *testing.T) {
			configuration := config.Default()
			configuration.Platform.ChartVersion = version
			configuration.Backstage.LocalDevPort = 7017
			platformFound := false
			for _, client := range portalTestClients(t, configuration) {
				require.NotEqual(t, config.BackstageClientID, client.ID)
				if client.ID == config.AgentPlatformClientID {
					platformFound = true
					require.Contains(t, client.Redirects, configuration.BackstageBaseURL()+"/api/auth/oidc-agent-platform/handler/frame")
				}
			}
			require.True(t, platformFound)
			raw, err := renderTemplate(configuration, "agent-platform-values.yaml.tmpl", nil)
			require.NoError(t, err)
			var values map[string]any
			require.NoError(t, yaml.Unmarshal(raw, &values))
			require.Nil(t, dig(values, "backstage", "oidcClientId"))
		})
	}
}

func TestPortalClientSecretMigrationPreservesExistingKeys(t *testing.T) {
	stored := newFakeLab(t, &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: kindSecret},
		ObjectMeta: metav1.ObjectMeta{Name: platformSecretsName, Namespace: platformNamespace},
		Data:       map[string][]byte{agentPlatformOIDCKey: []byte("existing-platform-fixture")},
	})
	require.NoError(t, ensurePlatformSecrets(t.Context()))
	secret := stored.stored(t, gvrSecrets, platformNamespace, platformSecretsName)
	portal, _, err := unstructured.NestedString(secret.Object, "stringData", backstageOIDCKey)
	require.NoError(t, err)
	require.Equal(t, config.BackstageClientSecret, portal)
	platform, _, err := unstructured.NestedString(secret.Object, "data", agentPlatformOIDCKey)
	require.NoError(t, err)
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("existing-platform-fixture")), platform)
}
