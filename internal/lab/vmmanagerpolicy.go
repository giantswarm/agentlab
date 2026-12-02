package lab

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	networkingv1 "k8s.io/api/networking/v1"

	"github.com/giantswarm/agentlab/internal/config"
)

// The vm-manager chart's own NetworkPolicy. A vm-manager that always renders
// it admits on its API port only the pods its values name and lets out only
// DNS, the peers its values name and every public address (its guests' NAT
// shares the pod's egress): never the cluster's networks, where the lab's
// Dex, the proofs' probe pods and the guest image registry live. Its values name
// them (vmManagerNetworkPolicyFor); a chart from before has a policy switched
// off by default and refuses the keys, so the chart decides, not a version
// (vmManagerTakesPolicyPeers).

// vmManagerProbeLabel is the label every probe pod of the lab carries
// (runProbePod); vm-manager-test calls the API from one in the platform
// namespace.
var vmManagerProbeLabel = podLabel{Key: managedByLabel, Value: applyFieldManager}

// appNameLabel is the recommended label muster's pods are selected by.
const appNameLabel = "app.kubernetes.io/name"

// podLabel is one label a policy peer's pod selector matches.
type podLabel struct{ Key, Value string }

// vmManagerEgressPeer is one in-cluster destination of the vm-manager pod:
// the pods of a namespace that carry a label, on TCP ports.
type vmManagerEgressPeer struct {
	Namespace string
	Label     podLabel
	Ports     []int
}

// vmManagerNetworkPolicy is the vm-manager chart's networkPolicy block in the
// lab's values.
type vmManagerNetworkPolicy struct {
	// IngressPods are the API's callers in the platform namespace: muster
	// (the chart's own default, restated since the list replaces it) and the
	// proofs' probe pods.
	IngressPods []podLabel
	// IngressNamespaces holds the lab Prometheus's namespace while it scrapes
	// the platform (platform.observability).
	IngressNamespaces []string
	// EgressPeers holds the lab Dex, which validates people's tokens inside
	// the cluster.
	EgressPeers []vmManagerEgressPeer
	// PrivateCIDRs holds the guest image registry's address on the kind
	// network while the guest image is a local build the pod's init
	// container pulls from it.
	PrivateCIDRs []string
}

// vmManagerNetworkPolicyFor is the block for this lab. registryIP is the
// guest image registry's address on the kind network, empty when the guest
// image is the release's.
func vmManagerNetworkPolicyFor(cfg *config.Config, registryIP string) *vmManagerNetworkPolicy {
	p := &vmManagerNetworkPolicy{
		IngressPods: []podLabel{{Key: appNameLabel, Value: componentMuster}, vmManagerProbeLabel},
		EgressPeers: []vmManagerEgressPeer{{Namespace: dexNamespace, Label: podLabel{Key: "app", Value: "dex"}, Ports: []int{dexPodPort}}},
	}
	if cfg.Platform.Observability {
		p.IngressNamespaces = []string{observabilityNamespace}
	}
	if registryIP != "" {
		p.PrivateCIDRs = []string{registryIP + "/32"}
	}
	return p
}

// vmManagerGuestRegistryIP is the guest image registry's address on the kind
// network, the one the vm-manager pod's init container reaches it at.
func vmManagerGuestRegistryIP(cfg *config.Config) (string, error) {
	out, err := outputQuiet(dockerBin, "inspect", "-f", `{{with index .NetworkSettings.Networks "`+kindDockerNetwork+`"}}{{.IPAddress}}{{end}}`, guestRegistryName(cfg))
	ip := firstIPv4(out)
	if err != nil || ip == "" {
		return "", fmt.Errorf("the guest image registry %s has no address on network %s (%q): %v", guestRegistryName(cfg), kindDockerNetwork, strings.TrimSpace(out), err)
	}
	return ip, nil
}

// vmManagerTakesPolicyPeers reports whether the vm-manager chart the lab
// installs takes the policy's peers: its component release is rendered once
// more, at the version it resolves to, with the probe pods as an ingress
// peer, and takes them when the render passes and its NetworkPolicy admits
// them. A chart from before the always-on policy refuses networkPolicy
// .ingressPods (its block is closed) or renders no policy.
func vmManagerTakesPolicyPeers(cfg *config.Config, roster *platformRoster) (bool, error) {
	i := slices.IndexFunc(roster.releases, func(rel fluxRelease) bool { return rel.Name == vmManagerMCPServer })
	if i < 0 {
		return false, nil
	}
	probe := roster.releases[i]
	values, err := withVMManagerIngressPod(probe.Values, vmManagerProbeLabel)
	if err != nil {
		return false, fmt.Errorf("the %s release's values: %w", vmManagerMCPServer, err)
	}
	probe.Values = values
	var rendered string
	err = retryUnreachable("rendering "+vmManagerMCPServer+" with networkPolicy.ingressPods", func() (err error) {
		rendered, _, err = renderFluxRelease(probe, componentAPIVersions(cfg))
		return err
	})
	var rejection *schemaRejection
	if errors.As(err, &rejection) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return renderedPolicyAdmitsPod(rendered, vmManagerProbeLabel)
}

// withVMManagerIngressPod is a release's inlined values with networkPolicy
// .ingressPods holding one pod selector.
func withVMManagerIngressPod(raw []byte, l podLabel) ([]byte, error) {
	vals, err := helmValues(raw)
	if err != nil {
		return nil, err
	}
	np, _ := vals["networkPolicy"].(map[string]any)
	if np == nil {
		np = map[string]any{}
	}
	np["ingressPods"] = []any{map[string]any{l.Key: l.Value}}
	vals["networkPolicy"] = np
	return yaml.Marshal(vals)
}

// renderedPolicyAdmitsPod reports whether a NetworkPolicy of the render
// admits pods carrying l from its own namespace.
func renderedPolicyAdmitsPod(rendered string, l podLabel) (bool, error) {
	docs, err := renderedDocs(rendered, "NetworkPolicy")
	if err != nil {
		return false, err
	}
	for _, doc := range docs {
		var np networkingv1.NetworkPolicy
		if err := json.Unmarshal(doc, &np); err != nil {
			return false, fmt.Errorf("a NetworkPolicy of the %s render: %w", vmManagerMCPServer, err)
		}
		for _, rule := range np.Spec.Ingress {
			for _, peer := range rule.From {
				if peer.PodSelector != nil && peer.NamespaceSelector == nil && peer.PodSelector.MatchLabels[l.Key] == l.Value {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
