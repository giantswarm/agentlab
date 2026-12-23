package lab

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const testMusterAudience = "https://muster.lab.example"

// TestMusterActorAudience: the audience is the one muster's config.yaml accepts
// an Actor's JWT for; none while muster accepts no such JWT or is not
// deployed.
func TestMusterActorAudience(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		want   string
	}{
		"an audience":    {"aggregator:\n  credentialProvider:\n    actorBearer:\n      enabled: true\n      audience: " + testMusterAudience + "\n", testMusterAudience},
		"not enabled":    {"aggregator:\n  credentialProvider:\n    actorBearer:\n      audience: " + testMusterAudience + "\n", ""},
		"not configured": {"aggregator: {}\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeLab(t)
			require.NoError(t, f.dyn.Tracker().Create(gvrConfigMaps, &unstructured.Unstructured{Object: map[string]any{
				fieldAPIVersion: "v1", fieldKind: kindConfigMap,
				crMetadata: map[string]any{nameKey: musterConfigMap, "namespace": platformNamespace},
				fieldData:  map[string]any{musterConfigKey: tc.config},
			}}, platformNamespace))
			got, err := musterActorAudience()
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
	t.Run("no config", func(t *testing.T) {
		newFakeLab(t)
		got, err := musterActorAudience()
		require.NoError(t, err)
		require.Empty(t, got)
	})
}

// TestAgentValuesMusterAudience: a spec's MusterAudience is the chart's
// muster.actorJwt.audiences, beside muster.requireApproval; none renders no
// muster block.
func TestAgentValuesMusterAudience(t *testing.T) {
	spec := testSpec()
	spec.MusterAudience = testMusterAudience
	spec.RequireApproval = true
	values := jsonRoundTrip(agentValues(spec)).(map[string]any)
	audiences, _, err := unstructured.NestedStringSlice(values, componentMuster, "actorJwt", "audiences")
	require.NoError(t, err)
	require.Equal(t, []string{testMusterAudience}, audiences)
	approval, _, _ := unstructured.NestedBool(values, componentMuster, requireApprovalKey)
	require.True(t, approval)

	_, declared := agentValues(testSpec())[componentMuster]
	require.False(t, declared)
}
