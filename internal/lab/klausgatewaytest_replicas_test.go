package lab

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// A turn delivered once repeats no run of lines, even where a stream cut
// mid-line left fragments equal to single count lines; a replayed turn
// repeats a run of them in order.
func TestReplayedRun(t *testing.T) {
	once := "one\ntwo\nthree\nfour\nfive\nsix\neight hundred\nthirty-seven\nthree\nseven"
	require.Nil(t, replayedRun(once, 5))
	replayed := "one\ntwo\nthree\nfour\nfive\nsix\none\ntwo\nthree\nfour\nfive"
	require.Equal(t, []string{"one", "two", "three", "four", "five"}, replayedRun(replayed, 5))
	require.Nil(t, replayedRun("one\ntwo", 5))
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

// The pods' records read in time order whichever pod wrote them: the proof
// finds a turn's end by its position among the thread's records.
func TestMergeByTime(t *testing.T) {
	old := "{\"time\":\"2026-12-07T12:00:01Z\",\"msg\":\"a1\"}\n{\"time\":\"2026-12-07T12:00:05Z\",\"msg\":\"a2\"}"
	newer := "{\"time\":\"2026-12-07T12:00:03Z\",\"msg\":\"b1\"}\nplain line\n{\"time\":\"2026-12-07T12:00:07Z\",\"msg\":\"b2\"}"
	merged := mergeByTime([]string{newer, old})
	require.Equal(t, []string{
		`{"time":"2026-12-07T12:00:01Z","msg":"a1"}`,
		`{"time":"2026-12-07T12:00:03Z","msg":"b1"}`,
		"plain line",
		`{"time":"2026-12-07T12:00:05Z","msg":"a2"}`,
		`{"time":"2026-12-07T12:00:07Z","msg":"b2"}`,
	}, strings.Split(merged, "\n"))
}

// Putting a Recreate Deployment back names rollingUpdate null, which a merge
// patch needs to drop the RollingUpdate block the step set.
func TestRestorePatch(t *testing.T) {
	one := int32(1)
	patch, err := restorePatch(&appsv1.Deployment{Spec: appsv1.DeploymentSpec{Replicas: &one, Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}}})
	require.NoError(t, err)
	require.JSONEq(t, `{"spec":{"replicas":1,"strategy":{"type":"Recreate","rollingUpdate":null}}}`, string(patch))
}
