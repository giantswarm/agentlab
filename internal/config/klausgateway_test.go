package config

import (
	"strings"
	"testing"
)

// TestKlausGatewayEnabledNeedsTheAgents: the component is a client of the
// kagent controller, so it rides with the agents and the platform.
func TestKlausGatewayEnabledNeedsTheAgents(t *testing.T) {
	cfg := Default()
	if cfg.KlausGatewayEnabled() {
		t.Fatal("off by default")
	}
	cfg.Platform.KlausGateway.Enabled = true
	if !cfg.KlausGatewayEnabled() {
		t.Fatal("want enabled with the platform and the agents on")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a valid lab: %v", err)
	}
	cfg.Platform.Agents = false
	if cfg.KlausGatewayEnabled() {
		t.Fatal("agents off must disable it")
	}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "platform.agents") {
		t.Fatalf("want the error naming platform.agents, got %v", err)
	}
	cfg.Platform.Agents = true
	cfg.Platform.Enabled = false
	if cfg.KlausGatewayEnabled() {
		t.Fatal("want disabled with the platform off")
	}
}

// TestDevImagesKnowKlausGateway: the dev-image loop swaps the gateway build
// in while the component is on, and refuses the target while it is off.
func TestDevImagesKnowKlausGateway(t *testing.T) {
	cfg := Default()
	cfg.Platform.DevImages = map[string]string{DevImageKlausGateway: "klaus-gateway:dev"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "platform.klausGateway.enabled") {
		t.Fatalf("without the component the target must be refused naming the key, got %v", err)
	}
	cfg.Platform.KlausGateway.Enabled = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("klaus-gateway must be a devImages target with the component on: %v", err)
	}
}

// TestA2AEntryNeedsTheChartFloor: the key on a chart below the floor is
// refused instead of being ignored.
func TestA2AEntryNeedsTheChartFloor(t *testing.T) {
	cfg := Default()
	cfg.Platform.KlausGateway.Enabled = true
	cfg.Platform.KlausGateway.A2AEntry = true
	cfg.Platform.ChartVersion = A2AEntryChartFloor.String()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("the floor itself: %v", err)
	}
	// The stable 4.187.0 was promoted from a candidate before the entry.
	cfg.Platform.ChartVersion = "4.187.0"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), A2AEntryChartFloor.String()) {
		t.Fatalf("4.187.0: want the refusal naming the floor, got %v", err)
	}
	cfg.Platform.ChartVersion = "4.186.0"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "platform.klausGateway.a2aEntry requires agent-platform "+A2AEntryChartFloor.String()) {
		t.Fatalf("want the refusal naming the floor, got %v", err)
	}
}
