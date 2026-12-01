package config

import "testing"

func TestDedicatedPortalClientChart(t *testing.T) {
	for _, test := range []struct {
		version   string
		dedicated bool
	}{
		{"4.187.0", false},
		{"4.188.0-rc.1", false},
		{"4.188.0-rc.2", true},
		{"4.188.0", true},
	} {
		t.Run(test.version, func(t *testing.T) {
			configuration := Default()
			configuration.Platform.ChartVersion = test.version
			if got := configuration.DedicatedPortalClientChart(); got != test.dedicated {
				t.Fatalf("dedicated=%v, want %v", got, test.dedicated)
			}
		})
	}
}
