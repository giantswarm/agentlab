package lab

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"

	"github.com/giantswarm/agentlab/internal/config"
)

// The klaus-gateway wiring (platform.klausGateway in agentlab.yaml):
// Swarmgeist (github.com/giantswarm/klaus-gateway), the fleet's Slack bridge,
// runs as the meta chart's in-cluster component — components.klaus-gateway,
// turned on by the lab's values template — the way every installation runs
// it, next to the host-mode gateway `agentlab klaus-gateway-test` starts for
// the public leg (klausgatewaytest.go). The component's values are the
// installation's shape on a kind cluster:
//
//   - a2a on the in-cluster controller target: the agentgateway data-plane
//     Service over plaintext h2c (the JWT policy validates the forwarded
//     token there), AgentTemplates from the kagent namespace, the proof's
//     fixture as the default agent (the Slack adapter refuses to start
//     without one; the name is resolved on a turn, never at start) — but
//     neither the namespace nor the default agent on a lab whose overlays
//     turn on the change-over to public-agents (PlatformChangeOver below);
//   - the Slack adapter — the gateway's only channel — in events mode on a
//     placeholder credentials Secret, its Web API base patched to the lab's
//     Service in front of the proof's fake Slack Web API (the chart has no
//     value for it; postrenderers.go): events mode makes no outbound call at
//     start, and no workspace ever answers;
//   - OBO with the link store in a Kubernetes Secret (obo.store: secret, the
//     store the fleet runs since klaus-gateway 1.3.0): the chart renders the
//     empty link Secret with a Role scoped to it by resourceNames, and the
//     lab pre-creates the keys Secret the chart mounts (obo.existingSecret)
//     — generated once and then left alone, because rotating store-key would
//     orphan every sealed link;
//   - the ServiceMonitor following platform.observability (the chart's
//     default `true` fails the HelmRelease on a lab without the Prometheus
//     Operator); the chart's edge route for the channels stays off — the
//     public leg is the host-mode proof's;
//   - the egress refusal notices, which the chart runs where Slack, kagent
//     and Substrate are (agent-platform 4.154.0 and later), the egress read
//     every 10s for the proof's refusal step (klausgatewaytest_refusal.go);
//   - the lab CA trusted for muster: the component dials muster's public URL
//     (obo.musterUrl) — agent-manager's MCP tools for every Session it
//     starts, the workspace listing, the OBO discovery — and inside the pod
//     that is the edge, whose certificate the lab CA signs. The chart has no
//     CA value outside A2A, so the lab mounts its trust bundle (Secret
//     labCASecret, which muster and the portal trust too) and names it as
//     SSL_CERT_FILE, the system roots Go reads; the image's own roots stay,
//     read from its certificate directory regardless (postrenderers.go).
//
// A build of the checkout swaps in through the dev-image loop
// (platform.devImages.klaus-gateway, devimages.go). What the wiring proves is
// the component half of `agentlab klaus-gateway-test`.

// klausGatewayComponent is the meta chart's component name — also the
// HelmRelease, the Deployment, its container, the Service and the
// ServiceAccount the chart renders under it (fullnameOverride is unset).
const klausGatewayComponent = "klaus-gateway"

// klausGatewayInClusterTarget is the kagent controller's gRPC target as the
// component dials it: the agentgateway data-plane Service in the platform
// namespace, plaintext h2c, the chart's own default for the lab's layout.
const klausGatewayInClusterTarget = "grpc://agentgateway." + platformNamespace + ".svc.cluster.local:8080"

// The two Secrets the lab creates for the component in the platform
// namespace, and their keys as the chart mounts them.
const (
	// klausGatewaySlackPlaceholder carries the Slack adapter's credentials
	// (slack.secretName): placeholders no workspace answers. Neither value
	// is shaped like a Slack credential (no Slack token prefix), so a secret
	// scanner reading this file or the Secret sees a placeholder, not a key.
	klausGatewaySlackPlaceholder = "agentlab-klaus-gateway-slack"
	slackBotTokenKey             = "bot-token"
	slackSigningSecretKey        = "signing-secret"
	slackBotPlaceholder          = "agentlab-placeholder-bot-token"
	slackSigningPlaceholder      = "agentlab-placeholder-signing-secret"
	// klausGatewayOBOKeys carries the OBO keys (obo.existingSecret): the
	// HMAC key signing link state and the AES-256 key sealing the links.
	klausGatewayOBOKeys = "agentlab-klaus-gateway-obo"
	oboStateKeyKey      = "state-key"
	oboStoreKeyKey      = "store-key"
)

// The component's Slack Web API: the selector-less Service
// klausGatewaySlackAPIService, which `agentlab klaus-gateway-test` points at
// its fake's container on the kind network (pointFakeSlackService) while it
// runs. Outside a
// proof nothing answers behind it, and nothing calls it: the Events API
// adapter calls the Web API only for a Slack event, and the proof is the
// only one sending those.
const (
	klausGatewaySlackAPIService = "agentlab-slack-api"
	slackAPIBaseEnv             = "KLAUS_GATEWAY_SLACK_API_BASE"
	klausGatewaySlackAPIHost    = "http://" + klausGatewaySlackAPIService + "." + platformNamespace + ".svc.cluster.local"
	klausGatewaySlackAPIBase    = klausGatewaySlackAPIHost + slackAPIPath
)

// The component's trust of the lab CA: the volume of Secret labCASecret,
// mounted read-only, and the variable naming its bundle as the system roots.
const (
	klausGatewayLabCAVolume = "lab-ca"
	klausGatewayLabCADir    = "/etc/klaus-gateway/lab-ca"
	klausGatewayLabCAFile   = klausGatewayLabCADir + "/" + caCertKey
	sslCertFileEnv          = "SSL_CERT_FILE"
)

// fakeSlackForPods points the component's Slack Web API Service at the fake's
// container (fakecontainer.go). The returned func removes the Service.
func fakeSlackForPods(cfg *config.Config, ip string, port int) (func(), error) {
	return fakeServiceForPods(cfg, klausGatewaySlackAPIService, "the fake Slack Web API", ip, port, fakeServicePort, klausGatewaySlackAPIHost+slackHealthPath)
}

// klausGatewayLinksSecret is the chart's link Secret of the Secret backend
// (`<release>-obo-links`, rendered empty with helm.sh/resource-policy: keep)
// and the name of the Role and RoleBinding granting the gateway get/update/
// patch on exactly that Secret.
const klausGatewayLinksSecret = klausGatewayComponent + "-obo-links"

// klausGatewayValues is what the values template's `klausGateway:` block
// needs beyond the config: the names above and the URLs the component is
// configured with.
type klausGatewayValues struct {
	// A2ATarget is klausGatewayInClusterTarget; AgentNamespace the namespace
	// whose AgentTemplates the component serves (kagent).
	A2ATarget      string
	AgentNamespace string
	// DefaultAgent is the AgentTemplate a channel turn runs on when it names
	// none: the proof's fixture (klausgatewaytest.go), which exists while
	// the proof runs. The template writes neither AgentNamespace nor
	// DefaultAgent under the change-over (PlatformChangeOver).
	DefaultAgent string
	// SlackSecret and KeysSecret are the two Secrets above.
	SlackSecret string
	KeysSecret  string
	// MusterURL is muster's public URL: the MCP endpoint of agent-manager's
	// tools every Session starts through, verified with the lab CA (the
	// header), and the OBO authorization server the linker discovers lazily
	// (RFC 8414) on the first link (`klaus-gateway-test --part refresh`).
	MusterURL string
	// CallbackBaseURL is the component's public base URL as the OBO redirect
	// URI and CIMD client_id derive from it: https:// and OBOHost, without a
	// port, whatever platform.gatewayPort is. The connectivity chart derives
	// the hostname of the OBO HTTPRoute it renders on the edge from this
	// value, and a Gateway API hostname cannot carry a port; the route
	// matches the Host header's name part either way.
	CallbackBaseURL string
	// OBOHost is the agentgateway hostname the component's CIMD document
	// and OBO callback are served on. In-cluster it resolves to the edge's
	// cluster IP, so muster's OAuth server lists it as the one CIMD host
	// allowed a private address and accepts private redirect URIs
	// (agent-platform-values.yaml.tmpl, HACKS.md U43).
	OBOHost string
}

// klausGatewayValuesFor is the `klausGateway:` block's data for this lab.
func klausGatewayValuesFor(cfg *config.Config) klausGatewayValues {
	return klausGatewayValues{
		A2ATarget:       klausGatewayInClusterTarget,
		AgentNamespace:  kagentNamespace,
		DefaultAgent:    klausGatewayTestAgent,
		SlackSecret:     klausGatewaySlackPlaceholder,
		KeysSecret:      klausGatewayOBOKeys,
		MusterURL:       cfg.MusterBaseURL(),
		CallbackBaseURL: "https://" + klausGatewayOBOHost(cfg),
		OBOHost:         klausGatewayOBOHost(cfg),
	}
}

// changeOverPath is the meta chart's switch of the change-over to
// public-agents as the platform's shared place (giantswarm/giantswarm#39703).
var changeOverPath = []string{"platformPublicNamespace", "changeOver"}

// PlatformChangeOver says whether the lab's platform.valuesFiles, merged in
// order as `helm -f` merges them, turn on platformPublicNamespace.changeOver.
// The meta chart then sets klausGateway.a2a.namespace to public-agents, where
// Slack's bare agent names resolve, and fails the render on any other value;
// and it derives a2a.defaultAgent, public-agents/default-agent while the
// default agent is on (components.default-agent, on with kagent, muster and
// agent-manager). So the `klausGateway:` block writes neither key then. The
// values template asks it inside that block only, so no other render reads
// the overlays, and a render that turns the component on for itself
// (chartGatewayVersion) gets the same answer as the install.
func (t *tmplData) PlatformChangeOver() (bool, error) {
	if len(t.Platform.ValuesFiles) == 0 {
		return false, nil
	}
	values, err := helmValuesFiles(t.Platform.ValuesFiles...)
	if err != nil {
		return false, err
	}
	v, _ := lookupPath(values, changeOverPath)
	on, _ := v.(bool)
	return on, nil
}

// klausGatewayOBOHost is the hostname the component serves its OBO routes on
// through the edge: agentgateway.<domain>.
func klausGatewayOBOHost(cfg *config.Config) string {
	return "agentgateway." + cfg.Platform.Domain
}

// ensureKlausGatewaySecrets creates the component's two Secrets once: the
// placeholder Slack credentials, and the OBO keys — random, generated here,
// and never regenerated while the Secret exists (the store key seals every
// link in the link Secret; a new key would make them unreadable). Before the
// install: the chart mounts both without `optional`.
func ensureKlausGatewaySecrets(ctx context.Context) error {
	for _, s := range []struct {
		name string
		data map[string][]byte
		what string
	}{
		{klausGatewaySlackPlaceholder, map[string][]byte{
			slackBotTokenKey:      []byte(slackBotPlaceholder),
			slackSigningSecretKey: []byte(slackSigningPlaceholder),
		}, "the placeholder Slack credentials (no workspace answers them)"},
		{klausGatewayOBOKeys, map[string][]byte{
			oboStateKeyKey: []byte(randHex(32)),
			oboStoreKeyKey: []byte(randBase64(32)),
		}, "the OBO keys (state-key, store-key; kept as long as the Secret exists)"},
	} {
		exists, err := objectExists(ctx, gvrSecrets, platformNamespace, s.name)
		if err != nil {
			return err
		}
		if exists {
			note("%s already exists, leaving it alone", s.name)
			continue
		}
		if err := ensureSecret(platformNamespace, s.name, corev1.SecretTypeOpaque, s.data); err != nil {
			return err
		}
		note("created %s: %s", s.name, s.what)
	}
	return nil
}

// klausGatewayHint is the platform-up summary for the klaus-gateway wiring.
func klausGatewayHint(cfg *config.Config) string {
	if !cfg.KlausGatewayEnabled() {
		return "  klaus-gateway is not wired (platform.klausGateway in agentlab.yaml; `agentlab configure --klaus-gateway` turns it on)."
	}
	dev := ""
	if ref, ok := cfg.Platform.DevImages[klausGatewayComponent]; ok {
		dev = fmt.Sprintf(" running the dev image %s", ref)
	}
	return fmt.Sprintf("  klaus-gateway: Swarmgeist as the meta chart's component%s — A2A on %s,\n"+
		"  Slack on a placeholder Secret, the OBO link store in Secret %s. Proof: `agentlab klaus-gateway-test`.",
		dev, klausGatewayInClusterTarget, klausGatewayLinksSecret)
}
