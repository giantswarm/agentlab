package lab

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const testMusterAudience = "https://muster.lab.example"

func agentManagerDeployment(args ...string) *appsv1.Deployment {
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: appsv1.SchemeGroupVersion.String(), Kind: kindDeployment},
		ObjectMeta: metav1.ObjectMeta{Name: agentManagerMCPServer, Namespace: platformNamespace},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: agentManagerMCPServer, Args: args}},
		}}},
	}
}

// TestAgentManagerMusterResourceIdentifier: the identifier is agent-manager's
// --muster-resource-identifier; none without the flag or without agent-manager.
func TestAgentManagerMusterResourceIdentifier(t *testing.T) {
	for name, tc := range map[string]struct {
		deployment *appsv1.Deployment
		want       string
	}{
		"flag":          {agentManagerDeployment("serve", "--muster-url=http://muster", agentManagerResourceIdentifierFlag+testMusterAudience), testMusterAudience},
		"no flag":       {agentManagerDeployment("serve", "--muster-url=http://muster"), ""},
		"no deployment": {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeLab(t)
			if tc.deployment != nil {
				_, err := f.cs.AppsV1().Deployments(platformNamespace).Create(t.Context(), tc.deployment, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			got, err := agentManagerMusterResourceIdentifier()
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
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
