package lab

import "testing"

func TestHarnessReady(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status agentStatus
		want   bool
	}{
		{"kagent 2.0 Harness, no status", agentStatus{}, true},
		{"1.x Harness, Ready", agentStatus{Conditions: []templateCondition{{Type: conditionReady, Status: conditionTrue}}}, true},
		{"1.x Harness, not Ready", agentStatus{Conditions: []templateCondition{{Type: "Ready", Status: condFalse, Message: "image pull"}}}, false},
		{"1.x Harness, no Ready condition yet", agentStatus{Conditions: []templateCondition{{Type: conditionAccepted, Status: conditionTrue}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, state := harnessReady(tc.status); got != tc.want {
				t.Errorf("harnessReady = %v (%s), want %v", got, state, tc.want)
			}
		})
	}
}
