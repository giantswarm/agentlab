package lab

import (
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/giantswarm/agentlab/internal/config"
)

// policyChart lays out a vm-manager-shaped chart whose networkPolicy block
// is closed to every key but known; with render, its NetworkPolicy admits
// the pods networkPolicy.ingressPods names.
func policyChart(t *testing.T, dir, name string, known []string, render bool) string {
	t.Helper()
	props := ""
	for i, k := range known {
		if i > 0 {
			props += ", "
		}
		props += `"` + k + `": {}`
	}
	files := map[string]string{
		chartYAML:   "apiVersion: v2\nname: vm-manager\nversion: 0.29.0\n",
		chartValues: "networkPolicy: {}\n",
		chartSchema: `{"$schema": "http://json-schema.org/schema#", "type": "object", "properties": {"networkPolicy": {"type": "object", "additionalProperties": false, "properties": {` + props + `}}}}`,
	}
	if render {
		files["templates/networkpolicy.yaml"] = `apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: vm-manager
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: vm-manager
  policyTypes: [Ingress, Egress]
  ingress:
    - from:
        {{- range .Values.networkPolicy.ingressPods }}
        - podSelector:
            matchLabels:
              {{- toYaml . | nindent 14 }}
        {{- end }}
      ports:
        - port: 8080
`
	}
	return writeChartFiles(t, dir, name, files)
}

// TestVMManagerTakesPolicyPeers: the chart decides. One whose closed
// networkPolicy block knows no ingressPods (the policy switched off by
// default) refuses the key and is left without the peers; one that takes the
// key and admits the probe pods gets them; one that takes the key but
// renders no policy admitting them is left without them too.
func TestVMManagerTakesPolicyPeers(t *testing.T) {
	dir := isolateHelm(t)
	for _, tc := range []struct {
		name   string
		known  []string
		render bool
		want   bool
	}{
		{name: "switch", known: []string{valuesEnabled, "ingressNamespaces", "guestEgress"}, want: false},
		{name: "always-on", known: []string{"ingressPods", "ingressNamespaces", "egressPeers", "privateCIDRs", "excludedCIDRs"}, render: true, want: true},
		{name: "key-ignored", known: []string{"ingressPods"}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roster := &platformRoster{releases: []fluxRelease{{
				Name: vmManagerMCPServer, Namespace: platformNamespace,
				URL: "oci://agentlab-registry:5000/charts/vm-manager", Version: "0.29.0",
				LocalChart: policyChart(t, dir, tc.name, tc.known, tc.render),
			}}}
			got, err := vmManagerTakesPolicyPeers(&config.Config{}, roster)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("takes the policy's peers = %v, want %v", got, tc.want)
			}
		})
	}
	if got, err := vmManagerTakesPolicyPeers(&config.Config{}, &platformRoster{}); err != nil || got {
		t.Errorf("without a vm-manager release: %v, %v", got, err)
	}
}

// TestWithVMManagerIngressPod: the probe's selector replaces the release's
// ingressPods and keeps the block's other keys.
func TestWithVMManagerIngressPod(t *testing.T) {
	raw, err := withVMManagerIngressPod([]byte("networkPolicy:\n  ingressNamespaces: [monitoring]\nother: left-alone\n"), vmManagerProbeLabel)
	if err != nil {
		t.Fatal(err)
	}
	var vals struct {
		NetworkPolicy struct {
			IngressPods       []map[string]string `yaml:"ingressPods"`
			IngressNamespaces []string            `yaml:"ingressNamespaces"`
		} `yaml:"networkPolicy"`
		Other string `yaml:"other"`
	}
	if err := yaml.Unmarshal(raw, &vals); err != nil {
		t.Fatal(err)
	}
	if len(vals.NetworkPolicy.IngressPods) != 1 || vals.NetworkPolicy.IngressPods[0][vmManagerProbeLabel.Key] != vmManagerProbeLabel.Value ||
		len(vals.NetworkPolicy.IngressNamespaces) != 1 || vals.Other != "left-alone" {
		t.Errorf("values after the probe's change: %+v", vals)
	}
}

// TestVMManagerNetworkPolicyValue: the lab's values carry the chart's
// networkPolicy block only where the chart takes it, with the registry for a
// local guest image and the Prometheus namespace while it scrapes.
func TestVMManagerNetworkPolicyValue(t *testing.T) {
	type block struct {
		IngressPods       []map[string]string `yaml:"ingressPods"`
		IngressNamespaces []string            `yaml:"ingressNamespaces"`
		EgressPeers       []struct {
			Namespace   string            `yaml:"namespace"`
			MatchLabels map[string]string `yaml:"matchLabels"`
			Ports       []int             `yaml:"ports"`
		} `yaml:"egressPeers"`
		PrivateCIDRs []string `yaml:"privateCIDRs"`
	}
	render := func(cfg *config.Config, p *vmManagerNetworkPolicy) *block {
		t.Helper()
		out, err := renderTemplate(cfg, platformValuesTemplate, func(d *tmplData) { d.VMManagerNetworkPolicy = p })
		if err != nil {
			t.Fatal(err)
		}
		var values struct {
			VMManager struct {
				NetworkPolicy *block `yaml:"networkPolicy"`
			} `yaml:"vm-manager"`
		}
		if err := yaml.Unmarshal(out, &values); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return values.VMManager.NetworkPolicy
	}
	cfg := config.Default()
	cfg.Platform.VMManager.Enabled = true

	if got := render(cfg, nil); got != nil {
		t.Errorf("a chart that does not take the keys gets a networkPolicy block: %+v", got)
	}

	cfg.Platform.Observability = true
	got := render(cfg, vmManagerNetworkPolicyFor(cfg, "172.18.0.3"))
	if got == nil {
		t.Fatal("no networkPolicy block")
	}
	if len(got.IngressPods) != 2 || got.IngressPods[0][appNameLabel] != componentMuster || got.IngressPods[1][vmManagerProbeLabel.Key] != applyFieldManager {
		t.Errorf("ingressPods = %v, want muster and the probe pods", got.IngressPods)
	}
	if len(got.IngressNamespaces) != 1 || got.IngressNamespaces[0] != observabilityNamespace {
		t.Errorf("ingressNamespaces = %v, want the lab Prometheus's", got.IngressNamespaces)
	}
	if len(got.EgressPeers) != 1 || got.EgressPeers[0].Namespace != dexNamespace || got.EgressPeers[0].MatchLabels["app"] != "dex" ||
		len(got.EgressPeers[0].Ports) != 1 || got.EgressPeers[0].Ports[0] != dexPodPort {
		t.Errorf("egressPeers = %+v, want the lab Dex", got.EgressPeers)
	}
	if len(got.PrivateCIDRs) != 1 || got.PrivateCIDRs[0] != "172.18.0.3/32" {
		t.Errorf("privateCIDRs = %v, want the lab registry", got.PrivateCIDRs)
	}

	cfg.Platform.Observability = false
	got = render(cfg, vmManagerNetworkPolicyFor(cfg, ""))
	if got == nil || got.IngressNamespaces != nil || got.PrivateCIDRs != nil {
		t.Errorf("without Prometheus and a local guest image: %+v", got)
	}
}
