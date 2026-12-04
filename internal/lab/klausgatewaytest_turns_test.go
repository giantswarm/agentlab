package lab

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTurnsFixtureUsesOnlyItsDedicatedNames(t *testing.T) {
	name := "agentlab-turns-isolated"
	objects, err := decodeManifests([]byte(turnsFixture(name, "my-model", kagentHarness)))
	require.NoError(t, err)
	require.Len(t, objects, 2)
	for _, object := range objects {
		require.Equal(t, name, object.GetName())
		require.Equal(t, kagentNamespace, object.GetNamespace())
	}
	require.NotContains(t, turnsFixture(name, "my-model", kagentHarness), klausGatewayTestAgent)
}

func TestOrderedGatewayLogsUsesTimeRatherThanFileOrder(t *testing.T) {
	first := "{\"time\":\"2026-12-04T08:00:00Z\",\"record\":\"first\"}\n{\"time\":\"2026-12-04T08:00:01Z\",\"record\":\"third\"}"
	second := "{\"time\":\"2026-12-04T08:00:00.5Z\",\"record\":\"second\"}"
	lines := strings.Split(orderedGatewayLogs(first, second), "\n")
	require.Len(t, lines, 3)
	require.Contains(t, lines[0], "first")
	require.Contains(t, lines[1], "second")
	require.Contains(t, lines[2], "third")
}
