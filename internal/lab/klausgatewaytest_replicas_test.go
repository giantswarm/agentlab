package lab

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// A turn delivered once has every count line once; a turn the pod taking it
// over replayed repeats the lines it had already posted.
func TestRepeatedLines(t *testing.T) {
	require.Empty(t, repeatedLines("one\ntwo\nthree\n\n"))
	require.Equal(t, []string{"one", "two"}, repeatedLines("one\ntwo\nthree\nOne \ntwo"))
}

// Step 9b runs only on the Valkey routing store, which the component's
// replicas share; the Secret link store is assertStoreDeployment's.
func TestComponentSharesState(t *testing.T) {
	deploy := func(args ...string) *appsv1.Deployment {
		return &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: klausGatewayComponent, Args: args}},
		}}}}
	}
	require.True(t, componentSharesState(deploy("--listen-address=:8080", valkeyStoreArg)))
	require.False(t, componentSharesState(deploy("--store=memory")))
	require.False(t, componentSharesState(&appsv1.Deployment{}))
}
