package lab

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/giantswarm/agentlab/internal/config"
	"github.com/giantswarm/agentlab/internal/telemetry"
)

const platformNamespace = "agent-platform"

const backstageOIDCKey = "portal-dex-client-secret"

// skillManagerDexClientSecretName and its key are where the agent-platform
// chart reads skill-manager's Dex client secret.
const (
	skillManagerDexClientSecretName = "skill-manager-dex-client"
	skillManagerDexClientSecretKey  = "dex-client-secret" // #nosec G101 -- a Secret's data KEY, not a credential
)

// platformRelease is the platform's Helm release name. Also the name of the
// muster installation Backstage surfaces: the chart's app-config registers
// `gs.installations.<release name>` (backstage.installationName defaults to
// it), and the portal proofs pass it as `?installation=`.
const platformRelease = "agent-platform"

// Component names, shared by the log targets, the cert SANs, the deploy
// steps and the dev-image table. clusterManager is the meta chart's
// cluster-manager component, which it ships off: the lab turns it on with a
// dev image (config.DevImageClusterManager), an overlay otherwise, and the
// sidecar rule finds it on its render either way. workspaceManager is the
// component platform.workspaces turns on (config.DevImageWorkspaceManager).
const (
	componentDex           = "dex"
	componentMuster        = "muster"
	componentBackstage     = "backstage"
	componentSkillManager  = "skill-manager"
	componentKagent        = "kagent"
	componentKagentCRDs    = "kagent-crds"
	componentMCPKubernetes = "mcp-kubernetes"
	clusterManager         = config.DevImageClusterManager
	workspaceManager       = config.DevImageWorkspaceManager
)

// A Kubernetes object's Ready condition, and a condition's status when it
// holds.
const (
	conditionReady = "Ready"
	conditionTrue  = "True"
)

// caCertKey is the data key a CA-bundle Secret carries its PEM under — the
// convention the chart's global.identity.ca, muster's extraCaFile and
// Substrate's actor-id trust anchor share.
const caCertKey = "ca.crt"

// labCASecret is the Secret carrying the lab's trust bundle under caCertKey
// (trustBundleFile): the lab CA, which signs Dex's certificate and the edge's
// wildcard, plus an externally provisioned pair's chain. Every in-cluster
// workload that dials Dex or the edge trusts it from here.
const labCASecret = "dex-ca"

// egressCABundleConfigMap holds the egress gateway's CA bundle (public roots
// and the lab CA) in the Substrate namespace, under upstream's default key.
const egressCABundleConfigMap = "egress-upstream-ca-bundle"

// The platform's generated secrets (platformSecretsName): created once and
// then left alone — regenerating the encryption key on every run would
// invalidate every issued token. dex-client-secret must match the
// `agent-platform` staticClient in the Dex config.
const (
	platformSecretsName       = "agent-platform-secrets"
	backstageSessionSecretKey = "backstage-session-secret"
)

// The CoreDNS Deployment the Corefile rewrite rolls, in kube-system.
const (
	kubeSystemNamespace = "kube-system"
	corednsDeployment   = "coredns"
	// corednsRolloutTimeout bounds the wait for a restarted CoreDNS: two
	// small pods, seconds on a healthy node.
	corednsRolloutTimeout = 2 * time.Minute
)

// musterMCPServerResource is muster's MCPServer as kubectl's resource
// argument, fully qualified because kagent ships an MCPServer CRD of its own
// (mcpservers.kagent.dev): the bare kind resolves to the wrong API group.
const musterMCPServerResource = "mcpservers.muster.giantswarm.io"

// musterRestartTimeout bounds the rollout of a muster pod the lab replaces.
const musterRestartTimeout = 120 * time.Second

// Leftovers of earlier agentlab versions in the lab's working directory: the
// git-vendored agent-platform-standalone chart and the generated Helm
// post-renderer plugin. Neither has a reader anymore; the platform install
// removes them so a working directory does not carry a dead checkout around.
const (
	legacyVendorDir      = ".vendor"
	legacyHelmPluginsDir = StateDir + "/helm-plugins"
	// Renders of templates that are gone: the old lab's own Flux values and
	// the mcp-prometheus values of its `helm install` (a HelmRelease now).
	legacyFluxValues          = StateDir + "/flux-values.yaml"
	legacyMCPPrometheusValues = StateDir + "/mcp-prometheus-values.yaml"
	// The Flux controllers the old lab installed itself (flux2 chart) for the
	// agent create flow; the chart brings its own engine now and refuses a
	// second Flux. Named here so the refusal and `platform-down` agree.
	legacyFluxNamespace = "flux-system"
	legacyFluxRelease   = "flux"
)

// helmInstallTimeout bounds the upgrade-or-install of the meta chart and its
// wait. The embedded Helm's wait is kstatus over the chart's objects, the
// platform HelmReleases included, so the install returns when every
// component is Ready — a first boot side-loads the images, but the engine
// (source- and helm-controller) still pulls its own on the way. vm-manager's
// guest image download extends it by the allowance its release gets
// (vmManagerGuestImageFetch.extraWait).
const helmInstallTimeout = 15 * time.Minute

// PlatformUp installs the Giant Swarm agent platform into the lab cluster and
// wires it to the lab Dex.
//
// The platform is the agent-platform meta chart — the same chart every Giant
// Swarm management cluster runs — in its LAB SHAPE: the chart brings its own
// Flux engine (components.flux.enabled, the flux-engine subchart: Flux
// Operator + one FluxInstance with source- and helm-controller), so `helm
// install` yields a running platform on a cluster with no Flux; and the chart
// does NOT manage itself (gitops.self.enabled: false). Self-management would
// have the bundled helm-controller adopt this release and follow the
// PUBLISHED chart's version range — the lab installs unreleased charts
// (platform.chartPath) and dev images, which that HelmRelease would replace
// with the release it finds in the registry. So Helm keeps owning the
// release: this function is the one writer (an idempotent upgrade-or-install
// through the embedded Helm, no post-renderer, no --force-conflicts), and the
// release is the Helm CLI's too — `helm upgrade` from a shell stays the lab's
// day-2 tool.
func PlatformUp(cfg *config.Config, offers Offers) error {
	if err := useClusterKubeconfig(cfg); err != nil {
		return err
	}
	// registryMirror applies to a running lab too: the nodes' hosts.toml is
	// read on every pull, so no recreate either way (mirror.go).
	ensureRegistryMirror(cfg)
	ensureShaper(cfg)
	// The standalone entry point skips Up's overlapped preload, so join a
	// synchronous one here: on a live cluster the node filter makes it a
	// no-op, and after a half-failed boot it heals the missing side-loads
	// before the installs start their rollout waits.
	reportPreload(loadLabImages(cfg, pullLabImages(cfg)))
	return platformUp(cfg, "Platform is up.", offers)
}

// platformTopologyFor is the topology of the chart the config installs, read
// off its offline render before the cluster exists (the preflight's input):
// the lab values rendered as the install will render them, the meta chart
// templated with them, the roster read out. A render that fails here (an
// unpublished pin) falls back to the verified line's topology with a note;
// the install reports the chart's error properly, later.
//
// The exceptions are a chart that refuses the lab's values and a registry
// that does not answer through the render's retries: this is the FIRST
// render of a boot, so the verdict is in hand before the certs, the cluster
// and Dex — the five minutes an install would spend before reaching the same
// answer (the install pulls the same chart from the same registry). They are
// returned rather than noted. The caller has resolved the dev channel first
// (Up), so the chart judged is the one the install will use.
func platformTopologyFor(cfg *config.Config) (platformTopology, error) {
	var roster *platformRoster
	if cfg.Platform.Enabled {
		// The organizations' CRD switch on a chart without it is refused
		// first, in the lab's words (organizationkind.go).
		if err := checkOrganizationsChart(cfg); err != nil {
			return platformTopology{}, err
		}
		chart := platformChartFor(cfg)
		_, valuesPath, err := renderManifest(cfg, platformValuesTemplate)
		if err == nil {
			var values map[string]any
			if values, err = platformValuesFiles(valuesPath, cfg.Platform.ValuesFiles); err == nil {
				if err := refuseUnreleasedComponents(chart, values); err != nil {
					return platformTopology{}, err
				}
				if _, err := refuseUndrivenLine(cfg, chart, values); err != nil {
					return platformTopology{}, err
				}
				roster, err = renderPlatformRoster(chart, values)
			}
		}
		if err != nil {
			if isSchemaRejection(err) {
				return platformTopology{}, chartRefusesValuesError(chart, err)
			}
			if registryUnreachable(err) {
				return platformTopology{}, chartUnreachableError(chart, err, "agentlab up")
			}
			note("cannot render %s ahead of the boot (%v); budgeting for the 4.x line's topology", chart, excerptEnds(err.Error(), 300))
		}
	}
	return topologyOf(cfg, roster), nil
}

// chartRefusesValuesError words a meta chart that will not accept the values
// the lab renders for it. Printed whole: the schema path is the last line of
// Helm's message and the only part worth reading; the advice is the knob
// that selects the chart in this lab's mode (platformChart.remedy).
func chartRefusesValuesError(chart platformChart, err error) error {
	return fmt.Errorf("%s does not accept the values the lab renders for it, so the install would fail:\n\n%s\n\n%s",
		chart, indent(strings.TrimSpace(err.Error()), "  "), chart.remedy())
}

// platformChart is the chart the embedded Helm installs and renders: the
// pinned release from the registry, or a local chart directory.
type platformChart struct {
	// ref is what Helm takes as the chart: an oci:// URL or a directory.
	ref string
	// version is the version of a registry chart; empty for a directory.
	version string
	// branch is the dev channel's branch when the version is one of its
	// builds (platform.chartBranch); empty on the stable channel.
	branch string
	// labRegistry is the lab registry as the component releases name it and
	// as this host reaches it (localizeLabRegistry); zero in tests that need
	// no such mapping.
	labRegistry labRegistryAddress
}

func (c platformChart) String() string {
	switch {
	case c.version == "":
		return "the local chart at " + c.ref
	case c.branch != "":
		return fmt.Sprintf("agent-platform %s (branch %s)", c.version, c.branch)
	default:
		return fmt.Sprintf("agent-platform %s", c.version)
	}
}

// remedy is what to change when this chart, or a component it pins, refuses
// the values: the knob that selects the chart in this lab's mode. Never
// chartVersion where it is ignored (platform.chartPath) or overwritten on the
// next run (an unpinned platform.chartBranch) — that would be advice nothing
// can act on.
func (c platformChart) remedy() string {
	switch {
	case c.version == "":
		return fmt.Sprintf("Fix the chart at %s, or the values the lab renders for it (platform.valuesFiles).", c.ref)
	case c.branch != "":
		return fmt.Sprintf("Pick another build of branch %s, or pin one: `agentlab configure --chart-branch \"\"`, then `--chart-version <full dev tag>`; or leave the dev channel for a release that accepts these values.", c.branch)
	default:
		return "Set platform.chartVersion in agentlab.yaml to a release that accepts these values."
	}
}

// installedVersion is the version of the chart this run installs: the pinned
// or resolved tag of a registry chart; for a chart directory what its
// Chart.yaml says — empty when that cannot be read, which the install reports
// properly, later.
func (c platformChart) installedVersion() string {
	if c.version != "" {
		return c.version
	}
	return chartDirVersion(c.ref)
}

// connectivityDir is the checkout's connectivity chart when this chart is a
// directory (platform.chartPath): the sibling the lab pushes into the lab
// registry and renders the connectivity release from (connectivity.go).
// Empty for a registry chart, whose connectivity is published with it.
func (c platformChart) connectivityDir() string {
	if c.version != "" {
		return ""
	}
	return config.ConnectivityChartDir(c.ref)
}

// platformChartFor reads the chart source from the config: platform.chartPath
// wins over the pinned release; on the dev channel the version is the
// branch's build ResolveChartVersion recorded.
func platformChartFor(cfg *config.Config) platformChart {
	registry := labRegistryAddressFor(cfg)
	if cfg.Platform.ChartPath != "" {
		return platformChart{ref: cfg.Platform.ChartPath, labRegistry: registry}
	}
	return platformChart{ref: config.ChartRepository, version: cfg.Platform.ChartVersion, branch: cfg.Platform.ChartBranch, labRegistry: registry}
}

// platformUp installs and verifies the platform, then prints the boot's one
// and only summary under the given header: `up` passes "Lab is up." so the
// user reads a single "what to do next" block once everything is verified,
// the standalone `agentlab platform` entry point passes "Platform is up.".
func platformUp(cfg *config.Config, header string, offers Offers) error {
	// A lab another agentlab drives is left as it is, before anything here
	// touches its directory (kagentline.go).
	if err := RefuseUndrivenPin(cfg); err != nil {
		return err
	}
	// The working-directory leftovers go first: nothing reads them, and the
	// refusal below is exactly the moment a user of an earlier agentlab meets.
	removeLegacyArtifacts()
	if err := refuseOlderLabShape(); err != nil {
		return err
	}
	if err := cfg.CheckValuesFiles(); err != nil {
		return err
	}
	// The dev channel follows its branch on every run, like Flux would: a
	// newer build is a new revision of the release below. The pick lands in
	// agentlab.yaml so the next command — or a colleague reading the file —
	// sees the exact version this lab runs.
	if changed, err := ResolveChartVersion(cfg); err != nil {
		return err
	} else if changed {
		if err := cfg.Save(); err != nil {
			return err
		}
	}
	if err := cfg.CheckFamiliesChartFloor(); err != nil {
		return err
	}
	// A chart that would refuse the organizations' CRD switch is refused
	// here, before anything is applied (organizationkind.go).
	if err := checkOrganizationsChart(cfg); err != nil {
		return err
	}
	chart := platformChartFor(cfg)
	// A dev build that waits for a component release is refused before the
	// first object is applied (unreleased.go): `up` judged it before the
	// cluster already, `agentlab platform` judges it here.
	// So is a chart on a kagent line this agentlab does not drive
	// (kagentline.go): its turns and proofs belong to another release.
	var line KagentLine
	if _, valuesPath, err := renderManifest(cfg, platformValuesTemplate); err != nil {
		return err
	} else if values, err := platformValuesFiles(valuesPath, cfg.Platform.ValuesFiles); err != nil {
		return err
	} else if err := refuseUnreleasedComponents(chart, values); err != nil {
		return err
	} else if line, err = refuseUndrivenLine(cfg, chart, values); err != nil {
		return err
	}
	ctx := context.Background()
	// The platform signal, now that the chart is resolved: the meta chart
	// line this lab installs, once per run (docs/telemetry.md). Ahead of the
	// install, so a run that fails to install still says which line it was
	// about to — the way the command signal counts failed runs.
	telemetry.Platform(ctx, cfg, chart.installedVersion())
	// The line is recorded as the install starts: from here the cluster is
	// on its way to it, and `list` names it without asking the cluster.
	if err := recordKagentLine(".", line); err != nil {
		return err
	}
	step("Installing %s in the lab shape (bundled Flux engine on, self-management off)", chart)
	// An install decides what runs: a proof's hold on the version ranges
	// (rangehold.go) is lifted for it, and the proof in this process holds
	// again on what the install left running.
	held, err := liftRangeHolds(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err := resumeRangeHold(ctx, held); err != nil {
			warn("%v", err)
		}
	}()

	// The cluster-level APIs the lab provides itself (providedapis.go: the
	// Gateway API, the Cilium policy CRDs) — before anything that renders
	// their kinds.
	if err := installProvidedAPIs(ctx); err != nil {
		return err
	}

	step("Creating namespace and secrets")
	if err := ensureNamespace(platformNamespace); err != nil {
		return err
	}
	// The kagent namespace is the chart's: with the bundled engine and kagent
	// on, its pre-install/pre-upgrade hook creates the namespace ahead of the
	// kagent HelmRelease, and the connectivity release adopts it (deleting it
	// with the release on the ordered teardown).
	// muster appends this to its system trust pool so it can talk to the lab's
	// self-signed Dex over TLS (values: muster.muster.extraCaFile); Backstage
	// mounts the same Secret through global.identity.ca (NODE_EXTRA_CA_CERTS).
	if err := writeIssuerFiles(cfg); err != nil {
		return err
	}
	if err := ensureSecretFromFiles(platformNamespace, labCASecret, map[string]string{
		caCertKey: trustBundleFile(cfg),
	}); err != nil {
		return err
	}
	// Substrate 2.0's egress gateway trusts the bundle of
	// substrate.atenetEgress.upstreamCABundle in place of its public roots, so
	// the ConfigMap carries the host's public roots and the lab's trust
	// bundle. It must exist before the egress Deployment starts; the
	// substrate release adopts the bare namespace.
	bundle, err := egressCABundle(cfg, systemRootsFiles)
	if err != nil {
		return err
	}
	if err := ensureNamespace(substrateNamespace); err != nil {
		return err
	}
	if err := ensureConfigMap(substrateNamespace, egressCABundleConfigMap, map[string]string{caCertKey: bundle}); err != nil {
		return err
	}
	// The edge certificate: an externally provisioned pair when configured
	// (platform.tls in agentlab.yaml — a real cert for a domain the user
	// owns), otherwise the lab-CA wildcard (*.<domain>), which everything
	// that already trusts certs/ca.crt trusts too.
	edgeCert, edgeKey := gatewayCertPath, gatewayKeyPath
	if cfg.Platform.TLS.Set() {
		note("edge certificate: externally provisioned (%s)", cfg.Platform.TLS.CertFile)
		edgeCert, edgeKey = cfg.Platform.TLS.CertFile, cfg.Platform.TLS.KeyFile
	} else if err := ensureGatewayCert(cfg.Platform.Domain); err != nil {
		return err
	}
	if err := ensureTLSSecret(platformNamespace, "agent-platform-tls", edgeCert, edgeKey); err != nil {
		return err
	}
	if err := ensurePlatformSecrets(ctx); err != nil {
		return err
	}
	// The A2A entry's outside issuer and exchange client Secret
	// (a2aentry.go) — before the install: the chart's exchange policy reads
	// the Secret, and the lab Dex's outside connector the issuer.
	if err := ensureA2AEntry(ctx, cfg); err != nil {
		return err
	}
	if err := waitA2AEntryIdP(ctx, cfg); err != nil {
		return err
	}
	// The GitHub token (githubtoken.go) — before the install: the portal's
	// envFrom and agent-manager's env reference the Secret without
	// `optional`, and the values just rendered name it whenever a token is
	// configured (githubToken.source).
	if err := ensureGitHubTokenSecrets(ctx, cfg); err != nil {
		return err
	}
	// The portal's copy of the Anthropic key (anthropic.go) — before the
	// install too: its envFrom references the Secret without `optional`. A
	// key written under a running portal rolls it once after the install.
	var portalKeyWritten bool
	if cfg.Backstage.Enabled {
		deployed, err := objectExists(ctx, gvrDeployments, platformNamespace, componentBackstage)
		if err != nil {
			return err
		}
		wrote, err := ensurePortalAnthropicSecret(cfg)
		if err != nil {
			return err
		}
		portalKeyWritten = wrote && deployed
	}
	// The skills GitHub App (githubapp.go) — before the install too:
	// agent-manager's env reads its Secret without `optional`.
	if err := ensureGitHubAppSecret(ctx, cfg); err != nil {
		return err
	}
	// The klaus-gateway component's Secrets (klausgateway.go) — before the
	// install too: the chart mounts obo.existingSecret and reads
	// slack.secretName without `optional`.
	if cfg.KlausGatewayEnabled() {
		if err := ensureKlausGatewaySecrets(ctx); err != nil {
			return err
		}
	}

	// Inside pods, *.<domain> must resolve to the edge Gateway (outside, the
	// nip.io wildcard already answers 127.0.0.1) — without this Backstage
	// could never reach https://muster.<domain>/mcp. The pinned edge Service
	// below is the rewrite's target, applied before anything resolves it.
	step("Pointing in-cluster *.%s at the edge (CoreDNS rewrite)", cfg.Platform.Domain)
	if coredns, _, err := renderManifest(cfg, "coredns.yaml.tmpl"); err != nil {
		return err
	} else if restarted, err := applyRestartingOnChange(ctx, coredns, kubeSystemNamespace, corednsDeployment); err != nil {
		return err
	} else if restarted {
		// The model-server preflight below resolves the lab host name from
		// a pod: the old CoreDNS pods do not know it.
		if err := waitDeploymentRolledOut(ctx, kubeSystemNamespace, corednsDeployment, corednsRolloutTimeout); err != nil {
			return err
		}
	}
	if nodeport, _, err := renderManifest(cfg, "gateway-nodeport.yaml.tmpl"); err != nil {
		return err
	} else if _, err := applyManifests(ctx, nodeport); err != nil {
		return err
	}

	// Catalog entities + the agent create flow's scaffolder Template and the
	// app-config overlay, mounted into the chart's Backstage; must exist
	// before the pod starts. Applied on every run, which also puts back a
	// hand edit (appconfig.go); the roll that a restore or a changed catalog
	// needs waits for the install, together with the chart's app-config.
	rollBackstageAfterInstall := portalKeyWritten
	if cfg.Backstage.Enabled {
		if overlay, _, err := renderManifest(cfg, backstageOverlayTemplate); err != nil {
			return err
		} else if roll, err := applyBackstageOverlay(ctx, overlay, !cfg.FamilylessChart()); err != nil {
			return err
		} else if roll {
			rollBackstageAfterInstall = true
		}
	}

	// Before the platform on purpose: the Prometheus Operator's CRDs must be
	// served when the chart renders — its cluster-shape knobs detect
	// monitoring.coreos.com/v1 once, at render time — and the operator must
	// exist before the ServiceMonitors the components render.
	if cfg.Platform.Observability {
		if err := observabilityUp(cfg); err != nil {
			return err
		}
	}
	if cfg.OTLPGatewayEnabled() {
		if err := otlpGatewayUp(ctx, cfg); err != nil {
			return err
		}
	}
	// Model serving (serving.go): cert-manager before the platform too —
	// the llm-d controller's webhook certificate is a cert-manager
	// Certificate and its webhook configurations take their CA from the
	// cainjector, so the component's HelmRelease fails on the missing kinds
	// without it.
	if cfg.ServingEnabled() || cfg.Platform.ManagerGitHubProof {
		if err := certManagerUp(cfg); err != nil {
			return err
		}
	}
	// Workspace storage (workspaces.go): the NFS server, the NFS CSI driver
	// and the class before the platform, so Substrate's CSIDriverConfig
	// finds its driver; the driver's controller with its mTLS proxy is
	// waited for after the install, since its certificates come from
	// Substrate.
	// Whether the chart registers the driver itself is read off the
	// component renders below (rendersWorkspacesCSIDriverConfig).
	workspacesChart := workspacesChartCarries(cfg)
	if err := checkWorkspacesCSICompanion(cfg); err != nil {
		return err
	}
	if cfg.WorkspacesEnabled() {
		if err := workspacesUp(cfg); err != nil {
			return err
		}
	} else {
		// The volumes released before the NFS server goes (teardown.go).
		if err := workspacesTeardown(ctx, cfg); err != nil {
			return err
		}
	}
	// The workspace grant's signing key (workspacegrant.go): generated once
	// and placed as the manager's Secret ahead of the install, which names
	// it in workspace-manager.grant.signingKey.
	if workspaceAdmissionValuesFor(cfg, workspacesChart) != nil {
		if err := workspaceGrantKeyUp(); err != nil {
			return err
		}
	}
	// platform.networkPolicy: the policies' apiServerCIDR is the node's
	// address (render.go NodeIP), which a render left empty while the node
	// did not exist; here it must resolve, or the chart's 0.0.0.0/0 would
	// stand in for it.
	if cfg.Platform.NetworkPolicy {
		if _, err := kindNodeIPFn(cfg.ControlPlaneNode()); err != nil {
			return fmt.Errorf("platform.networkPolicy: the apiserver's address for the policies: %w", err)
		}
	}
	// Managed models: every host model server's endpoint is detected from
	// the kind docker network and proven reachable from inside the cluster
	// BEFORE the install, so a host-side misconfiguration (bind address,
	// firewall) fails here with its fix instead of after helm's wait — for
	// every backend model-manager fronts.
	var backendEndpoints map[string]string
	if cfg.ModelManagerEnabled() {
		endpoints, err := resolveBackendEndpoints(cfg)
		if err != nil {
			return err
		}
		backendEndpoints = endpoints
		for _, b := range cfg.Platform.ModelManager.Backends {
			step("Checking host %s is reachable from pods (%s)", config.BackendServerName(b), endpoints[b])
			if err := preflightHostServer(cfg, b, endpoints[b]); err != nil {
				return err
			}
		}
	}

	// The lab registry (devimages.go) on every run, not only on a push: atelet
	// always carries --localhost-registry-replacement and the node's
	// containerd resolves localhost:<port> through it, so a container that
	// went missing — removed by hand, lost with a docker reset — fails every
	// later pull from it. Recreated here, ahead of the pushes and the dev
	// images that need it.
	step("Ensuring the lab registry %s", devRegistryName(cfg))
	if err := ensureDevRegistry(cfg); err != nil {
		return err
	}

	// The VM provisioner as a pod of the node (vmmanager.go): the node's KVM
	// devices checked before the install would leave a pod that cannot boot
	// anything; a local guest image build pushed into the lab registry so the
	// values below can pin it; and the registration an earlier agentlab
	// created for a host vm-manager removed, since the chart now renders one
	// of the same name.
	if cfg.VMManagerEnabled() {
		step("Checking the node can run vm-manager (%s)", strings.Join(kvmDevices, ", "))
		if err := preflightVMManager(cfg); err != nil {
			return err
		}
		if cfg.Platform.VMManager.ImageDir != "" {
			step("Signing the guest image of %s with this machine's build key and pushing it to the guest image registry", cfg.Platform.VMManager.ImageDir)
		}
		if err := pushVMManagerGuestImage(context.Background(), cfg); err != nil {
			return err
		}
	}
	if err := removeLegacyVMManagerRegistration(context.Background()); err != nil {
		return err
	}
	// A chart directory's connectivity chart (connectivity.go): the
	// checkout's copy, into the lab registry at the meta chart's version,
	// ahead of the renders that point the release at it. The digest is what
	// the release is waited for after the install.
	var connectivityDigest string
	if local, err := localConnectivityChartFor(cfg); err != nil {
		return err
	} else if local != nil {
		step("Pushing the connectivity chart of %s into the lab registry as %s (the meta chart installs it at its own version)", local.Dir, local.Version)
		if connectivityDigest, err = pushConnectivityChart(cfg, local); err != nil {
			return err
		}
	}

	// The WorkerPool's CPU feature-set pin names the node its workers land on,
	// which only the cluster can say: the binary's GOARCH — what a render
	// without a cluster falls back to — is cross-built amd64 by the devctl
	// Makefile even on an arm64 host. Resolved once, for both renders below.
	workerArch := clusterWorkerPoolArch(ctx)
	// The workspace-manager's provider instances, the github one once its
	// App and Secret are in place (workspaceprovider.go); resolved once, for
	// both renders below, like the arch pin.
	if err := ensureWorkspaceSecrets(cfg); err != nil {
		return err
	}
	workspaceProviders, err := workspaceProvidersInstall(ctx, cfg)
	if err != nil {
		return err
	}
	if why := chatgptLoginUnwired(cfg, workspaceProviders); why != "" {
		warn("%s", why)
	}
	workspaceGrant := workspaceGrantFor(cfg, workspaceProviders)
	workspaceApps := workspaceProviderAppsFor(cfg, workspaceProviders)
	signIns := workspaceApps
	if workspaceGrant != nil {
		signIns = []string{workspaceGrant.Provider}
	}
	if err := ensureWorkspaceGrantClientIDs(ctx, signIns, workspaceProviders); err != nil {
		return err
	}
	// agent-manager's commit mode (agentmanagercommit.go): the broker
	// client's Secret placed ahead of the install that names it.
	agentManagerCommit := agentManagerCommitFor(cfg, workspaceProviders, workspaceGrant, workspaceApps)
	if cfg.Platform.ManagerGitHubProof && agentManagerCommit == nil {
		return fmt.Errorf("manager GitHub proof requires the workspace github provider and its credential binding")
	}
	if agentManagerCommit != nil {
		if err := agentManagerCommitUp(agentManagerCommit); err != nil {
			return err
		}
	}
	// The dev images a Harness runs (`harness`, `<runtime>-harness`), in the
	// lab registry and pinned by digest before the first render, so the
	// preload renders the components with the values the install carries.
	registryImages, err := pushRegistryDevImages(cfg)
	if err != nil {
		return err
	}
	clusterPins := func(t *tmplData) {
		t.WorkerPoolArch = workerArch
		t.WorkspaceProviders = workspaceProviders
		t.WorkspaceGrant = workspaceGrant
		t.WorkspaceProviderApps = workspaceApps
		t.AgentManagerCommit = agentManagerCommit
		registryImages.pin(cfg, t)
	}

	_, valuesPath, err := renderManifestWith(cfg, platformValuesTemplate, clusterPins)
	if err != nil {
		return err
	}
	// Read the way `helm -f` reads it, once for the renders and the install:
	// the lab's render first, then platform.valuesFiles in order (the overlays
	// win) — a lab that points a component at another chart source or forwards
	// values the template does not know.
	values, err := platformValuesFiles(valuesPath, cfg.Platform.ValuesFiles)
	if err != nil {
		return err
	}
	// Rendered here, applied after the install (the Workflow CRD ships with
	// muster), so a render error surfaces before the long wait.
	demoWorkflow, _, err := renderManifest(cfg, "demo-workflow.yaml.tmpl")
	if err != nil {
		return err
	}

	// The chart as it is about to be installed, rendered once: what it ships
	// decides what the lab checks and preloads. A render that fails is a
	// note here — the install below reports the same error in Helm's words.
	roster, err := renderPlatformRoster(chart, values)
	if err != nil {
		// A chart that refuses these values refuses them on the cluster too:
		// the install would carry them to helm-controller and fail there, so
		// it is not started. A registry that did not answer through the
		// render's retries stops it too: without the roster there are no
		// component renders, and without those none of the lab's patches.
		// Every other render failure stays a note — the install reports it
		// in Helm's own words if it is real.
		if isSchemaRejection(err) {
			return chartRefusesValuesError(chart, err)
		}
		if registryUnreachable(err) {
			return chartUnreachableError(chart, err, "agentlab platform")
		}
		note("cannot render %s (%v); the node pulls the platform images itself", chart, excerptEnds(err.Error(), 300))
	}
	// Agent Substrate comes with the chart (the substrate component follows
	// kagent on the 4.x line): its pods need the PodCertificateRequest API
	// the lab's kind config turns on, and a cluster created before the gates
	// cannot be fixed in place — refused here, before the install's wait
	// would sit on a Substrate that never comes up.
	if roster.shipsSubstrate() {
		if err := preflightPodCertificateAPI(ctx); err != nil {
			return err
		}
	}

	// Every platform image goes host cache -> node, never kubelet -> network:
	// the host cache survives `agentlab down`, so even when this very boot
	// fails later, the next one starts from warm images. Derived from the
	// charts as they are about to be installed (the meta chart's own objects,
	// then every component chart at the version its OCIRepository resolves
	// to — the kagent line's controller and UI, the Go ADK Harness image by
	// digest, Substrate's control plane and its gVisor worker, the CNPG
	// operator and the Postgres operand, the hook Jobs' kubectl and openssl),
	// so a first boot and version bumps are covered too. Best-effort for the
	// images: anything this misses is pulled in-node under the install's
	// wait timeout. Not for the verdict: a chart that refuses the values its
	// HelmRelease carries stops the boot here, before anything is side-loaded
	// for an install that would not start.
	step("Side-loading the platform images (the host cache survives `agentlab down`)")
	images, renders, err := platformImages(cfg, roster)
	if err != nil {
		return err
	}
	// The WorkerPool as the chart is about to create it: its CPU feature-set
	// pin against the node that would run the workers. Read off the render
	// rather than off the lab's values, so the chart's own default is covered
	// too — the pool's pods are ate-controller's, so nothing in the install's
	// wait would ever report them Pending. Before the side-load, like the
	// sibling preflights: a cluster that cannot run the workers is refused
	// without pulling the platform's images for it first.
	if err := preflightWorkerPoolArch(ctx, renders); err != nil {
		return err
	}
	// vm-manager's pod downloads its guest image before it is Ready, with
	// its own client — nothing the side-load or a mirror reaches. Sized off
	// the render, the release's timeout and the install's wait cover it; a
	// link too slow for that is refused here (vmmanagerguestimage.go).
	var vmGuestImage *vmManagerGuestImageFetch
	if cfg.VMManagerEnabled() {
		if vmGuestImage, err = sizeVMManagerGuestImage(ctx, cfg.Platform.VMManager.ImageDir, renders); err != nil {
			return err
		}
	}
	// A vm-manager whose own NetworkPolicy is always on admits only the
	// callers and in-cluster peers its values name: the lab's are muster,
	// the probe pods, Dex and, for a local guest image, the guest image registry
	// (vmmanagerpolicy.go). Into the values below.
	var vmPolicy *vmManagerNetworkPolicy
	if cfg.VMManagerEnabled() {
		takes, err := vmManagerTakesPolicyPeers(cfg, roster)
		if err != nil {
			return err
		}
		if takes {
			registryIP := ""
			if cfg.Platform.VMManager.ImageDir != "" {
				if registryIP, err = vmManagerGuestRegistryIP(cfg); err != nil {
					return err
				}
			}
			vmPolicy = vmManagerNetworkPolicyFor(cfg, registryIP)
			peers := "muster, the probe pods, Dex"
			if registryIP != "" {
				peers += ", the guest image registry"
			}
			note("vm-manager's own network policy is always on: its values name the lab's callers and peers (%s)", peers)
		}
	}
	// A chart whose render carries the workspace driver's CSIDriverConfig
	// registers it with Substrate: the lab's own from an earlier install goes
	// first, since Helm adopts no object another manager created. One that
	// takes the workspaces values and renders none leaves the lab's in place.
	workspacesChartRegisters := cfg.WorkspacesEnabled() && rendersWorkspacesCSIDriverConfig(renders, workspacesCSIDriverFor(cfg))
	if workspacesChartRegisters {
		if err := removeLabWorkspacesCSIDriverConfig(ctx); err != nil {
			return err
		}
	}
	sideloadPlatformImages(cfg, images)
	// What only the renders could say goes into the values now, rendered
	// once more: the dex-localhost sidecar's targets (dexLocalhostTargets —
	// every Deployment the component charts tell the lab Dex's localhost
	// address, the chart's default-on managers and an overlay's included)
	// and, with dev images (platform.devImages, devimages.go), the Deployment
	// targets side-loaded and their chart image names read off the renders
	// (the Harness dev images are in every render already).
	// Then the changed pair goes to the charts once more: the meta chart and
	// every component whose spec.values moved (recheckReleases), so a schema
	// that refuses a patch or a dev image is refused here and not after the
	// install's wait. The Harness's state before the install is what the
	// recompile report afterwards compares against.
	sidecars, err := dexLocalhostTargets(cfg, renders)
	if err != nil {
		return err
	}
	if dexLocalhostBridged(cfg) {
		noteDexLocalhostTargets(roster, renders, sidecars)
	} else {
		note("issuer %s: pods resolve it to the %s Service through cluster DNS, no %s sidecar", cfg.Issuer(), dexIssuerService, dexLocalhostContainer)
	}
	var dev *devImages
	var harnessBefore harnessState
	imageNames := defaultDevImageNames(cfg)
	if len(cfg.Platform.DevImages) > 0 {
		if dev, err = prepareDevImages(cfg, renders, registryImages); err != nil {
			return err
		}
		imageNames = dev.names
	}
	gateways := agentgatewayIPv4Targets(renders)
	noteAgentgatewayIPv4Targets(gateways)
	// platform.networkPolicy: every egress policy of the renders that
	// isolates a pod dialing the lab Dex gains the Dex peer (patch 11).
	var dexPolicies map[string][]dexEgressPolicy
	if cfg.Platform.NetworkPolicy {
		dialers, err := dexDialers(cfg, renders)
		if err != nil {
			return err
		}
		if dexPolicies, err = dexEgressPolicies(renders, dialers); err != nil {
			return err
		}
		for _, component := range slices.Sorted(maps.Keys(dexPolicies)) {
			for _, p := range dexPolicies[component] {
				note("network policy %s (%s): the lab Dex peer for the pods that dial the issuer", p.name, component)
			}
		}
	}
	postRenderers, err := componentPostRenderers(cfg, imageNames, sidecars, gateways, dexPolicies)
	if err != nil {
		return err
	}
	if _, valuesPath, err = renderManifestWith(cfg, platformValuesTemplate, func(t *tmplData) {
		clusterPins(t)
		t.PostRenderers = postRenderers
		t.VMManagerReleaseTimeout = vmGuestImage.timeoutValue()
		t.VMManagerNetworkPolicy = vmPolicy
	}); err != nil {
		return err
	}
	if values, err = platformValuesFiles(valuesPath, cfg.Platform.ValuesFiles); err != nil {
		return err
	}
	if dev != nil {
		if err := dev.checkValues(cfg, values); err != nil {
			return err
		}
	}
	if err := recheckReleases(cfg, chart, roster, values); err != nil {
		return err
	}
	if dev != nil && dev.harness != "" {
		if harnessBefore, err = readHarnessState(ctx); err != nil {
			return err
		}
	}
	// The dex-localhost sidecar the lab patches onto the MCP servers
	// (agent-platform-values.yaml.tmpl); its image is in no chart render.
	if res := sideloadImages(cfg, hostPullImages([]string{dexLocalhostImage})); res.n > 0 {
		note("side-loaded the dex-localhost sidecar image (%s)", res.d)
	}

	step("Installing %s (this waits for every component HelmRelease)", chart)
	// One writer, one operation: the plain idempotent upgrade-or-install
	// through the embedded Helm (helm.go), no post-renderer (the lab's
	// patches are per-component `postRenderers` VALUES the chart forwards to
	// the component HelmReleases — see the values template) and no
	// --force-conflicts (nothing else writes the release's objects: the
	// dev-image loop goes through the values too). Helm 4's wait is kstatus
	// over the chart's objects — the FluxInstance and every platform
	// HelmRelease among them — so the install returns once the components
	// are Ready; waitPlatformReleases below then reads the outcome per
	// release.
	//
	// An unchanged re-run writes no revision: when the release's newest
	// revision is deployed from this very chart version with these very
	// values — the dev channel re-resolved to the build it already runs, an
	// `up` over a live lab — there is nothing to upgrade to, and the wait
	// below still reads every component's health. Whatever changes the
	// values (a dev image, a values file, a toggle in agentlab.yaml) or the
	// version (a newer build, a bumped pin) upgrades as before; a chart
	// directory (platform.chartPath) always does, its content is not
	// versioned. `helm -n agent-platform upgrade` from a shell stays the way
	// to force a revision.
	//
	// A chart in place that is not the one being installed — a dev chart an
	// earlier run left behind, say — is named first (replacingNote), so the
	// boot says what the lab ran and that this run replaces it; and every
	// revision the lab writes is stamped with the chart's channel and the run
	// that wrote it (platformInstallOptions), which is how a later run and
	// `agentlab status` know a checkout's build from a release.
	installed, err := installedPlatformChart()
	if err != nil {
		return err
	}
	if line := replacingNote(installed, chart); line != "" {
		note("%s", line)
	}
	if err := dropHarnessLimits(ctx); err != nil {
		return err
	}
	if rev, err := helmDeployedRevision(platformNamespace, platformRelease, chart.version, values); err != nil {
		return err
	} else if rev > 0 {
		note("chart agent-platform %s already installed with these values — nothing to do (Helm revision %d stays)", chart.version, rev)
	} else if err := helmUpgradeInstall(platformNamespace, platformRelease, chart.ref, chart.version, values, helmInstallTimeout+vmGuestImage.extraWait(), platformInstallOptions(cfg)); err != nil {
		reportPlatformReleases()
		return err
	}
	// The component set the deployed revision renders is the lab's: a
	// HelmRelease or OCIRepository of the release that it does not render — a
	// component a failed upgrade added, which Helm's diff against the last
	// deployed revision never removes — goes, named, before the wait below
	// would read it as part of the platform (platformorphans.go).
	removed, err := removePlatformOrphans(ctx)
	for _, obj := range removed {
		note("removed %s: release %s owns it, its deployed revision does not render it", obj, platformRelease)
	}
	if err != nil {
		return err
	}
	if err := waitPlatformReleases(); err != nil {
		return err
	}
	// The roll can change the APIs the apiserver serves (the kagent line's
	// ModelConfig moves from kagent.dev to api.kagent.dev): the discovery
	// cached before it is not asked again.
	resetLabDiscovery()
	// The connectivity release of a chart directory runs the chart just
	// pushed before anything reads the platform: a re-push under the meta
	// chart's version changed the content behind the tag, which the install
	// above did not touch and Flux would fetch on its interval.
	if connectivityDigest != "" {
		if err := waitConnectivityCatchUp(ctx, connectivityDigest); err != nil {
			return err
		}
	}
	// The chart's app-config ConfigMap put back to its release's render
	// (appconfig.go), then one Backstage roll for whatever the lab restored
	// or the Anthropic key it placed under the running portal.
	if cfg.Backstage.Enabled {
		restored, err := restoreChartAppConfig(ctx)
		if err != nil {
			return err
		}
		if restored || rollBackstageAfterInstall {
			if err := rollBackstage(ctx); err != nil {
				return err
			}
		}
		// A Backstage the chart's range resolved that cannot serve
		// backstage.portal (the shell on a 2.x) is refused here, naming both
		// versions — never a lab that reads as up and fails its shell specs.
		step("Checking Backstage serves the %s portal", portalMode(cfg))
		image, err := checkPortalMode(cfg)
		if err != nil {
			return err
		}
		note("Backstage %s serves the %s portal", backstageVersion(image), portalMode(cfg))
	}
	// The two halves of Agent Substrate on one release (proveSubstrateLine):
	// a chart whose kagent range admits a worker image from another Substrate
	// release than its atelet installs green and boots no golden actor —
	// refused here, with both images and the fix, not five minutes into the
	// first agents proof. A chart that ships none (the agents switched off
	// in place) leaves what the release left behind to the lab
	// (substrateDown).
	var substrate []substrateImages
	if roster.shipsSubstrate() {
		if substrate, err = settleSubstrateLine(ctx, substrateSkewRemedy(cfg)); err != nil {
			return err
		}
	} else if err := substrateDown(ctx); err != nil {
		return err
	}
	// The summary words the registration as it is live, like status does.
	var workspacesRegistrant string
	if cfg.WorkspacesEnabled() {
		if err := waitWorkspacesProxy(ctx, cfg); err != nil {
			return err
		}
		if err := ensureWorkspacesCSIDriverConfig(ctx, cfg, workspacesChartRegisters); err != nil {
			return err
		}
		workspacesRegistrant = readWorkspacesRegistrant(ctx, workspacesCSIDriverFor(cfg))
	}
	if dev != nil && dev.harness != "" {
		if err := reportHarnessDevImage(ctx, dev, harnessBefore); err != nil {
			return err
		}
	}
	if dev != nil && len(dev.coding) > 0 {
		if err := reportCodingHarnessDevImages(ctx, dev); err != nil {
			return err
		}
	}
	// The agentgateway proxy is the controller's to roll, after its own
	// release: the swap is proven on the Deployment it creates
	// (agentgateway.go).
	if dev != nil && dev.proxy != nil {
		if err := reportAgentgatewayDevImage(ctx, dev.proxy); err != nil {
			return err
		}
	}

	// The fleet's admission (admission.go): Kyverno with the
	// flux-multi-tenancy policy in Enforce, the platform namespace exempt
	// like flux-giantswarm on an installation — after the platform, whose
	// engine brings the Flux kinds the policy names, and before the lab's own
	// HelmRelease below, which is then admitted under it.
	if err := fleetAdmissionUp(cfg); err != nil {
		return err
	}

	// The lab's own MCP server for the Prometheus tools rides the same engine
	// (a HelmRelease of the mcp-prometheus chart) — after the platform, which
	// brings the engine and the tenant identity the release runs as.
	// Off, the stack an earlier run installed goes (observabilityDown).
	if cfg.Platform.Observability {
		if err := mcpPrometheusUp(cfg); err != nil {
			return err
		}
	} else if err := observabilityDown(ctx); err != nil {
		return err
	}

	// A server that crash-looped since its release — the issuer out of reach
	// after a node restart — is rolled before the waits below read it
	// (platformtest_sidecar.go).
	if err := rollCrashLoopedSidecarServers(ctx, cfg); err != nil {
		return err
	}

	// Every downstream forwards the user's token (auth.forwardToken), so muster
	// connects per session, not at startup: until the first session uses it
	// the CR reads Awaiting Session (Auth Required before muster 5.28.0),
	// afterwards Connected. Each proves the server answers (a dead server
	// reads Failed); platform-test and models-test then drive the sessions
	// that flip them to Connected.
	step("Waiting for muster to reach the Kubernetes MCP")
	if err := waitMCPServerReachable(cfg.MCPServerName()); err != nil {
		return err
	}
	if cfg.Platform.Observability {
		step("Waiting for muster to reach the Prometheus MCP")
		if err := waitMCPServerReachable(cfg.PrometheusMCPServerName()); err != nil {
			return err
		}
	}
	// Every server the rule gave the sidecar to registers itself with muster
	// under its own name (the manager charts render their MCPServer CR with
	// the forward-token auth block; the Kubernetes MCP's was waited for
	// above): reachable proves the pod serves MCP through the bridge.
	if err := waitSidecarMCPServers(ctx, cfg, sidecars); err != nil {
		return err
	}

	// The Workflow CRD ships with muster, so this has to land after the
	// install. A muster with no workflows leaves the Backstage muster plugin's
	// main tab empty, which reads as "the plugin is broken" rather than
	// "nothing to show".
	step("Creating the demo workflow")
	if _, err := applyManifests(ctx, demoWorkflow); err != nil {
		return err
	}
	// The per-server OAuth sign-in fixture (oauthfixture.go) — after the
	// install for the same CRD reason.
	if err := ensureOAuthFixture(cfg); err != nil {
		return err
	}
	// A lab made before the infrastructure families (infrastructure.go)
	// loses the fake-fleet members an earlier release created.
	if err := removeRetiredFixture(ctx); err != nil {
		return err
	}
	// GitHub's hosted MCP server (githubmcp.go), off by default; same CRD
	// reason.
	if err := ensureGitHubMCP(cfg); err != nil {
		return err
	}
	// devctl's MCP server (devctl.go), off by default; same CRD reason.
	if err := ensureDevctl(cfg); err != nil {
		return err
	}
	// The agents' model key. The default ModelConfig (defaultmodel.go)
	// references this secret; agent pods mount it at run time, so it can land
	// after the install — which it must, since the chart itself creates the
	// kagent namespace and the ModelConfig CRD. The Secret always exists after
	// this (anthropic.go: the recorded source, the host environment, else the
	// placeholder). On a chart that declares no model the lab's own
	// ModelConfigs follow it (platformmodels.go), before anything names them;
	// then the default is waited for until it resolves the Secret: an agent's
	// Harness refuses every template on a reference it cannot resolve.
	if cfg.Platform.Agents {
		step("Wiring the agents to Anthropic (ModelConfig %s, model %s)", renderedDefaultModelConfig(cfg), cfg.AIModel)
		if _, err := ensureAnthropicSecret(cfg); err != nil {
			return err
		}
		if err := ensurePlatformModels(cfg); err != nil {
			return err
		}
		if err := waitDefaultModelConfigResolved(cfg); err != nil {
			return err
		}
		// The extra ModelConfigs from platform.extraModels (self-hosted
		// endpoints, OpenRouter, Gemini, ...) — after the install for the same
		// reason as the Secret above: the chart owns the kagent namespace and
		// the ModelConfig CRD. The host model servers' models are
		// model-manager's own ModelConfigs, for every backend it fronts.
		if err := ensureExtraModels(cfg); err != nil {
			return err
		}
	}
	// The default organization (organizations.go): after the platform's
	// model key, which the organization's model is placed from the same way.
	orgNamespace := ""
	if cfg.OrganizationsEnabled() {
		if orgNamespace, err = ensureDefaultOrganization(cfg); err != nil {
			return err
		}
	} else if why := cfg.OrganizationsInactive(); why != "" {
		note("no default organization: %s", why)
	}

	// The public URL runs client -> agentgateway edge -> muster: reaching it
	// proves the Gateway is programmed, the data-plane pod serves TLS with the
	// lab wildcard cert, and the /-route forwards to muster. Retry rather than
	// probing once: the component releases are Ready, but the controller
	// creates the data-plane pod asynchronously after the Gateway lands, and
	// muster's HTTP listener accepts slightly later.
	step("Waiting for muster through the edge on %s", cfg.MusterBaseURL())
	client, err := labHTTPClient(3 * time.Second)
	if err != nil {
		return err
	}
	reachable := waitFor(60, 3*time.Second, func() bool {
		return httpUp(client, cfg.MusterBaseURL()+"/.well-known/oauth-authorization-server")
	})

	if reachable {
		if err := ensureMusterValidatesTokens(cfg); err != nil {
			return err
		}
	}

	reach := fmt.Sprintf("muster is live on %s (through the agentgateway edge)", cfg.MusterBaseURL())
	if !reachable {
		reach = fmt.Sprintf(`muster is NOT reachable on %s after 3 minutes.
  If 'docker port %s' shows no %d line, this cluster
  predates the edge port mapping and must be recreated (agentlab down && agentlab up).
  Otherwise check the edge (kubectl -n %s get gateway,pods) and 'agentlab logs muster'.
  Direct (edge-bypassing) stopgap: %s`,
			cfg.MusterBaseURL(), cfg.ControlPlaneNode(), cfg.Platform.GatewayPort,
			platformNamespace, cfg.MusterDirectURL())
	}

	backstageHint := "  Backstage is disabled (backstage.enabled in agentlab.yaml)."
	// Whether the portal answered decides the open question at the end of the
	// summary (prompt.go): an unreachable portal is not worth a browser tab.
	portalUp := false
	if cfg.Backstage.Enabled {
		// The release is Ready; this proves the route through the edge and
		// Backstage's own listener.
		step("Waiting for Backstage on %s", cfg.BackstageBaseURL())
		portalUp = waitFor(60, 3*time.Second, func() bool { return httpUp(client, cfg.BackstageBaseURL()) })
		if portalUp {
			backstageHint = fmt.Sprintf("  Backstage: %s (Sign In -> Dex; users and passwords in %s)",
				cfg.BackstageBaseURL(), config.File)
		} else {
			backstageHint = fmt.Sprintf(`  Backstage is NOT reachable on %s.
  Check 'agentlab pods -n %s' and 'agentlab logs backstage'.`,
				cfg.BackstageBaseURL(), platformNamespace)
		}
	}

	agentsHint := "  Agents (kagent) are disabled (platform.agents in agentlab.yaml)."
	if cfg.Platform.Agents {
		// The kagent release is Ready, so the NodePort answers as soon as
		// kube-proxy programs it — a short retry suffices.
		step("Waiting for the kagent UI on %s", cfg.KagentUIBaseURL())
		uiUp := waitFor(10, 2*time.Second, func() bool {
			return httpUp(client, cfg.KagentUIBaseURL())
		})
		if uiUp {
			agentsHint = fmt.Sprintf("  Agents (kagent) run with model %s%s; UI: %s",
				cfg.AIModel, extraModelsHint(cfg.Platform.ExtraModels), cfg.KagentUIBaseURL())
		} else {
			agentsHint = fmt.Sprintf(`  Agents (kagent) run with model %s, but the UI is NOT reachable on %s.
  If 'docker port %s' shows no %d line, this cluster
  predates the kagent UI port mapping and must be recreated (agentlab down && agentlab up).
  Stopgap: kubectl -n kagent port-forward svc/kagent-ui %d:8080`,
				cfg.AIModel, cfg.KagentUIBaseURL(), cfg.ControlPlaneNode(),
				cfg.Platform.AgentsPort, cfg.Platform.AgentsPort)
		}
	}
	obsHint := "  Observability is disabled (platform.observability in agentlab.yaml)."
	if cfg.Platform.Observability {
		obsHint = "  Observability: Prometheus scrapes the cluster; muster serves it as x_prometheus_* tools (management_cluster: " + cfg.PrometheusMCPServerName() + ")\n" +
			"  (try asking Claude Code for a pod's CPU or memory)."
	}
	if roster.shipsSubstrate() {
		version, _ := helmReleaseVersion(substrateNamespace, substrateRelease)
		agentsHint += fmt.Sprintf("\n  Agent Substrate %s (the actors' runtime, from the chart) runs in %s: kubectl get workerpools,sandboxconfigs -A", orNone(version), substrateNamespace)
		for _, s := range substrate {
			agentsHint += "\n  " + s.String()
		}
	}
	if cfg.Platform.Agents {
		agentsHint += "\n" + organizationsHint(cfg, orgNamespace)
		agentsHint += "\n" + agentManagerCommitHint(agentManagerCommit)
	}
	fmt.Printf(`
%s
  %s
%s
%s

%s

%s
%s
%s
%s
%s
%s
%s
%s
%s%s`, header, reach, usersBlock(cfg), backstageHint, claudeCodeHint(cfg), agentsHint, modelManagerHint(cfg, backendEndpoints), servingHint(cfg), workspacesHint(cfg, workspacesChart, workspacesRegistrant), vmManagerHint(cfg), klausGatewayHint(cfg), devctlHint(cfg), obsHint, devImagesHint(cfg, dev), tryItBlock(cfg))
	// A field a hand wrote on a platform workload outlives this run, which
	// installs only what the releases render: kubectl's edits are put back
	// to the render (handfields.go), any other writer's named last, where the
	// run's reader looks (foreignfields.go).
	handErr := putBackHandFields(ctx)
	warnForeignFields(ctx)
	// Everything the platform runs is in the node now — record it so the next
	// boot side-loads instead of pulling.
	snapshotPreloadImages()
	if handErr != nil {
		return handErr
	}
	// The two steps the summary above only describes: on a terminal, ask
	// instead of telling (prompt.go). Optional to the last: whatever the
	// person answers, the platform is up and this returns nil.
	offerTrustAndOpen(cfg, offers, portalUp)
	return nil
}

// ensurePlatformSecrets creates the platform's generated secrets once
// (platformSecretsName) and leaves an existing Secret alone, except for the
// keys a newer lab introduced: a cluster created by an older lab lacks them,
// and Backstage's env would fail to resolve.
func ensurePlatformSecrets(ctx context.Context) error {
	if err := ensureSecret(platformNamespace, skillManagerDexClientSecretName, corev1.SecretTypeOpaque, map[string][]byte{
		"client-id":                    []byte(config.SkillManagerClientID),
		skillManagerDexClientSecretKey: []byte(config.SkillManagerClientSecret),
	}); err != nil {
		return err
	}
	exists, err := objectExists(ctx, gvrSecrets, platformNamespace, platformSecretsName)
	if err != nil {
		return err
	}
	if !exists {
		if err := ensureSecret(platformNamespace, platformSecretsName, corev1.SecretTypeOpaque, map[string][]byte{
			"dex-client-secret":       []byte(config.AgentPlatformClientSecret),
			backstageOIDCKey:          []byte(config.BackstageClientSecret),
			"registration-token":      []byte(randHex(32)),
			"oauth-encryption-key":    []byte(randBase64(32)),
			"valkey-password":         []byte(randHex(16)),
			backstageSessionSecretKey: []byte(randBase64(32)),
		}); err != nil {
			return err
		}
		note("created %s", platformSecretsName)
		return nil
	}
	note("%s already exists, leaving it alone", platformSecretsName)
	if !secretHasKey(platformNamespace, platformSecretsName, backstageOIDCKey) {
		patch := fmt.Sprintf(`{"stringData":{%q:%q}}`, backstageOIDCKey, config.BackstageClientSecret)
		if err := patchObject(ctx, gvrSecrets, platformNamespace, platformSecretsName, types.MergePatchType, []byte(patch)); err != nil {
			return err
		}
	}
	if !secretHasKey(platformNamespace, platformSecretsName, backstageSessionSecretKey) {
		patch := fmt.Sprintf(`{"stringData":{%q:%q}}`, backstageSessionSecretKey, randBase64(32))
		if err := patchObject(ctx, gvrSecrets, platformNamespace, platformSecretsName, types.MergePatchType, []byte(patch)); err != nil {
			return err
		}
		note("added %s to %s", backstageSessionSecretKey, platformSecretsName)
	}
	return nil
}

// applyRestartingOnChange applies a manifest and, when the apply created or
// changed anything, restarts the Deployment that reads the result at startup
// only — CoreDNS its Corefile — so a re-run
// with a changed render rolls the pod exactly once and an unchanged one
// leaves it alone. A Deployment that does not exist yet is not an error: a
// fresh install's first pod reads the final config. Reports whether it
// restarted.
func applyRestartingOnChange(ctx context.Context, manifest []byte, ns, deployment string) (bool, error) {
	results, err := applyManifests(ctx, manifest)
	if err != nil {
		return false, err
	}
	if !anyChanged(results) {
		return false, nil
	}
	if err := restartDeployment(ctx, ns, deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// refuseOlderLabShape stops an install onto a cluster an earlier agentlab
// built: the standalone umbrella under the same release name, or the Flux
// controllers the old lab installed itself in flux-system (the chart's own
// guard refuses a second Flux too, with a message about clusters that run
// Flux — this one names the actual cause). The lab has no in-place migration
// on purpose: the kind cluster is throwaway, and `agentlab down && agentlab
// up` is a clean five-minute slate. The other way out, `agentlab
// platform-down` then `agentlab platform`, keeps the cluster and Dex:
// platform-down removes both of the above (PlatformDown), and the component
// releases replace the umbrella's CRDs (`crds: CreateReplace`).
func refuseOlderLabShape() error {
	const fix = "run `agentlab down && agentlab up` (or `agentlab platform-down`, then `agentlab platform`)"
	if chartName, err := helmReleaseChart(platformNamespace, platformRelease); err == nil && chartName == "agent-platform-standalone" {
		return fmt.Errorf("this cluster runs the agent-platform-standalone umbrella an earlier agentlab installed;\n" +
			"the lab installs the agent-platform meta chart now and has no in-place migration:\n" + fix)
	}
	if legacyFluxInstalled() {
		return fmt.Errorf("this cluster runs the Flux controllers an earlier agentlab installed (release %s in %s);\n"+
			"the agent-platform chart brings its own engine and refuses a second Flux:\n"+fix, legacyFluxRelease, legacyFluxNamespace)
	}
	return nil
}

// legacyFluxInstalled reports whether the Flux controllers an earlier
// agentlab installed itself are on the cluster (release flux in flux-system).
func legacyFluxInstalled() bool {
	return helmReleaseExists(legacyFluxNamespace, legacyFluxRelease)
}

// removeLegacyArtifacts deletes what earlier agentlab versions left in the
// working directory (see legacyVendorDir and the constants next to it).
// Quiet when there is nothing; a failure to remove is a note, not an error —
// nothing reads any of them anymore.
func removeLegacyArtifacts() {
	for _, path := range []string{legacyVendorDir, legacyHelmPluginsDir, legacyFluxValues, legacyMCPPrometheusValues} {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			note("could not remove %s (left by an earlier agentlab; safe to delete by hand): %v", path, err)
			continue
		}
		note("removed %s (left by an earlier agentlab; nothing reads it anymore)", path)
	}
}

// platformReleaseStatus is one platform HelmRelease as helm-controller
// reports it: the Ready condition's status ("True", "False" or "" before the
// first reconcile) and its message. Also `agentlab status`'s -o json shape.
type platformReleaseStatus struct {
	Name    string `json:"name"`
	Ready   string `json:"ready"`
	Message string `json:"message,omitempty"`
}

// platformReleases lists the HelmReleases in the platform namespace — the
// component releases the meta chart rendered plus the lab's own
// (mcp-prometheus) — with their Ready condition.
func platformReleases() ([]platformReleaseStatus, error) {
	gvr, err := gvrFor(fluxHelmReleaseResource)
	if err != nil {
		return nil, err
	}
	items, err := listObjects(context.Background(), gvr, platformNamespace, "")
	if err != nil {
		return nil, err
	}
	releases := make([]platformReleaseStatus, 0, len(items))
	for i := range items {
		releases = append(releases, platformReleaseStatus{
			Name:    items[i].GetName(),
			Ready:   conditionStatus(&items[i], conditionReady),
			Message: conditionMessage(&items[i], conditionReady),
		})
	}
	return releases, nil
}

// waitPlatformReleases waits for every platform HelmRelease to be Ready and
// names the ones that are not, with helm-controller's own message. Helm's
// wait already covered them (kstatus), so this is normally instant; it is
// the readable report when it was not, and the guard against a release the
// wait could not see (one created after Helm returned).
func waitPlatformReleases() error {
	var pending []platformReleaseStatus
	var readErr error
	ready := waitFor(60, 5*time.Second, func() bool {
		var releases []platformReleaseStatus
		releases, readErr = platformReleases()
		if readErr != nil {
			return false
		}
		pending = pending[:0]
		for _, r := range releases {
			if r.Ready != conditionTrue {
				pending = append(pending, r)
			}
			// helm-controller gave up on this one: no point waiting out the
			// clock, the message says why.
			if r.Ready == condFalseStatus && strings.Contains(r.Message, "retries exhausted") {
				readErr = fmt.Errorf("HelmRelease %s failed: %s", r.Name, r.Message)
				return true
			}
		}
		return len(pending) == 0
	})
	if readErr != nil {
		return fmt.Errorf("%w\ncheck `kubectl -n %s describe helmrelease` and `agentlab logs <component>`", readErr, platformNamespace)
	}
	if !ready {
		var lines []string
		for _, r := range pending {
			lines = append(lines, fmt.Sprintf("  %s: Ready=%s %s", r.Name, orNone(r.Ready), r.Message))
		}
		return fmt.Errorf("platform HelmReleases not Ready after 5 minutes:\n%s\ncheck `kubectl -n %s describe helmrelease <name>` and `agentlab pods -n %s`",
			strings.Join(lines, "\n"), platformNamespace, platformNamespace)
	}
	return nil
}

// reportPlatformReleases notes the not-Ready platform HelmReleases after a
// failed install, so a timed-out wait reads as the component that held it up
// rather than a bare "timed out waiting".
func reportPlatformReleases() {
	releases, err := platformReleases()
	if err != nil {
		return
	}
	for _, r := range releases {
		if r.Ready != conditionTrue {
			note("HelmRelease %s: Ready=%s %s", r.Name, orNone(r.Ready), r.Message)
		}
	}
}

func orNone(s string) string {
	if s == "" {
		return "(none yet)"
	}
	return s
}

// devImagesHint lists the dev images in the boot summary, so a lab running a
// build of yours says so where you look first: the harness target with the
// registry ref the platform Harness pins, the agentgateway target with the
// ref the controller's proxies run.
func devImagesHint(cfg *config.Config, dev *devImages) string {
	if len(cfg.Platform.DevImages) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n  Dev images (platform.devImages; remove the entry and re-run `agentlab platform` to restore the chart's):\n")
	for _, name := range slices.Sorted(maps.Keys(cfg.Platform.DevImages)) {
		ref := cfg.Platform.DevImages[name]
		switch {
		case name == config.DevImageHarness && dev != nil && dev.harness != "":
			ref += "  (Harness " + platformHarness + " pins " + dev.harness + ")"
		case dev != nil && dev.coding[strings.TrimSuffix(name, "-harness")] != "":
			ref += "  (Harness " + strings.TrimSuffix(name, "-harness") + " pins " + dev.coding[strings.TrimSuffix(name, "-harness")] + ")"
		case name == agentgatewayComponent && dev != nil && dev.proxy != nil:
			ref += "  (the controller's proxies run " + dev.proxy.ref() + ")"
		}
		fmt.Fprintf(&b, "    %-24s %s\n", name, ref)
	}
	return b.String()
}

// noteDexLocalhostTargets reports the sidecar rule's outcome in the boot
// log: which Deployments get the bridge and by which key — or, with no
// component render to read, that none does and what that means. The
// roster's releases whose render was skipped (judgeRenderFailures) are
// named too: the rule never read their Deployments, so a server among them
// runs without the bridge.
func noteDexLocalhostTargets(roster *platformRoster, renders map[string]string, sidecars map[string][]dexLocalhostTarget) {
	unread := ""
	if skipped := roster.unrendered(renders); len(skipped) > 0 {
		unread = fmt.Sprintf("; not read, their renders were skipped: %s", strings.Join(skipped, ", "))
	}
	if len(sidecars) == 0 {
		if roster == nil {
			note("no component render to read, so no %s sidecar is patched: a server that validates the forwarded token cannot reach the lab Dex", dexLocalhostContainer)
		} else {
			note("no component render tells a pod the lab Dex address through a name it dials it by (%s): no %s sidecar to patch%s", strings.Join(dexDialNames, ", "), dexLocalhostContainer, unread)
		}
		return
	}
	var names []string
	for _, component := range slices.Sorted(maps.Keys(sidecars)) {
		for _, target := range sidecars[component] {
			name := target.deployment
			if name != component {
				name = component + "/" + name
			}
			names = append(names, name+" ("+target.key+")")
		}
	}
	note("%s sidecar on the %d Deployments told the lab Dex address: %s%s", dexLocalhostContainer, len(names), strings.Join(names, ", "), unread)
}

// noteAgentgatewayIPv4Targets reports patch 9's targets (postrenderers.go)
// in the boot log.
func noteAgentgatewayIPv4Targets(gateways map[string][]agentgatewayTarget) {
	var names []string
	for _, component := range slices.Sorted(maps.Keys(gateways)) {
		for _, t := range gateways[component] {
			name := component + "/" + t.kind + " " + t.name
			if t.container != "" {
				name += " (container " + t.container + ")"
			}
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		note("no component render runs agentgateway: no IPv4 bind to set")
		return
	}
	note("agentgateway binds IPv4 on the %d objects that run it: %s", len(names), strings.Join(names, ", "))
}

// waitSidecarMCPServers waits for muster to reach every server the sidecar
// rule selected (dexLocalhostTargets) that registers itself with muster under
// its Deployment's name — the manager charts render their MCPServer CR that
// way; mcp-kubernetes is the kubernetes family's member, registered as
// <cluster>-mcp-kubernetes by the connectivity chart and waited for by the
// caller. A target without a CR of its name is noted, not waited for.
func waitSidecarMCPServers(ctx context.Context, cfg *config.Config, sidecars map[string][]dexLocalhostTarget) error {
	gvr, err := gvrFor(musterMCPServerResource)
	if err != nil {
		return err
	}
	for _, component := range slices.Sorted(maps.Keys(sidecars)) {
		for _, target := range sidecars[component] {
			name := target.deployment
			if name == componentMCPKubernetes {
				continue
			}
			registered, err := objectExists(ctx, gvr, platformNamespace, name)
			if err != nil {
				return err
			}
			if !registered {
				note("Deployment %s carries the %s sidecar but registers no MCPServer of its name — nothing to wait for", name, dexLocalhostContainer)
				continue
			}
			step("Waiting for muster to reach %s", name)
			if err := waitMCPServerReachable(name); err != nil {
				return err
			}
		}
	}
	return nil
}

// waitMCPServerReachable is the wait for a server being usable through
// muster: muster reached it and a session can call it. Awaiting Session is a
// server muster serves per session (auth.forwardToken, tokenExchange) with no
// session connected yet; Auth Required one a session signs in to (OAuth), or a
// per-session server on a muster before 5.28.0, which spelled it that way;
// Connected one a session already uses. Every proof waiting for a server to
// be up takes this, not a single state.
//
// muster dials an MCPServer as soon as it exists; a backend that comes up
// later sits on muster's reconnect backoff (30 s doubling to a 2 m cap, muster
// internal/services/mcpserver/service.go InitialBackoff/MaxBackoff), which
// outlasts this wait. A Failed read therefore asks muster for a restart
// (spec.restartRequestedAt), which dials at once. A restart does not reset
// muster's failure count, so one that loses a race with the backend's
// endpoints lands back on the cap: the request repeats on a Failed read every
// mcpServerRestartInterval.
func waitMCPServerReachable(name string) error {
	var lastRequest time.Time
	return pollMCPServerState(name, func(state string) {
		if state != mcpServerStateFailed || time.Since(lastRequest) < mcpServerRestartInterval {
			return
		}
		lastRequest = time.Now()
		if err := requestMCPServerRestart(name, lastRequest.UTC().Format(time.RFC3339)); err != nil {
			note("could not ask muster to retry %s now (%v); waiting for its scheduled retry", name, err)
		}
	}, mcpServerReachableStates...)
}

// mcpServerRestartInterval spaces waitMCPServerReachable's restart requests:
// muster's initial backoff, and apart by more than the second-precision stamp
// muster compares.
var mcpServerRestartInterval = 30 * time.Second

// mcpServerReachableStates are the CR states of a server that answers: Failed
// is the state that means trouble.
var mcpServerReachableStates = []string{mcpServerStateConnected, mcpServerStateAwaitingSession, mcpServerStateAuthRequired}

// mcpServerWaitAttempts and mcpServerWaitInterval pace waitMCPServerState:
// two minutes, muster's reconnect backoff included.
var (
	mcpServerWaitAttempts = 40
	mcpServerWaitInterval = 3 * time.Second
)

// waitMCPServerState polls the MCPServer CR's status.state until it reads one
// of want; the error names every state accepted and the last one read.
func waitMCPServerState(name string, want ...string) error {
	return pollMCPServerState(name, func(string) {}, want...)
}

// pollMCPServerState is waitMCPServerState with onMiss called on every read
// that is not one of want.
func pollMCPServerState(name string, onMiss func(state string), want ...string) error {
	var state string
	var readErr error
	reached := waitFor(mcpServerWaitAttempts, mcpServerWaitInterval, func() bool {
		state, readErr = mcpServerState(name)
		if readErr == nil && slices.Contains(want, state) {
			return true
		}
		if readErr == nil {
			onMiss(state)
		}
		return false
	})
	if !reached {
		return notReached("MCPServer "+name, orList(want), state, readErr,
			fmt.Sprintf("check `agentlab logs muster`, `kubectl -n %s describe mcpservers.muster.giantswarm.io %s`\n"+
				"and the server's rollout: `kubectl -n %s get deploy,pods`", platformNamespace, name, platformNamespace))
	}
	note("MCPServer %s: %s", name, state)
	return nil
}

// mcpServerState reads one muster MCPServer's status.state in the platform
// namespace (musterMCPServerResource): "" before muster's first reconcile,
// the apiserver's error for a CR — or a CRD — that is not there.
func mcpServerState(name string) (string, error) {
	gvr, err := gvrFor(musterMCPServerResource)
	if err != nil {
		return "", err
	}
	obj, err := getObject(context.Background(), gvr, platformNamespace, name)
	if err != nil {
		return "", err
	}
	state, _, _ := unstructured.NestedString(obj.Object, "status", "state")
	return state, nil
}

// claudeCodeHint is the "point Claude Code at it" block of the platform-up
// output, adapted to whether the lab CA is in the system trust store
// (`agentlab trust` — probed only, never installed from here) and to the
// host's Node: NODE_USE_SYSTEM_CA replaces NODE_EXTRA_CA_CERTS on >= 22.15.
func claudeCodeHint(cfg *config.Config) string {
	var b strings.Builder
	if SystemTrusted() {
		b.WriteString("  Point Claude Code at it (browser login through Dex; the lab CA is trusted):\n")
		if nodeSupportsSystemCA() {
			b.WriteString("    export NODE_USE_SYSTEM_CA=1\n")
		} else {
			b.WriteString("    export NODE_EXTRA_CA_CERTS=" + absCAPath() + "   # Node >= 22.15 takes NODE_USE_SYSTEM_CA=1 instead\n")
		}
	} else {
		b.WriteString("  The lab CA is not in the system trust store: browsers warn on every lab\n")
		b.WriteString("  hostname and Node refuses the edge. One command fixes both (a sudo prompt,\n")
		b.WriteString("  reverted by `agentlab untrust`):\n")
		b.WriteString("    agentlab trust\n")
		b.WriteString("  Then point Claude Code at it (browser login through Dex):\n")
		if nodeSupportsSystemCA() {
			b.WriteString("    export NODE_USE_SYSTEM_CA=1   # without trusting: NODE_EXTRA_CA_CERTS=" + absCAPath() + "\n")
		} else {
			b.WriteString("    export NODE_EXTRA_CA_CERTS=" + absCAPath() + "\n")
		}
	}
	b.WriteString("    claude mcp add --transport http muster " + cfg.MusterBaseURL() + "/mcp\n")
	b.WriteString("    # then in Claude Code: /mcp -> authenticate")
	return b.String()
}

// ensureMusterValidatesTokens requires browser consent and an authorization-code
// exchange before exercising the MCP resource with its own access token.
func ensureMusterValidatesTokens(cfg *config.Config) error {
	step("Verifying muster issues and accepts an MCP access token after browser consent")
	var lastErr error
	if waitFor(3, 2*time.Second, func() bool {
		lastErr = musterTokenProbe(cfg)
		return lastErr == nil
	}) {
		note("muster validated its issued MCP access token")
		return nil
	}
	note("muster authorization probe failed (%v)", lastErr)
	note("known muster startup flake (HACKS.md U6) — replacing the muster pod once")
	ctx := context.Background()
	if err := restartDeployment(ctx, platformNamespace, componentMuster); err != nil {
		return err
	}
	if err := waitDeploymentRolledOut(ctx, platformNamespace, componentMuster, musterRestartTimeout); err != nil {
		return err
	}
	// The fresh pod redoes OIDC discovery (fast: Dex and valkey are up) and
	// its OAuth mux 503s meanwhile, so poll the probe rather than the log.
	if !waitFor(20, 3*time.Second, func() bool {
		lastErr = musterTokenProbe(cfg)
		return lastErr == nil
	}) {
		return fmt.Errorf("muster authorization probe failed after a restart: %w", lastErr)
	}
	note("muster validated its issued MCP access token after the restart")
	return nil
}

func randHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

func randBase64(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// ensureNodeImages checks that every ref is in the node's image list as the
// kubelet sees it (crictl), side-loads what is missing once more, and fails
// naming the ref when it still is not there — before the install, so a dev
// image the node never got is a one-line error with its fix rather than a
// five-minute helm-controller timeout and a rollback. A side-loaded tag has
// been seen to miss the node's image list on a first load when the image's
// ID was already there under another tag.
func ensureNodeImages(cfg *config.Config, refs []string) error {
	have, err := nodeImageTags(cfg.ControlPlaneNode())
	if err != nil {
		return fmt.Errorf("listing the node's images: %w", err)
	}
	missing := missingImages(have, refs)
	if len(missing) == 0 {
		return nil
	}
	note("%d dev images are not on the node yet (%s); side-loading them again", len(missing), strings.Join(missing, ", "))
	if _, err := kindLoadImages(cfg, missing); err != nil {
		note("side-loading again failed: %v", err)
	}
	if have, err = nodeImageTags(cfg.ControlPlaneNode()); err != nil {
		return fmt.Errorf("listing the node's images: %w", err)
	}
	if still := missingImages(have, refs); len(still) > 0 {
		return fmt.Errorf("dev images not on the node %s after side-loading: %s\n"+
			"check `docker image inspect <ref>` on the host, load it by hand\n"+
			"(`docker save --platform linux/<arch> <ref> | docker exec -i %s ctr --namespace=k8s.io images import --all-platforms -`),\n"+
			"then re-run `agentlab platform`", cfg.ControlPlaneNode(), strings.Join(still, ", "), cfg.ControlPlaneNode())
	}
	note("all %d dev images are on the node", len(refs))
	return nil
}

// missingImages is the subset of want that have does not list.
func missingImages(have, want []string) []string {
	var missing []string
	for _, ref := range want {
		if !slices.Contains(have, ref) {
			missing = append(missing, ref)
		}
	}
	return missing
}
