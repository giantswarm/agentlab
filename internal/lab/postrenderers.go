package lab

import (
	"fmt"
	"iter"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/giantswarm/agentlab/internal/config"
)

// The lab's per-component patches, rendered into the agent-platform values
// as `components.<name>.postRenderers` (agent-platform-values.yaml.tmpl).
// The meta chart forwards the list verbatim to that component's HelmRelease,
// and the bundled helm-controller runs them as Kustomize post-renderers over
// the component chart's render — the same mechanism the fleet has for chart
// fixes, and the plain replacement for the post-renderer binary earlier
// agentlab versions wrapped around `helm install`. Every patch but 8 is a
// strategic merge on one named object, so a chart bump needs no hand-copying:
//
//  1. hostNetwork + dnsPolicy on the muster and backstage Deployments: both
//     must resolve the issuer URL to the Dex NodePort from inside the pod so
//     they can share ONE issuer URL with the browser on the host — the same
//     trick the kube-apiserver static pod uses. Not a chart value in either
//     chart. dnsPolicy ClusterFirstWithHostNet keeps cluster DNS, which the
//     CoreDNS rewrite needs to point *.<domain> at the edge Gateway.
//
//  2. One replica and maxSurge 0 on the same Deployments: hostNetwork means
//     the pod binds its port on the node, so a second pod on the single kind
//     node never starts — a chart's two-replica default (muster's HA shape)
//     would leave it Pending and the HelmRelease never Ready — and the
//     default rolling update deadlocks the same way: the new pod cannot
//     start until the old one releases the port. Old pod goes down first.
//     With platform.musterPodNetwork muster takes neither patch: it runs on
//     the pod network at two replicas (the values), and the dex-localhost
//     sidecar (patch 4) bridges the issuer for it as for the MCP servers.
//
//  3. A fixed nodePort on the kagent-ui Service: the values set
//     `ui.service.type: NodePort` (a chart value), but the chart's ui-service
//     template renders no `nodePort` field, so Kubernetes would pick a random
//     one — useless to kind's fixed extraPortMappings. Pinned to
//     config.KagentUINodePort, the containerPort side of the mapping that
//     publishes the UI on the host (HACKS.md U9).
//
//  4. A `dex-localhost` sidecar on every Deployment that carries the
//     platform's OAuth contract: the MCP servers that validate the user's
//     forwarded id_token themselves (mcp-kubernetes, the managers —
//     model-manager, agent-manager, vm-manager, cluster-manager — and the
//     lab's mcp-prometheus through its own HelmRelease) must reach the issuer
//     URL, https://localhost:<DexPort>/dex, but hostNetwork is not an option
//     — all of them listen on :8080 and would collide on the single kind
//     node. The sidecar (socat) listens on the pod's own loopback :<DexPort>
//     and forwards to the Dex Service, so `localhost` resolves inside the pod
//     exactly as on the host; Dex's certificate carries `localhost`, so TLS
//     verification against the lab CA holds. Which Deployments get it is a
//     rule over the component charts' renders, not a list: every Deployment
//     whose containers are told the lab Dex's localhost address
//     (dexLocalhostTargets) — so a component the chart turns on by default or
//     an overlay turns on is covered the day it appears. Only on a lab
//     whose cluster was created with the localhost issuer: under the domain
//     (IssuerUnderDomain) cluster DNS answers the issuer's name with Dex's
//     own Service and no sidecar is patched. Lab only (HACKS.md U13).
//
//  5. The dev images (platform.devImages): a kustomize image override to the
//     build on this host plus imagePullPolicy IfNotPresent on its container,
//     so the side-loaded image is used as is (backstage's chart pulls Always).
//     The name the override replaces is the component chart's, read from its
//     render (devimages.go) — the kagent controller's differs between the
//     lines — and an override that would match nothing in the render is an
//     error before the install, because kustomize drops it silently. A
//     target's patch lands on the release whose chart renders the Deployment:
//     the agentgateway controller's on the agentgateway component. The
//     workspace-manager's patch also hands its sync Jobs the same build
//     (syncImagePatch): their image comes from the manager, not from a
//     Deployment the override reaches. Two
//     targets are no post-renderer: the `harness` target, since the platform
//     Harness pins its image by digest through the connectivity values
//     (kagent.harness.image, the values template), served by the lab
//     registry; and the `agentgateway` target, the data-plane proxy, whose
//     Deployment the agentgateway controller creates at run time from the
//     image its chart hands it as registry, repository and tag — forwarded
//     through those values (agentgateway.proxy.image, agentgateway.go),
//     side-loaded like every Deployment target.
//
//  6. The Slack Web API base of the klaus-gateway component
//     (KLAUS_GATEWAY_SLACK_API_BASE, which the chart has no value for): the
//     selector-less Service `agentlab klaus-gateway-test` points at its fake
//     Slack Web API on this host while it runs, since no workspace answers
//     the lab (klausgateway.go). Lab only.
//
//  7. The lab CA in the klaus-gateway component (no chart value outside
//     A2A): Secret labCASecret mounted read-only and named as SSL_CERT_FILE,
//     so the component verifies muster's public URL, the edge the lab CA
//     signs, the way muster, the portal and workspace-manager trust it
//     (klausgateway.go).
//
//  8. No HSTS from the portal: Backstage's helmet sends
//     `Strict-Transport-Security: max-age=15552000; includeSubDomains` with no
//     setting to turn it off, and a browser that trusted one lab CA then pins
//     the hostname for 180 days — a lab recreated with a fresh CA, or another
//     lab on the same name, is refused with no way past the warning. A lab
//     edge on a machine-local CA has nothing HSTS protects, so the connectivity
//     chart's `backstage` HTTPRoute drops the header (a ResponseHeaderModifier
//     filter, JSON 6902: the route's rules are a list without merge keys).
//     Lab only.
//
//  9. IPv4 binds for every agentgateway the component charts run: the
//     edge's and the models Gateway's data planes, which the agentgateway
//     controller generates from the connectivity chart's
//     AgentgatewayParameters (rawConfig `config.enableIpv6: false`, merged
//     into the generated config file), and the data-plane containers the
//     component charts run themselves — Substrate's atenet router and egress
//     (IPV6_ENABLED=false on the container). agentgateway binds its
//     readiness, stats and listener wildcards on [::] unless told otherwise
//     (crates/agentgateway/src/config.rs at the agentgateway-upstream tag
//     v2.1.2: the switch is IPV6_ENABLED or config.enableIpv6, default
//     true), and on a host that boots with ipv6.disable=1 that socket cannot
//     be created: "readiness server starts — Address family not supported by
//     protocol (os error 97)" and a crash loop. Set on every host, not only
//     on those: the kind cluster is IPv4 single-stack (kind's default
//     ipFamily, kind-config.yaml.tmpl sets none), so Services, probes and the
//     edge NodePort reach the data plane over IPv4 whatever the host has, and
//     the setting's other effect — upstream names resolved to IPv4 only — is
//     what a pod without an IPv6 route can use anyway. Which objects get it
//     is a rule over the renders (agentgatewayIPv4Targets). Lab only.
//
// 10. The lab's peers of the agentgateway data plane while
//     platform.networkPolicy is on: two egress rules appended to the
//     connectivity chart's kubernetes-flavour data-plane policy (JSON 6902,
//     its egress is a list without merge keys). One to the lab Prometheus
//     on 9090, the backend of the lab's own edge route
//     (observability-route.yaml.tmpl), which an installation does not run
//     (lab only). One to the kagent controller on its API port, the
//     backend of the chart's controller route: the chart's cilium flavour
//     declares that egress (<release>-dataplane-to-kagent) and its
//     kubernetes flavour does not, so without it every call on the
//     controller route times out at the edge (HACKS.md U44). Each only
//     while its backend runs (observability, agents). And, with the
//     workspaces on, the chart's kubernetes-flavour Egress policy
//     <release>-kagent-controller-to-workspace-manager deleted ($patch:
//     delete): a plain Egress policy isolates the controller, and that
//     flavour declares none of the controller's other egress — DNS, its
//     Postgres, the apiserver, Substrate (HACKS.md U45).
//
// 11. The lab Dex as a peer of every egress policy, while
//     platform.networkPolicy is on: the pods that validate people's tokens
//     dial the issuer inside the cluster (the dex-localhost sidecar, or
//     cluster DNS under the domain), on a private address an
//     installation's policies never name — its issuer is reached through
//     the world rule. Every NetworkPolicy of the component renders that
//     isolates such a pod's egress gains one rule to the dex namespace on
//     Dex's port (JSON 6902). Which policies is a rule over the renders
//     (dexEgressPolicies, networkpolicy.go). Lab only.
//
// The values-side shape is Flux's: `postRenderers: [{kustomize: {patches:
// [{target, patch}], images: [{name, newName, newTag}]}}]`.

// hstsHeader is the response header patch 8 removes at the edge.
const hstsHeader = "Strict-Transport-Security"

// dexLocalhostImage is the socat image of the sidecar (side-loaded like every
// other lab image): the gsoci mirror of alpine/socat.
const dexLocalhostImage = "gsoci.azurecr.io/giantswarm/socat:1.7.4.4"

// dexLocalhostContainer is the sidecar's name; a strategic merge keys
// containers by name, so a re-render replaces it in place.
const dexLocalhostContainer = "dex-localhost"

// dexLocalhostAnnotation, on a Deployment or its pod template, overrides the
// sidecar rule (dexLocalhostKey) for that Deployment: "false" keeps the
// sidecar off one the rule would select, "true" puts it on one the rule
// would skip — a server that dials the issuer through a name the rule does
// not know. Any other value is an error.
const dexLocalhostAnnotation = "agentlab.giantswarm.io/dex-localhost"

// dexDialNames are the names — of an environment variable, or of an argument
// in its variable spelling (flagVariable: `--dex-issuer-url` is
// DEX_ISSUER_URL) — through which the platform's OAuth resource servers are
// told the issuer they dial for OIDC discovery and the JWKS: the managers'
// `--dex-issuer-url`, the mcp-oauth servers' DEX_ISSUER_URL (mcp-prometheus)
// and OAUTH_DEX_ISSUER_URL (the servers on mcp-oauth's oauthconfig,
// mcp-kubernetes), oauth2-proxy's OIDC_ISSUER_URL (the kagent UI). A variable
// that carries the address as an identity only — the authorization server a
// resource server names in its RFC 9728 metadata and keys grants by
// (OAUTH_AUTHORIZATION_SERVER), an issuer a token is checked against — is
// never dialed and selects nothing, whatever its value.
var dexDialNames = []string{dexIssuerURLVar, oauthDexIssuerURLVar, oidcIssuerURLVar}

// dexIssuerURLVar is the mcp-oauth resource servers' issuer variable, and
// the managers' `--dex-issuer-url` in its variable spelling;
// oauthDexIssuerURLVar is the issuer variable of mcp-oauth's oauthconfig;
// oidcIssuerURLVar is oauth2-proxy's.
const (
	dexIssuerURLVar      = "DEX_ISSUER_URL"
	oauthDexIssuerURLVar = "OAUTH_DEX_ISSUER_URL"
	oidcIssuerURLVar     = "OIDC_ISSUER_URL"
)

// dexLocalhostTarget is one Deployment the sidecar rule selected and the key
// it selected it by: the dial argument or variable as the Deployment spells
// it, or the annotation.
type dexLocalhostTarget struct {
	deployment, key string
}

// dexServiceAddr is the lab Dex behind its ClusterIP Service (dex.yaml.tmpl):
// the same HTTPS endpoint the NodePort publishes on the host.
const dexServiceAddr = dexServiceHost + ":5556"

// dexServiceHost is the Dex Service's in-cluster name, one the lab-CA leaf
// carries (dexSANNames).
const dexServiceHost = "dex.dex.svc.cluster.local"

// The target selector keys and kinds of the patches below.
const (
	kindKey                    = "kind"
	kindDeployment             = "Deployment"
	kindService                = "Service"
	kindConfigMap              = "ConfigMap"
	kindHTTPRoute              = "HTTPRoute"
	kindAgentgatewayParameters = "AgentgatewayParameters"
	kindNetworkPolicy          = "NetworkPolicy"
)

// dataplanePolicy is the connectivity chart's kubernetes-flavour policy of
// the agentgateway data plane, the object patch 10 appends to.
const dataplanePolicy = config.ConnectivityChartName + "-dataplane"

// kagentControllerPort is the kagent controller's API port, the backend of
// the connectivity chart's controller route.
const kagentControllerPort = 8083

// kagentControllerSelector is the kagent controller's pods as the
// connectivity chart's policies select them.
var kagentControllerSelector = map[string]string{"app.kubernetes.io/name": componentKagent, "app.kubernetes.io/component": controllerName}

// controllerName is what the kagent and agentgateway charts call their
// controllers: the container's name, and the kagent pods' component label.
const controllerName = "controller"

// prometheusPort is the lab Prometheus's port behind prometheus-operated.
const prometheusPort = 9090

// agentgatewayImage is the last path segment of the agentgateway data-plane
// image (gsoci.azurecr.io/giantswarm/agentgateway-upstream/agentgateway);
// the controller's is `controller`.
const agentgatewayImage = "agentgateway"

// agentgatewayIPv6Var is agentgateway's IPv6 switch as an environment
// variable (patch 9), agentgatewayIPv6Off the value patch 9 sets.
const (
	agentgatewayIPv6Var = "IPV6_ENABLED"
	agentgatewayIPv6Off = "false"
)

// agentgatewayTarget is one object patch 9 selected: an
// AgentgatewayParameters, or a container of a Deployment that runs the
// agentgateway image.
type agentgatewayTarget struct {
	kind, name, container string
}

// kustomizePatch is one Flux postRenderers kustomize patch: a strategic merge
// (or JSON 6902) patch and the object it targets.
type kustomizePatch struct {
	Target map[string]string `yaml:"target"`
	Patch  literalYAML       `yaml:"patch"`
}

// literalYAML is a multi-line string that marshals in YAML's literal block
// style (`patch: |`), so the rendered values file reads as the manifest it
// carries rather than one escaped line.
type literalYAML string

func (l literalYAML) MarshalYAML() (any, error) {
	return &yaml.Node{Kind: yaml.ScalarNode, Style: yaml.LiteralStyle, Value: string(l)}, nil
}

// kustomizeImage is one Flux postRenderers kustomize image override.
type kustomizeImage struct {
	Name    string `yaml:"name"`
	NewName string `yaml:"newName,omitempty"`
	NewTag  string `yaml:"newTag,omitempty"`
	Digest  string `yaml:"digest,omitempty"`
}

// postRenderer is one entry of a HelmRelease's postRenderers list.
type postRenderer struct {
	Kustomize struct {
		Patches []kustomizePatch `yaml:"patches,omitempty"`
		Images  []kustomizeImage `yaml:"images,omitempty"`
	} `yaml:"kustomize"`
}

// devImageTarget is what the dev-image swap of one Deployment target has to
// know about the component chart's render: the Deployment/container whose
// image it replaces and whose pull policy it relaxes, and the image name the
// chart renders there when the render itself cannot be asked (`agentlab
// render`, a component chart that failed to render) — what kustomize matches
// on (the name without tag). `agentlab platform` resolves the live name from
// the render instead (resolveDevImageNames). release names the component
// whose chart renders the Deployment — whose render the name is read off and
// whose postRenderers carry the patch — when it is not the target's own key.
type devImageTarget struct {
	deployment, container, image string
	release                      string
	// labOwned marks a release the lab renders itself rather than a meta
	// chart component (mcp-prometheus.yaml.tmpl): its swap rides that
	// template's postRenderers (mcpPrometheusPostRenderers), not the values.
	labOwned bool
}

// releaseOf is the component release a target's patch lands on: the named
// one, else the target's own key.
func (t devImageTarget) releaseOf(target string) string {
	if t.release != "" {
		return t.release
	}
	return target
}

// devImageTargets maps the Deployment targets of the DevImageComponents to
// their chart render. The fallback names are the charts' at global.registry
// gsoci.azurecr.io; the kagent controller's is the 3.x wrapper's — the kagent
// line publishes it under its own path,
// gsoci.azurecr.io/giantswarm/kagent/controller, which the render says.
var devImageTargets = map[string]devImageTarget{
	componentMuster:        {deployment: componentMuster, container: componentMuster, image: "gsoci.azurecr.io/giantswarm/muster"},
	componentBackstage:     {deployment: componentBackstage, container: componentBackstage, image: "gsoci.azurecr.io/giantswarm/backstage"},
	componentKagent:        {deployment: "kagent-controller", container: controllerName, image: "gsoci.azurecr.io/giantswarm/kagent-controller"},
	componentMCPKubernetes: {deployment: componentMCPKubernetes, container: componentMCPKubernetes, image: "gsoci.azurecr.io/giantswarm/mcp-kubernetes"},
	modelManagerMCPServer:  {deployment: modelManagerMCPServer, container: modelManagerMCPServer, image: "gsoci.azurecr.io/giantswarm/model-manager"},
	agentManagerMCPServer:  {deployment: agentManagerMCPServer, container: agentManagerMCPServer, image: "gsoci.azurecr.io/giantswarm/agent-manager"},
	vmManagerMCPServer:     {deployment: vmManagerMCPServer, container: vmManagerMCPServer, image: "gsoci.azurecr.io/giantswarm/vm-manager"},
	klausGatewayComponent:  {deployment: klausGatewayComponent, container: klausGatewayComponent, image: "gsoci.azurecr.io/giantswarm/klaus-gateway"},
	clusterManager:         {deployment: clusterManager, container: clusterManager, image: "gsoci.azurecr.io/giantswarm/cluster-manager"},
	workspaceManager:       {deployment: workspaceManager, container: workspaceManager, image: "gsoci.azurecr.io/giantswarm/workspace-manager"},
	// The agentgateway controller is the one Deployment its component's
	// chart renders; the proxy is the controller's (agentgateway.go).
	config.DevImageAgentgatewayController: {deployment: config.DevImageAgentgatewayController, container: controllerName, image: "gsoci.azurecr.io/giantswarm/agentgateway-upstream/controller", release: agentgatewayComponent},
	// Substrate's API server, where the ActorTemplate reconciler takes the
	// golden snapshots, rides the substrate component's postRenderers.
	config.DevImageSubstrateAPI: {deployment: substrateAPIDeployment, container: substrateAPIDeployment, image: "gsoci.azurecr.io/giantswarm/substrate/ateapi", release: substrateRelease},
	// The lab's own mcp-prometheus release, outside the meta chart.
	config.DevImageMCPPrometheus: {deployment: mcpPrometheusRelease, container: mcpPrometheusRelease, image: "gsoci.azurecr.io/giantswarm/mcp-prometheus", labOwned: true},
}

// defaultDevImageNames is the image name per configured Deployment target as
// the table above has it — the names a render without a cluster uses.
func defaultDevImageNames(cfg *config.Config) map[string]string {
	names := map[string]string{}
	for component := range cfg.Platform.DevImages {
		if target, ok := devImageTargets[component]; ok {
			names[component] = target.image
		}
	}
	return names
}

// hostNetworkPatch is patch 1+2 for a Deployment.
func hostNetworkPatch(deployment string) kustomizePatch {
	return kustomizePatch{
		Target: map[string]string{kindKey: kindDeployment, nameKey: deployment},
		Patch: literalYAML(fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
spec:
  replicas: 1
  strategy:
    type: RollingUpdate
    rollingUpdate:
      maxSurge: 0
      maxUnavailable: 1
  template:
    spec:
      hostNetwork: true
      dnsPolicy: ClusterFirstWithHostNet
`, deployment)),
	}
}

// dexLocalhostPatch is patch 4 for a Deployment: the forwarder as a native
// sidecar — an init container that restarts always, with a startup probe on
// its listen port — so the kubelet starts the server's own container only once
// the forwarder listens (a server dialing the issuer at start would otherwise
// be refused and restart once). Where the pod has an IPv6 stack, an IPv6
// wildcard listener is dual-stack on Linux (bindv6only=0), so both [::1] —
// which Go dials first for localhost — and 127.0.0.1 answer. On a host that
// boots with ipv6.disable=1 no pod has one: the IPv6 socket cannot be created
// at all (EAFNOSUPPORT) and the sidecar would crash-loop, so the listener is
// IPv4 there — localhost then resolves to 127.0.0.1 alone. The pod's own
// /proc/net/if_inet6 is what tells the two apart (the kernel creates it with
// the IPv6 stack); the image's alpine shell picks the listener
// (dexLocalhostListen). Its securityContext meets PodSecurity `restricted`
// (no privilege escalation, every capability dropped, the runtime's seccomp
// profile): socat listens on an unprivileged port and needs none of them, and
// the user it runs as is the pod's, which the component chart sets.
func dexLocalhostPatch(deployment string, dexPort int) kustomizePatch {
	return kustomizePatch{
		Target: map[string]string{kindKey: kindDeployment, nameKey: deployment},
		Patch: literalYAML(fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
spec:
  template:
    spec:
      initContainers:
        - name: %s
          image: %s
          restartPolicy: Always
          command: [/bin/sh, -c]
          args:
            - %q
          startupProbe:
            tcpSocket:
              port: %d
            periodSeconds: 1
            failureThreshold: 30
          securityContext:
            allowPrivilegeEscalation: false
            capabilities:
              drop:
                - ALL
            seccompProfile:
              type: RuntimeDefault
          resources:
            requests:
              cpu: 5m
              memory: 16Mi
`, deployment, dexLocalhostContainer, dexLocalhostImage, dexLocalhostListen(dexPort), dexPort)),
	}
}

// dexLocalhostListen is the sidecar's shell line: socat on the IPv6 wildcard
// (dual-stack) where the pod has an IPv6 stack, else on the IPv4 one, both
// forwarding to the Dex Service.
func dexLocalhostListen(dexPort int) string {
	forward := fmt.Sprintf("fork,reuseaddr TCP:%s", dexServiceAddr)
	return fmt.Sprintf("if [ -e /proc/net/if_inet6 ]; then exec socat TCP6-LISTEN:%[1]d,%[2]s; fi; exec socat TCP4-LISTEN:%[1]d,%[2]s", dexPort, forward)
}

// agentgatewayIPv4Patch is patch 9 for one target. An AgentgatewayParameters
// is a custom resource, so kustomize merges the patch as a JSON merge patch:
// rawConfig is a map and merges key by key with whatever the chart sets
// there. A Deployment's container env merges by name.
func agentgatewayIPv4Patch(t agentgatewayTarget) kustomizePatch {
	target := map[string]string{kindKey: t.kind, nameKey: t.name}
	if t.kind == kindAgentgatewayParameters {
		return kustomizePatch{Target: target, Patch: literalYAML(fmt.Sprintf(`apiVersion: agentgateway.dev/v1alpha1
kind: %s
metadata:
  name: %s
spec:
  rawConfig:
    config:
      enableIpv6: false
`, t.kind, t.name))}
	}
	return kustomizePatch{Target: target, Patch: literalYAML(fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
spec:
  template:
    spec:
      containers:
        - name: %s
          env:
            - name: %s
              value: %q
`, t.name, t.container, agentgatewayIPv6Var, agentgatewayIPv6Off))}
}

// agentgatewayIPv4Targets is the rule that picks patch 9's targets off the
// component renders (keyed by release name, platformImages): every
// AgentgatewayParameters, and every container of a Deployment that runs the
// agentgateway data-plane image. Keyed by component, each list in render
// order; a component without a target is absent.
func agentgatewayIPv4Targets(renders map[string]string) map[string][]agentgatewayTarget {
	targets := map[string][]agentgatewayTarget{}
	for component, rendered := range renders {
		for _, o := range renderedObjects(rendered, kindAgentgatewayParameters) {
			targets[component] = append(targets[component], agentgatewayTarget{kind: kindAgentgatewayParameters, name: o.Metadata.Name})
		}
		for _, d := range renderedDeployments(rendered) {
			for _, c := range d.Spec.Template.Spec.Containers {
				if path.Base(imageName(c.Image)) == agentgatewayImage {
					targets[component] = append(targets[component], agentgatewayTarget{kind: kindDeployment, name: d.Metadata.Name, container: c.Name})
				}
			}
		}
	}
	return targets
}

// kagentUINodePortPatch is patch 3. A Service's ports list merges by BOTH
// `port` and `protocol` (the list's map keys in the Kubernetes schema), so
// the entry restates the chart's port (8080) and protocol (TCP) next to the
// port name: an entry without the protocol matches nothing and kustomize
// drops it silently (seen on the first lab run — the Service came up on a
// random NodePort). A chart that moved the UI port would render a second `ui`
// entry and the apiserver would reject the Service — loud, rather than a
// silently random NodePort.
func kagentUINodePortPatch() kustomizePatch {
	return kustomizePatch{
		Target: map[string]string{kindKey: kindService, nameKey: "kagent-ui"},
		Patch: literalYAML(fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: kagent-ui
spec:
  ports:
    - name: ui
      port: 8080
      protocol: TCP
      nodePort: %d
`, config.KagentUINodePort)),
	}
}

// pullPolicyPatch is patch 5's second half: the container of a dev image
// takes the side-loaded copy as is.
func pullPolicyPatch(target devImageTarget) kustomizePatch {
	return kustomizePatch{
		Target: map[string]string{kindKey: kindDeployment, nameKey: target.deployment},
		Patch: literalYAML(fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
spec:
  template:
    spec:
      containers:
        - name: %s
          imagePullPolicy: IfNotPresent
`, target.deployment, target.container)),
	}
}

// The workspace-manager's sync image (`--sync-image` and its pull policy, in
// their variable spelling): the image the manager's sync Jobs run. The
// chart's Job template lives in a ConfigMap, which the dev image override
// does not reach, so without them the Jobs keep the chart's image.
const (
	syncImageEnv           = "WORKSPACE_MANAGER_SYNC_IMAGE"
	syncImagePullPolicyEnv = "WORKSPACE_MANAGER_SYNC_IMAGE_PULL_POLICY"
)

// syncImagePatch is patch 5's third half for the workspace-manager target:
// the manager hands its sync Jobs the dev image it runs itself (labImageRef,
// the ref its pod names), taken as side-loaded, so one build serves both.
func syncImagePatch(target devImageTarget, ref string) kustomizePatch {
	return kustomizePatch{
		Target: map[string]string{kindKey: kindDeployment, nameKey: target.deployment},
		Patch: literalYAML(fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
spec:
  template:
    spec:
      containers:
        - name: %s
          env:
            - name: %s
              value: %s
            - name: %s
              value: IfNotPresent
`, target.deployment, target.container, syncImageEnv, labImageRef(ref), syncImagePullPolicyEnv)),
	}
}

// slackAPIPatch is patch 6: the component's Slack Web API is the lab's
// Service in front of the proof's fake.
func slackAPIPatch() kustomizePatch {
	return kustomizePatch{
		Target: map[string]string{kindKey: kindDeployment, nameKey: klausGatewayComponent},
		Patch: literalYAML(fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
spec:
  template:
    spec:
      containers:
        - name: %[1]s
          env:
            - name: %[2]s
              value: %[3]s
`, klausGatewayComponent, slackAPIBaseEnv, klausGatewaySlackAPIBase)),
	}
}

// labCAPatch is patch 7: the component trusts the lab CA for muster.
func labCAPatch() kustomizePatch {
	return kustomizePatch{
		Target: map[string]string{kindKey: kindDeployment, nameKey: klausGatewayComponent},
		Patch: literalYAML(fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
spec:
  template:
    spec:
      containers:
        - name: %[1]s
          env:
            - name: %[2]s
              value: %[3]s
          volumeMounts:
            - name: %[4]s
              mountPath: %[5]s
              readOnly: true
      volumes:
        - name: %[4]s
          secret:
            secretName: %[6]s
            items:
              - key: %[7]s
                path: %[7]s
`, klausGatewayComponent, sslCertFileEnv, klausGatewayLabCAFile, klausGatewayLabCAVolume, klausGatewayLabCADir, labCASecret, caCertKey)),
	}
}

// noHSTSPatch is patch 8: the portal's route drops the HSTS header its
// backend sends. The chart's backstage route carries one rule; a second one
// would keep the header and fail backstage-test's check, not pass silently.
func noHSTSPatch() kustomizePatch {
	return kustomizePatch{
		Target: map[string]string{kindKey: kindHTTPRoute, nameKey: componentBackstage},
		Patch: literalYAML(fmt.Sprintf(`- op: add
  path: /spec/rules/0/filters
  value:
    - type: ResponseHeaderModifier
      responseHeaderModifier:
        remove:
          - %s
`, hstsHeader)),
	}
}

// dataplanePeersPatch is patch 10: the lab's egress peers of the data plane
// under platform.networkPolicy, nil when it has none.
func dataplanePeersPatch(cfg *config.Config) *kustomizePatch {
	var rules []string
	if cfg.Platform.Observability {
		rules = append(rules, egressRulePatch(observabilityNamespace, map[string]string{"app.kubernetes.io/name": "prometheus"}, prometheusPort))
	}
	if cfg.Platform.Agents {
		rules = append(rules, egressRulePatch(componentKagent, kagentControllerSelector, kagentControllerPort))
	}
	if !cfg.Platform.NetworkPolicy || len(rules) == 0 {
		return nil
	}
	return &kustomizePatch{
		Target: map[string]string{kindKey: kindNetworkPolicy, nameKey: dataplanePolicy},
		Patch:  literalYAML(strings.Join(rules, "")),
	}
}

// controllerToWorkspaceManagerPolicy is the connectivity chart's
// kubernetes-flavour Egress policy on the kagent controller that patch 10
// deletes (HACKS.md U45).
const controllerToWorkspaceManagerPolicy = config.ConnectivityChartName + "-kagent-controller-to-workspace-manager"

// networkPolicyStandIns is patch 10 on the connectivity render: the data
// plane's lab peers (dataplanePeersPatch) and, with the workspaces on, the
// deletion of the Egress policy that would isolate the kagent controller.
// None with platform.networkPolicy off.
func networkPolicyStandIns(cfg *config.Config) []kustomizePatch {
	var out []kustomizePatch
	if p := dataplanePeersPatch(cfg); p != nil {
		out = append(out, *p)
	}
	if cfg.Platform.NetworkPolicy && cfg.Platform.Agents && cfg.WorkspacesEnabled() {
		out = append(out, kustomizePatch{
			Target: map[string]string{kindKey: kindNetworkPolicy, nameKey: controllerToWorkspaceManagerPolicy},
			Patch: literalYAML(fmt.Sprintf(`apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: %s
  namespace: %s
$patch: delete
`, controllerToWorkspaceManagerPolicy, componentKagent)),
		})
	}
	return out
}

// egressRulePatch is one JSON 6902 operation appending an egress rule to
// the pods matchLabels selects in namespace on port.
func egressRulePatch(namespace string, matchLabels map[string]string, port int) string {
	var labels strings.Builder
	for _, k := range slices.Sorted(maps.Keys(matchLabels)) {
		fmt.Fprintf(&labels, "\n              %s: %s", k, matchLabels[k])
	}
	return fmt.Sprintf(`- op: add
  path: /spec/egress/-
  value:
    to:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: %s
        podSelector:
          matchLabels:%s
    ports:
      - port: %d
        protocol: TCP
`, namespace, labels.String(), port)
}

// mcpPrometheusPostRenderers is the postRenderers list of the release the lab
// renders itself (mcp-prometheus.yaml.tmpl): the dex-localhost sidecar while
// the issuer is spelled localhost, and the platform.devImages.mcp-prometheus
// swap under the image name the chart renders (imageNames, as for the meta
// chart's components). Empty when neither applies.
func mcpPrometheusPostRenderers(cfg *config.Config, imageNames map[string]string) []postRenderer {
	var pr postRenderer
	if dexLocalhostBridged(cfg) {
		pr.Kustomize.Patches = append(pr.Kustomize.Patches, dexLocalhostPatch(mcpPrometheusRelease, cfg.DexPort))
	}
	if ref, ok := cfg.Platform.DevImages[config.DevImageMCPPrometheus]; ok && imageNames[config.DevImageMCPPrometheus] != "" {
		target := devImageTargets[config.DevImageMCPPrometheus]
		pr.Kustomize.Images = []kustomizeImage{devImageOverride(imageNames[config.DevImageMCPPrometheus], ref)}
		pr.Kustomize.Patches = append(pr.Kustomize.Patches, pullPolicyPatch(target))
	}
	if len(pr.Kustomize.Patches) == 0 {
		return nil
	}
	return []postRenderer{pr}
}

// hostNetworkComponents are the components whose Deployment the lab puts on
// the host network (patch 1+2): they reach the issuer URL as the host does
// and are no sidecar targets. muster is among them unless it runs on the pod
// network (platform.musterPodNetwork), where it takes the sidecar instead
// (musterSidecar).
func hostNetworkComponents(cfg *config.Config) []string {
	if cfg.Platform.MusterPodNetwork {
		return []string{componentBackstage}
	}
	return []string{componentMuster, componentBackstage}
}

// musterSidecar reports whether muster's Deployment gets the dex-localhost
// sidecar: on the pod network while the issuer is spelled localhost. The
// rule over the renders cannot select it — muster reads the issuer from its
// ConfigMap, through no name it dials it by — so it is named here.
func musterSidecar(cfg *config.Config) bool {
	return cfg.Platform.MusterPodNetwork && dexLocalhostBridged(cfg)
}

// dexLocalhostAddr is the lab Dex as the pods are told it — the host:port of
// the issuer URL (config.Issuer) — the address the sidecar answers on.
func dexLocalhostAddr(cfg *config.Config) string {
	return fmt.Sprintf("%s:%d", cfg.DexHost(), cfg.DexPort)
}

// dexLocalhostBridged reports whether pods reach the issuer through the
// sidecar: only while it is spelled localhost, on a lab created before
// IssuerUnderDomain. Under the platform domain cluster DNS answers its name
// with Dex's own Service (coredns.yaml.tmpl), from every pod, and no sidecar
// is patched.
func dexLocalhostBridged(cfg *config.Config) bool { return !cfg.IssuerUnderDomain() }

// dexLocalhostTargets is the rule that picks the sidecar's targets (patch 4)
// off the component renders (keyed by release name, platformImages): every
// Deployment whose containers are told the lab Dex's localhost address
// through a name they dial it by (dexLocalhostKey) has to reach it from
// inside the pod. That is the platform's OAuth contract as a render shows it
// (global.identity forwarded into the pod by the chart), so a manager the
// chart adds is covered the day it is turned on, without a name here. The
// Deployments the lab puts on the host network (hostNetworkComponents) and
// any the chart already runs there reach the address as the host does and
// are left out. Keyed by component, the targets sorted by Deployment name; a
// component without a target is absent. An annotation the rule cannot read
// is the error.
func dexLocalhostTargets(cfg *config.Config, renders map[string]string) (map[string][]dexLocalhostTarget, error) {
	if !dexLocalhostBridged(cfg) {
		return map[string][]dexLocalhostTarget{}, nil
	}
	return dexDialers(cfg, renders)
}

// dexDialers is the rule of dexLocalhostTargets whatever the issuer's
// spelling: the Deployments of the renders that dial the lab Dex — through
// the sidecar while it is spelled localhost, through cluster DNS under the
// domain. The network policies' Dex peer (networkpolicy.go) is theirs
// in both.
func dexDialers(cfg *config.Config, renders map[string]string) (map[string][]dexLocalhostTarget, error) {
	addr := dexLocalhostAddr(cfg)
	targets := map[string][]dexLocalhostTarget{}
	for _, component := range slices.Sorted(maps.Keys(renders)) {
		if slices.Contains(hostNetworkComponents(cfg), component) {
			continue
		}
		for _, d := range renderedDeployments(renders[component]) {
			key, ok, err := dexLocalhostKey(addr, d.Spec.Template.Spec.HostNetwork, d.told(), d.Metadata.Annotations, d.Spec.Template.Metadata.Annotations)
			if err != nil {
				return nil, fmt.Errorf("the %s render's Deployment %s: %w", component, d.Metadata.Name, err)
			}
			if ok {
				targets[component] = append(targets[component], dexLocalhostTarget{deployment: d.Metadata.Name, key: key})
			}
		}
		slices.SortFunc(targets[component], func(a, b dexLocalhostTarget) int { return strings.Compare(a.deployment, b.deployment) })
	}
	return targets, nil
}

// dexLocalhostKey is the sidecar rule for one Deployment, the same over a
// render (dexLocalhostTargets) and a live object (platform-test's
// deploymentDexLocalhostKey): a pod off the host network whose containers
// are told the lab Dex's localhost address through a name they dial it by
// (dexDialNames) is a target, keyed by that argument or variable as the
// Deployment spells it; one told the address under any other name — an
// identity, never dialed — is not. The annotation (dexLocalhostAnnotation)
// on the Deployment or its pod template decides instead when it is there,
// and is the key of a target it selects. told yields the containers'
// arguments and environment variables as name/value pairs (toldArgs).
func dexLocalhostKey(addr string, hostNetwork bool, told iter.Seq2[string, string], annotations ...map[string]string) (string, bool, error) {
	if hostNetwork {
		return "", false, nil
	}
	for _, a := range annotations {
		raw, ok := a[dexLocalhostAnnotation]
		if !ok {
			continue
		}
		on, err := strconv.ParseBool(raw)
		if err != nil {
			return "", false, fmt.Errorf("annotation %s=%q is neither true nor false", dexLocalhostAnnotation, raw)
		}
		if on {
			return dexLocalhostAnnotation + "=" + raw, true, nil
		}
		return "", false, nil
	}
	for name, value := range told {
		if slices.Contains(dexDialNames, flagVariable(name)) && strings.Contains(value, addr) {
			return name, true, nil
		}
	}
	return "", false, nil
}

// flagVariable is an argument's flag name in the spelling of the environment
// variable it stands in for — `--dex-issuer-url` is DEX_ISSUER_URL; a
// variable's name is its own.
func flagVariable(name string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimLeft(name, "-"), "-", "_"))
}

// toldArgs yields a container's arguments as name/value pairs: `--name=value`
// split at its first `=`, a bare `--name` paired with the argument after it.
// It reports whether the yield ran to the end.
func toldArgs(args []string, yield func(string, string) bool) bool {
	for i, arg := range args {
		name, value, ok := strings.Cut(arg, "=")
		if !ok && i+1 < len(args) {
			value = args[i+1]
		}
		if !yield(name, value) {
			return false
		}
	}
	return true
}

// told yields every argument (toldArgs) and environment variable of the
// workload's containers as name/value pairs — what the sidecar rule reads.
func (w renderedWorkload) told() iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		for _, c := range w.Spec.Template.Spec.Containers {
			if !toldArgs(c.Args, yield) {
				return
			}
			for _, env := range c.Env {
				if !yield(env.Name, env.Value) {
					return
				}
			}
		}
	}
}

// componentPostRenderers renders the lab's postRenderers list per component
// as indented YAML, keyed by the agent-platform component name, for the
// values template. Components without a patch are absent. imageNames is the
// chart image name each configured Deployment target replaces (resolved from
// the render, or defaultDevImageNames); a configured target absent from it
// renders no override. sidecars is the sidecar's targets per component
// (dexLocalhostTargets) — nil in a render without the component charts
// (`agentlab render`, the values the roster is rendered from), which patches
// no sidecar: `agentlab platform` renders the values once more with them.
// gateways is patch 9's targets per component (agentgatewayIPv4Targets),
// dexPolicies patch 11's (dexEgressPolicies), both nil in the same renders.
func componentPostRenderers(cfg *config.Config, imageNames map[string]string, sidecars map[string][]dexLocalhostTarget, gateways map[string][]agentgatewayTarget, dexPolicies map[string][]dexEgressPolicy) (map[string]string, error) {
	patches := map[string][]kustomizePatch{
		componentKagent: {kagentUINodePortPatch()},
	}
	for _, component := range hostNetworkComponents(cfg) {
		patches[component] = []kustomizePatch{hostNetworkPatch(component)}
	}
	if musterSidecar(cfg) {
		patches[componentMuster] = append(patches[componentMuster], dexLocalhostPatch(componentMuster, cfg.DexPort))
	}
	if cfg.KlausGatewayEnabled() {
		patches[klausGatewayComponent] = append(patches[klausGatewayComponent], slackAPIPatch(), labCAPatch())
	}
	if cfg.Backstage.Enabled {
		patches[config.ConnectivityChartName] = []kustomizePatch{noHSTSPatch()}
	}
	if standIns := networkPolicyStandIns(cfg); len(standIns) > 0 {
		patches[config.ConnectivityChartName] = append(patches[config.ConnectivityChartName], standIns...)
	}
	for _, component := range slices.Sorted(maps.Keys(sidecars)) {
		for _, target := range sidecars[component] {
			patches[component] = append(patches[component], dexLocalhostPatch(target.deployment, cfg.DexPort))
		}
	}
	for _, component := range slices.Sorted(maps.Keys(dexPolicies)) {
		for _, policy := range dexPolicies[component] {
			patches[component] = append(patches[component], dexEgressPatch(policy))
		}
	}
	for _, component := range slices.Sorted(maps.Keys(gateways)) {
		for _, target := range gateways[component] {
			patches[component] = append(patches[component], agentgatewayIPv4Patch(target))
		}
	}
	images := map[string][]kustomizeImage{}
	for _, component := range slices.Sorted(maps.Keys(cfg.Platform.DevImages)) {
		target, ok := devImageTargets[component]
		name := imageNames[component]
		if !ok || name == "" || target.labOwned {
			continue
		}
		release := target.releaseOf(component)
		images[release] = append(images[release], devImageOverride(name, cfg.Platform.DevImages[component]))
		patches[release] = append(patches[release], pullPolicyPatch(target))
		if component == workspaceManager {
			patches[release] = append(patches[release], syncImagePatch(target, cfg.Platform.DevImages[component]))
		}
	}
	out := map[string]string{}
	for component, list := range patches {
		var pr postRenderer
		pr.Kustomize.Patches = list
		pr.Kustomize.Images = images[component]
		raw, err := yaml.Marshal([]postRenderer{pr})
		if err != nil {
			return nil, fmt.Errorf("rendering the %s postRenderers: %w", component, err)
		}
		out[component] = strings.TrimRight(string(raw), "\n")
	}
	return out, nil
}

// devImageOverride is the kustomize image entry replacing the chart's image
// (name) with a dev ref: `muster:dev-1a2b` becomes newName localhost/muster +
// newTag dev-1a2b — the name the build is side-loaded under (labImageRef), so
// the pod's ref and the node's copy agree byte for byte.
func devImageOverride(name, ref string) kustomizeImage {
	full := labImageRef(ref)
	img := kustomizeImage{Name: name}
	if repo, digest, ok := strings.Cut(full, "@"); ok {
		img.NewName, img.Digest = repo, digest
		return img
	}
	// The tag is what follows the last colon after the last slash (a
	// registry port sits before the first slash).
	slash := strings.LastIndex(full, "/")
	if colon := strings.LastIndex(full, ":"); colon > slash {
		img.NewName, img.NewTag = full[:colon], full[colon+1:]
		return img
	}
	img.NewName = full
	return img
}

// devImageRefs lists the dev images to side-load into the node under the
// names their pods use (labImageRef): the Deployment targets. The Harness
// images (`harness`, `<runtime>-harness`) are not among them — nothing on the node's containerd pulls it
// (pushDevImage).
func devImageRefs(cfg *config.Config) []string {
	var refs []string
	for component, ref := range cfg.Platform.DevImages {
		if config.RegistryDevImage(component) {
			continue
		}
		refs = append(refs, labImageRef(ref))
	}
	slices.Sort(refs)
	return refs
}

// harnessDevImage is the configured `harness` dev image ref, "" when none.
func harnessDevImage(cfg *config.Config) string {
	return cfg.Platform.DevImages[config.DevImageHarness]
}

// localhostName is the host docker, containerd and atelet treat as a local
// registry without TLS: the lab registry's spelling on the host and in the
// Harness ref, and one of the lab Dex's names (certs.go).
const localhostName = "localhost"

// labImageRef is the name a dev image is side-loaded under and its pod names:
// a ref that names a registry (a dot, a port, or localhost in its first
// component) as it is; a build of this host — `muster:dev-1a2b`,
// `giantswarm/muster:dev` — under localhost/, the namespace podman gives
// local builds and the one no registry answers for. A pod whose side-load
// went missing then fails on `localhost`, where nothing listens, instead of
// asking Docker Hub for a repository of that name, which the registry docker
// implies for a bare ref would have it do. The lab tags the build under that
// name before the side-load (tagLocalDevImages).
func labImageRef(ref string) string {
	first, _, hasPath := strings.Cut(ref, "/")
	if hasPath && (strings.ContainsAny(first, ".:") || first == localhostName) {
		return ref
	}
	return localhostName + "/" + ref
}
