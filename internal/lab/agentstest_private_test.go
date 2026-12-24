package lab

import "testing"

// TestHarnessImageFromControllerConfig: a built-in Harness's image is the
// controller configuration's harnessImages entry; another Harness has none.
func TestHarnessImageFromControllerConfig(t *testing.T) {
	raw := "harnessImages:\n  kagent: registry.example/golang-adk@sha256:abc\n  release: 2.0.0\nlogging:\n  level: info\n"
	got, err := harnessImageFromControllerConfig(raw, kagentHarness)
	if err != nil || got != "registry.example/golang-adk@sha256:abc" {
		t.Fatalf("harnessImageFromControllerConfig = %q, %v", got, err)
	}
	if got, err := harnessImageFromControllerConfig(raw, "byo"); err != nil || got != "" {
		t.Fatalf("an unnamed Harness = %q, %v", got, err)
	}
	if _, err := harnessImageFromControllerConfig("harnessImages: [", kagentHarness); err == nil {
		t.Fatal("a malformed controller.yaml was accepted")
	}
}
