package lab

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestApprovalFixtureCountsOnlyExecutedMarkers(t *testing.T) {
	server := httptest.NewServer(approvalFixtureHandler())
	t.Cleanup(server.Close)
	client, err := dialMCPAt(t.Context(), server.URL+"/mcp", http.DefaultClient, "", musterMCPOptions{name: "fixture-test", protocol: mcp.ProtocolVersion20260728})
	require.NoError(t, err)
	t.Cleanup(client.close)
	request := mcp.CallToolRequest{}
	request.Params.Name = "read_marker"
	request.Params.Arguments = map[string]any{"marker": "expected-marker"}
	result, err := client.client.CallTool(t.Context(), request)
	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Equal(t, "expected-marker", resultText(result))
	request.Params.Arguments = map[string]any{}
	result, err = client.client.CallTool(t.Context(), request)
	require.NoError(t, err)
	require.True(t, result.IsError)
	response, err := server.Client().Get(server.URL + "/calls")
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	var counts map[string]int
	require.NoError(t, json.NewDecoder(response.Body).Decode(&counts))
	require.Equal(t, map[string]int{"expected-marker": 1}, counts)
}
