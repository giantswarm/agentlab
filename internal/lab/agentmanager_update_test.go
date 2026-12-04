package lab

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAgentManagerUpdateTools(t *testing.T) {
	const accessTool = "update_agent_access"
	for _, testCase := range []struct {
		name      string
		update    func(*musterSession, map[string]any) (*agentManagerUpdateResult, error)
		arguments map[string]any
		tool      string
		refused   bool
	}{
		{
			name: "description", update: agentManagerUpdate, tool: "update_agent",
			arguments: map[string]any{nameKey: agentsTestAgent, descriptionKey: "New description"},
		},
		{
			name: "selected plugin skill", update: agentManagerUpdateAccess, tool: accessTool,
			arguments: map[string]any{nameKey: agentsTestAgent, pluginsKey: []agentPlugin{examplePlugin([]string{pluginExampleSkill})}},
		},
		{
			name: "empty plugin selection", update: agentManagerUpdateAccess, tool: accessTool,
			arguments: map[string]any{nameKey: codingTestAgent, pluginsKey: []agentPlugin{examplePlugin([]string{})}},
		},
		{
			name: "refresh skills", update: agentManagerUpdateAccess, tool: accessTool,
			arguments: map[string]any{nameKey: agentsTestAgent, refreshSkillsKey: true},
		},
		{
			name: "access refused", update: agentManagerUpdateAccess, tool: accessTool, refused: true,
			arguments: map[string]any{nameKey: agentsTestAgent, pluginsKey: []agentPlugin{examplePlugin([]string{})}},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var received struct {
				Method string `json:"method"`
				Params struct {
					Name      string `json:"name"`
					Arguments struct {
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"arguments"`
				} `json:"params"`
			}
			expected := &agentManagerUpdateResult{RequestedBy: "admin@lab.local", Changed: []string{pluginsKey}, After: map[string]any{"updated": true}}
			payload, err := json.Marshal(expected)
			require.NoError(t, err)
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if err := json.NewDecoder(request.Body).Decode(&received); err != nil {
					t.Error(err)
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				answer := callToolAnswer(t, toolResult(string(payload), false, nil))
				if received.Params.Arguments.Name != agentManagerToolPrefix+testCase.tool || testCase.refused {
					answer = callToolAnswer(t, toolResult("forbidden", true, nil))
				}
				writer.Header().Set("Content-Type", "application/json")
				_, err := writer.Write([]byte(answer.body))
				if err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			session := &musterSession{client: server.Client(), url: server.URL, token: testToken, seq: 1}
			updated, err := testCase.update(session, testCase.arguments)
			if testCase.refused {
				require.ErrorContains(t, err, agentManagerToolPrefix+testCase.tool+" failed: forbidden")
				require.Nil(t, updated)
			} else {
				require.NoError(t, err)
				require.Equal(t, expected, updated)
			}
			require.Equal(t, "tools/call", received.Method)
			require.Equal(t, "call_tool", received.Params.Name)
			require.Equal(t, agentManagerToolPrefix+testCase.tool, received.Params.Arguments.Name)
			arguments, err := json.Marshal(testCase.arguments)
			require.NoError(t, err)
			require.JSONEq(t, string(arguments), string(received.Params.Arguments.Arguments))
		})
	}
}
