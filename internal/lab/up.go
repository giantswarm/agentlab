package lab

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/agentlab/internal/config"
)

// Up brings up the whole lab: certs, kind cluster, Dex, RBAC, an end-to-end
// OIDC verification, and then the components the configuration enables — the
// agent platform (the default; it is what the lab tests) and Backstage.
func Up(cfg *config.Config, offers Offers) error {
	// Before any real work: a docker VM too small for what this
	// configuration schedules leaves pods Pending forever (the scheduler
	// refuses CPU requests that do not fit — resources.go), and the symptom
	// would be an install timing out on agentgateway, minutes from now —
	// after a five-minute cluster boot, the wrong moment. Refused here, with
	// the fix and the numbers — for what the chart about to be installed
	// ships (its rendered roster: Agent Substrate and the platform Postgres
	// come with the agents on the 4.x line), not for a version's folklore.
	//
	// The dev channel is resolved first: the render must judge the build the
	// install will use, not the one the last run recorded (platformUp
	// resolves too, for the standalone entry point, and finds it done).
	if cfg.Platform.Enabled {
		if changed, err := ResolveChartVersion(cfg); err != nil {
			return err
		} else if changed {
			if err := cfg.Save(); err != nil {
				return err
			}
		}
	}
	if cfg.Platform.Enabled {
		if err := cfg.CheckValuesFiles(); err != nil {
			return err
		}
	}
	// A cluster about to be created binds every host port of the
	// configuration and takes the issuer it records; an existing one already
	// holds its own.
	clusterExists, err := moveIssuerUnderDomain(cfg)
	if err != nil {
		return err
	}
	// The certificates first: the pre-boot render reads the CA bundle
	// (trustBundleFile) the platform values carry.
	if err := GenCerts(cfg.Platform.Domain, false); err != nil {
		return err
	}
	if err := writeIssuerFiles(cfg); err != nil {
		return err
	}
	topology, err := platformTopologyFor(cfg)
	if err != nil {
		return err
	}
	if err := preflightRuntimeResources(cfg, topology); err != nil {
		return err
	}
	if !clusterExists {
		if err := checkHostPortsFree(cfg); err != nil {
			return err
		}
	}

	// Pure network work that needs no cluster starts first, so it overlaps
	// with cluster creation: pulling the Dex image plus the last boot's
	// images into the host docker cache (which survives `down`).
	pulled := pullLabImages(cfg)
	dexReady := pullDexImage(cfg)

	kindCfg, _, err := renderManifest(cfg, "kind-config.yaml.tmpl")
	if err != nil {
		return err
	}
	rbac, _, err := renderManifest(cfg, "rbac.yaml.tmpl")
	if err != nil {
		return err
	}

	if clusterExists {
		step("kind cluster %q already exists", cfg.ClusterName)
		// Its node may be exited — what a `down` that lost its race with
		// docker leaves behind (node.go); the kubeconfig read below would
		// fail on it with an opaque docker exec error.
		if err := ensureNodeRunning(cfg); err != nil {
			return err
		}
		warnUnguardedNode(cfg.ControlPlaneNode())
		if err := checkClusterIssuer(cfg); err != nil {
			return err
		}
		if err := checkClusterNodes(cfg); err != nil {
			return err
		}
	} else {
		if err := writeNodeFiles(); err != nil {
			return err
		}
		hostKernel := hostKernelSettings()
		step("Creating kind cluster %q (%s)", cfg.ClusterName, kindNodeImageTag())
		if err := kindCreateCluster(cfg.ClusterName, kindCfg); err != nil {
			return err
		}
		warnHostKernelChanges(hostKernel)
	}
	// Podman starts the nodes at its default pids limit, below what a full
	// lab runs (nodepids.go); never a reason to stop.
	ensureNodePidsLimit(cfg)
	// The nodes pull gsoci through the registry mirror the labs on this
	// machine share before anything pulls (Dex first); off, their hosts.toml
	// goes (mirror.go). Never a reason to stop: the nodes fall back to gsoci.
	ensureRegistryMirror(cfg)
	// The bandwidth shaper caps what that mirror downloads by the uplink's
	// latency (shaper.go); off by default, and never a reason to stop.
	ensureShaper(cfg)
	// From here on the embedded Helm and the Kubernetes client run against
	// the cluster's exported kubeconfig (restclient.go, kube.go), the one
	// file they are built from. The user's own kubeconfig and current-context
	// are never touched: the embedded kind writes the admin kubeconfig to
	// state/kubeconfig (kind.go), and re-reading it off the node here covers a
	// cluster that already existed too.
	if err := useClusterKubeconfig(cfg); err != nil {
		return err
	}
	// A kind-<lab> context an earlier kind left in the default kubeconfig
	// carries the previous cluster's CA once the lab is recreated.
	if fresh, err := kindKubeconfig(cfg.ClusterName); err == nil {
		dropStaleKindContext(cfg.ClusterName, fresh)
	}

	step("Deploying Dex")
	// Namespace and TLS secret land before the Deployment so the pod never
	// waits on a missing volume on first boot.
	if err := ensureNamespace(componentDex); err != nil {
		return err
	}
	dexCert, dexKey := dexServingPair(cfg)
	if err := ensureSecretFromFiles(componentDex, "dex-tls", map[string]string{
		"tls.crt": dexCert,
		"tls.key": dexKey,
	}); err != nil {
		return err
	}
	sideloadDexImage(cfg, dexReady)
	// The bulk side-load starts only now, with the Dex image in the node: it
	// runs while Dex rolls out and the OIDC chain is verified, and is joined
	// before the platform install, which is what actually needs it. Started
	// any earlier it is what the Dex image queues behind — an import of
	// everything the last boot ran, minutes long — with the boot log stuck on
	// "Deploying Dex" meanwhile.
	loaded := loadLabImages(cfg, pulled)
	if err := ApplyDex(cfg); err != nil {
		return err
	}

	step("Applying RBAC bound to OIDC groups")
	if _, err := applyManifests(context.Background(), rbac); err != nil {
		return err
	}

	step("Waiting for the issuer to answer on %s", cfg.Issuer())
	client, err := labHTTPClient(10 * time.Second)
	if err != nil {
		return err
	}
	if !waitFor(60, 2*time.Second, func() bool {
		return httpUp(client, cfg.Issuer()+"/.well-known/openid-configuration")
	}) {
		return fmt.Errorf("issuer never answered on %s", cfg.Issuer())
	}
	note("issuer is up")

	// No apiserver bounce needed: since (at least) Kubernetes 1.35 the OIDC
	// authenticator retries discovery every 10s forever (oidc.go "initializing
	// plugin" errors until Dex answers), so this loop just waits out the next
	// retry tick. The token is fetched once — the issuer already answers, so
	// only the apiserver side needs polling.
	step("Verifying the end-to-end OIDC chain")
	admin := cfg.AdminUser()
	tok, err := passwordGrant(cfg, config.KubernetesClientID, config.KubernetesClientSecret,
		admin.Email, admin.Password, "openid email groups")
	if err != nil {
		return err
	}
	// A config that carries ONLY the token: the admin client certificate of
	// the kind kubeconfig would win over it (kube.go, tokenConfig).
	probe, err := tokenConfig(tok)
	if err != nil {
		return err
	}
	var username string
	var groups []string
	verified := waitFor(30, 2*time.Second, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var err error
		username, groups, err = whoAmI(ctx, probe)
		return err == nil
	})
	if !verified {
		return fmt.Errorf("apiserver still rejects Dex tokens; check the apiserver log for oidc.go lines")
	}
	note("apiserver accepts Dex tokens: %s is %s in %s", admin.Email, username, strings.Join(groups, ", "))

	reportPreload(loaded)
	if cfg.Platform.Enabled {
		// Backstage deploys as part of the platform (the chart's backstage
		// component), through the same agentgateway edge. One summary per
		// boot: the platform path prints it — users, URLs and try-it
		// commands together — once everything is actually up.
		if err := platformUp(cfg, "Lab is up.", offers); err != nil {
			return err
		}
	} else {
		fmt.Println()
		fmt.Println("Lab is up.")
		fmt.Print(usersBlock(cfg))
		fmt.Print(tryItBlock(cfg))
		// The platform summary carries its own, more complete trust hint.
		if !SystemTrusted() {
			fmt.Println()
			fmt.Println("  The browser will warn on the Dex login page (lab-CA certificate). One-time")
			fmt.Println("  fix, reverted by `agentlab untrust`:  agentlab trust")
		}
		// Bookkeeping this boot earned goes in before the question: in
		// accessible mode the prompt reads lines, so a Ctrl-C there is a real
		// SIGINT that ends the process (platformUp snapshots first for the
		// same reason). No portal without the platform (config.Validate), so
		// this path can only offer the trust step.
		snapshotPreloadImages()
		offerTrustAndOpen(cfg, offers, false)
		return nil
	}
	snapshotPreloadImages()
	return nil
}

// usersBlock and tryItBlock are the "what to do next" tail of every boot
// summary — the configured identities and the commands that exercise them.
// Both start with a blank separator line and end with a newline so callers
// can concatenate them between other summary sections.
func usersBlock(cfg *config.Config) string {
	var b strings.Builder
	b.WriteString("\n  Users:\n")
	for _, u := range cfg.Users {
		fmt.Fprintf(&b, "    %-22s groups: %s\n", u.Email, strings.Join(u.Groups, ", "))
	}
	return b.String()
}

func tryItBlock(cfg *config.Config) string {
	var cmds [][2]string
	// The names come from the open table (open.go), so a renamed target
	// cannot leave a Try it line that refuses when run.
	if cfg.Backstage.Enabled {
		cmds = append(cmds, [2]string{"agentlab open " + openTargetPortal, "the portal in the browser"})
	}
	if cfg.Platform.Enabled && cfg.Platform.Agents {
		cmds = append(cmds, [2]string{"agentlab open " + openTargetAgents, "the kagent UI in the browser"})
	}
	cmds = append(cmds,
		[2]string{"agentlab login " + cfg.AdminUser().Email, "headless, prints the token claims"},
		[2]string{"agentlab login --browser", "real browser login screen"},
		[2]string{"agentlab test", "full RBAC assertion run"},
	)
	if cfg.Platform.Enabled {
		cmds = append(cmds, [2]string{"agentlab platform-test", "headless smoke test of the whole platform"})
	}
	if cfg.ModelManagerEnabled() {
		cmds = append(cmds, [2]string{"agentlab models-test", "pull -> ModelConfig -> agent turn -> unload -> delete, through the platform"})
	}
	if cfg.VMManagerEnabled() {
		cmds = append(cmds, [2]string{"agentlab vm-manager-test", "vm-manager (the VM provisioner as a pod of the node) as the person: 401 anonymous -> get_host -> create_vm -> ready -> delete_vm, through muster"})
	}
	if cfg.Platform.Enabled && cfg.Platform.Agents {
		cmds = append(cmds, [2]string{"agentlab agents-test", "agent-manager as the caller: create -> ready -> update -> delete, a viewer refused, the ServiceAccount without RBAC, and a golden whose skill comes from a private repository"})
	}
	if cfg.WorkspacesEnabled() {
		cmds = append(cmds, [2]string{"agentlab workspaces-test", "a read-write-many claim, a shared clone per session sub-path, the sessions isolated, the read-only mounts refusing writes, the controller endpoint refused without Substrate's certificate, a claude Session admitted on the volume with a workspace grant"})
	}
	width := 0
	for _, c := range cmds {
		width = max(width, len(c[0]))
	}
	var b strings.Builder
	b.WriteString("\n  Try it:\n")
	for _, c := range cmds {
		fmt.Fprintf(&b, "    %-*s   # %s\n", width, c[0], c[1])
	}
	return b.String()
}

// ApplyDex renders manifests with the input checksum stamped into the pod
// template, applies them, and waits for the rollout. The checksum covers the
// rendered manifest AND the served cert, so editing the config or regenerating
// certs rolls the pod, while an unchanged re-apply is a pure no-op (no
// throwaway ReplicaSet). The GitHub connector renders once its client Secret
// is in place (githubsignin.go), its version in the render, so placing or
// rotating the client secret rolls the pod too. Shared by Up, `agentlab
// platform` and `agentlab reload`.
func ApplyDex(cfg *config.Config) error {
	return applyDexWith(cfg, "")
}

// applyDexWith is ApplyDex with the ID token lifetime idTokenExpiry, ""
// for Dex's default.
func applyDexWith(cfg *config.Config, idTokenExpiry string) error {
	if err := useClusterKubeconfig(cfg); err != nil {
		return err
	}
	signIn, err := gitHubSignInFor(cfg)
	if err != nil {
		return err
	}
	if err := ensureA2AEntryDexCA(cfg); err != nil {
		return err
	}
	stamped, _, err := renderManifestWith(cfg, "dex.yaml.tmpl", func(d *tmplData) {
		d.GitHubSignIn = signIn
		d.DexIDTokenExpiry = idTokenExpiry
	})
	if err != nil {
		return err
	}
	if _, err := applyManifests(context.Background(), stamped); err != nil {
		return err
	}
	if signIn != nil {
		note("GitHub sign-in on: connector %s with client %s; the App's callback URL is %s", signIn.ConnectorID, signIn.ClientID, signIn.RedirectURI)
	}
	step("Waiting for Dex to become ready")
	return waitDeploymentRolledOut(context.Background(), componentDex, componentDex, 120*time.Second)
}

// kindClusterExists reports whether kind knows a cluster by that name — its
// node containers exist, running or not (node.go). A cluster list the
// container engine does not answer is its error, not "no cluster".
func kindClusterExists(name string) (bool, error) {
	clusters, err := kindClusters()
	if err != nil {
		return false, err
	}
	return slices.Contains(clusters, name), nil
}

// moveIssuerUnderDomain looks the lab's cluster up and returns whether it
// exists. For a cluster about to be created, from a configuration that still
// records the localhost issuer of a cluster created before, it records the
// issuer under the platform domain (platform.issuerOnDomain): the apiserver
// reads the issuer only at creation, so this is the one moment it can move,
// and under the domain every pod reaches it on Dex's Service, a private
// address the platform's OAuth resource servers fetch its keys from — a
// loopback one they refuse. An existing cluster keeps the issuer it was
// created with (checkClusterIssuer). A cluster list the container engine does
// not answer moves nothing and returns its error: the cluster may exist, and
// an issuer moved past it would leave the next `up` refusing that cluster.
func moveIssuerUnderDomain(cfg *config.Config) (clusterExists bool, err error) {
	clusterExists, err = kindClusterExists(cfg.ClusterName)
	if err != nil || clusterExists || cfg.Platform.IssuerOnDomain {
		return clusterExists, err
	}
	from := cfg.Issuer()
	cfg.Platform.IssuerOnDomain = true
	if err := cfg.Save(); err != nil {
		return false, err
	}
	if to := cfg.Issuer(); to != from {
		note("issuer %s replaces %s: the new cluster's pods reach it on Dex's Service through cluster DNS (platform.issuerOnDomain)", to, from)
	}
	return false, nil
}

// checkClusterIssuer refuses an existing cluster whose apiserver pins
// another issuer than the configuration's: the OIDC flags are fixed at
// `kind create`, so an issuer host (platform.issuerOnDomain, platform.tls),
// domain or dexPort change on a running lab would
// leave every token rejected behind a Dex that answers fine.
func checkClusterIssuer(cfg *config.Config) error {
	node := cfg.ControlPlaneNode()
	manifest, err := outputQuiet(dockerBin, "exec", node, "cat", "/etc/kubernetes/manifests/kube-apiserver.yaml")
	if err != nil {
		return fmt.Errorf("reading the apiserver's OIDC flags off node %s: %w", node, err)
	}
	issuer, ok := apiserverFlag(manifest, oidcIssuerFlag)
	if !ok {
		return fmt.Errorf("node %s's apiserver manifest carries no %s flag", node, oidcIssuerFlag)
	}
	if issuer != cfg.Issuer() {
		return fmt.Errorf("cluster %q was created for the issuer %s, the configuration's is %s (platform.issuerOnDomain and platform.tls put it under platform.domain): the apiserver reads it only at creation, so recreate the lab (`agentlab down`, then `agentlab up`)", cfg.ClusterName, issuer, cfg.Issuer())
	}
	return checkClusterOIDCCA(cfg, node, manifest)
}

// checkClusterOIDCCA refuses an externally provisioned pair (platform.tls)
// that the existing cluster's apiserver cannot verify the issuer with: its
// OIDC CA file is fixed at `kind create` like the issuer, and an apiserver
// created without a pair names the lab CA (ca.crt), which a pair from
// another CA does not chain to — Dex would serve the pair, and from the
// apiserver's next start every token would be refused. The file is read
// through the node's mount of certs/ after writeIssuerFiles, so it is what
// the apiserver reads when it starts. Without a pair Dex serves the lab-CA
// leaf, which both CA files verify.
func checkClusterOIDCCA(cfg *config.Config, node, manifest string) error {
	if !cfg.Platform.TLS.Set() {
		return nil
	}
	caFile, ok := apiserverFlag(manifest, oidcCAFileFlag)
	if !ok {
		return fmt.Errorf("node %s's apiserver manifest carries no %s flag", node, oidcCAFileFlag)
	}
	name, ok := strings.CutPrefix(caFile, nodeCertsDir+"/")
	if !ok || strings.Contains(name, "/") {
		return fmt.Errorf("node %s's apiserver verifies the issuer with %s, a file outside the lab's certs/ (%s on the node)", node, caFile, nodeCertsDir)
	}
	bundle, err := os.ReadFile(filepath.Join(filepath.Dir(caCertPath), name)) // #nosec G304 -- one file name in the lab's certs/
	if err != nil {
		return fmt.Errorf("reading %s, the OIDC CA file of node %s's apiserver: %w", caFile, node, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(bundle) {
		return fmt.Errorf("%s, the OIDC CA file of node %s's apiserver, holds no PEM certificate", caFile, node)
	}
	chain, err := pemCertificates(cfg.Platform.TLS.CertFile)
	if err != nil {
		return err
	}
	block, _ := pem.Decode(chain)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("%s: %w", cfg.Platform.TLS.CertFile, err)
	}
	intermediates := x509.NewCertPool()
	intermediates.AppendCertsFromPEM(chain)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, DNSName: cfg.DexHost()}); err != nil {
		return fmt.Errorf("cluster %q's apiserver verifies the issuer with %s, which does not verify platform.tls's certificate %s for %s (%v): the apiserver reads that file name only at creation, so recreate the lab for this certificate (`agentlab down`, then `agentlab up`)",
			cfg.ClusterName, caFile, cfg.Platform.TLS.CertFile, cfg.DexHost(), err)
	}
	return nil
}

// checkClusterNodes refuses an existing cluster whose nodes are not the
// configuration's — a substrateNodes change on a running lab: kind fixes the
// nodes at `kind create`, and a values render pinning Substrate to workers
// the cluster lacks would leave atelet and every worker Pending.
func checkClusterNodes(cfg *config.Config) error {
	have, err := kindNodeNames(cfg.ClusterName)
	if err != nil {
		return err
	}
	want := append([]string{cfg.ControlPlaneNode()}, cfg.SubstrateNodeNames()...)
	slices.Sort(have)
	slices.Sort(want)
	if !slices.Equal(have, want) {
		return fmt.Errorf("cluster %q has the nodes %s, substrateNodes: %d wants %s: kind fixes the nodes at creation, so recreate the lab (`agentlab down`, then `agentlab up`)",
			cfg.ClusterName, strings.Join(have, ", "), cfg.SubstrateNodes, strings.Join(want, ", "))
	}
	return nil
}

// The apiserver's OIDC flags the lab checks on an existing cluster, as the
// kind config renders them (kind-config.yaml.tmpl).
const (
	oidcIssuerFlag = "--oidc-issuer-url="
	oidcCAFileFlag = "--oidc-ca-file="
)

// nodeCertsDir is where the node mounts the lab's certs/
// (kind-config.yaml.tmpl), the directory of the apiserver's OIDC CA file.
const nodeCertsDir = "/etc/kubernetes/pki/dex"

// apiserverFlag is the value of a flag ("--name=") of a kube-apiserver
// static pod manifest.
func apiserverFlag(manifest, flag string) (string, bool) {
	for line := range strings.Lines(manifest) {
		if _, value, ok := strings.Cut(strings.TrimSpace(line), flag); ok {
			return value, true
		}
	}
	return "", false
}
