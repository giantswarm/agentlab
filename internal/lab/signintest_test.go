package lab

import (
	"testing"
	"time"
)

func TestCallAnswered(t *testing.T) {
	tests := []struct {
		name string
		text string
		want bool
	}{
		{"the fixture's answer", `{"total_tools": 31, "filtered_count": 1, "tools": [{"name": "core_auth_login"}]}`, true},
		{"the answer as an escaped JSON string", `{"isError":false,"content":[{"text":"{\n  \"total_tools\": 31,\n  \"filtered_count\": 30"}]}`, true},
		{"the answer inside a tool output inside a JSON string", `"text":"{\"isError\":false,\"content\":[{\"text\":\"{\\n  \\\"filtered_count\\\": 1"`, true},
		{"the reply holding the count line", `"filtered_count": 30,`, true},
		{"a reply naming the field without a count", "I could not read filtered_count: the tool did not run.", false},
		{"refused as outside the toolset", `Error: tool "x_lab-oauth-fixture_filter_tools" is outside the toolset [server:lab-oauth-fixture] bound to the session`, false},
		{"declined", "Error: The tool did not run: the person answered decline to signing in to lab-oauth-fixture.", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := callAnswered(tc.text); got != tc.want {
				t.Errorf("callAnswered(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}
}

// muster's successful dispatches of one tool as the person from the instant
// on: not one before it, refused or failed, of another person, or of another
// tool the person called in the same time (the proof's own get_agent).
func TestMusterDispatchesIn(t *testing.T) {
	const tool = "x_lab-oauth-fixture_filter_tools"
	since := time.Date(2026, 10, 27, 18, 44, 0, 0, time.UTC)
	logs := `{"time":"2026-10-27T18:43:59Z","msg":"tool dispatched","subject":"CiRjNGNl...","tool":"x_lab-oauth-fixture_filter_tools","outcome":"ok"}
{"time":"2026-10-27T18:44:45Z","msg":"tool dispatched","subject":"CiRjNGNl...","tool":"x_lab-oauth-fixture_filter_tools","outcome":"ok"}
{"time":"2026-10-27T18:44:45.5Z","msg":"tool dispatched","subject":"CiRjNGNl...","server":"agent-manager","tool":"x_agent-manager_get_agent","outcome":"ok"}
{"time":"2026-10-27T18:44:46Z","msg":"tool dispatched","subject":"CiRjNGNl...","tool":"x_lab-oauth-fixture_filter_tools","outcome":"error"}
{"time":"2026-10-27T18:44:47Z","msg":"tool dispatched","subject":"Ab12...","tool":"x_lab-oauth-fixture_filter_tools","outcome":"ok"}
{"time":"2026-10-27T18:44:48Z","msg":"call_tool refused: tool \\"x_lab-oauth-fixture_filter_tools\\" is outside the toolset","subject":"CiRjNGNl...","tool":"x_lab-oauth-fixture_filter_tools"}
{"time":"2026-10-27T18:44:49Z","msg":"tools/call request","subject":"CiRjNGNl...","tool":"filter_tools"}`
	got := musterDispatchesIn(logs, since, "CiRjNGNlYTBhMS01ODk5", tool)
	if len(got) != 1 || got[0] != "2026-10-27T18:44:45Z" {
		t.Errorf("musterDispatchesIn = %v, want the one successful dispatch of %s as the person after the instant", got, tool)
	}
}
