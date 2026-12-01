package lab

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/agentlab/internal/config"
)

// The A2A server's entry for outside applications
// (platform.klausGateway.a2aEntry, docs/a2a-entry.md): an application's
// backend sends its own token to the edge, agentgateway checks it against
// one of two issuers and exchanges it at the lab Dex (RFC 8693) for a
// platform token, and klaus-gateway's A2A server starts the Session as that
// identity. The lab issuer is the lab Dex itself, its applications Dex
// clients with client_credentials; the outside issuer is a second Dex in the
// platform namespace on the edge, the stand-in for a customer's identity
// provider, whose groups the exchange connector prefixes. Every name and
// secret here is the lab's own and guards nothing real.
const (
	a2aEntryLabel      = "agentlab.giantswarm.io/fixture"
	a2aEntryLabelValue = "a2a-entry"

	// a2aEntryHostPrefix is the entry's hostname under the domain;
	// a2aEntryIdPPrefix the outside issuer's.
	a2aEntryHostPrefix = "a2a"
	a2aEntryIdPPrefix  = "a2a-idp"

	// The issuers as the entry and its Agent Card name them.
	a2aEntryLabIssuerName     = "lab"
	a2aEntryOutsideIssuerName = "outside"

	// The lab Dex's exchange connectors, one per issuer, and the prefix the
	// outside one puts on the outside issuer's groups.
	a2aEntryLabConnector     = "a2a-lab"
	a2aEntryOutsideConnector = "a2a-outside"
	a2aEntryOutsidePrefix    = "a2a-outside:"

	// a2aEntryAudience is the client an application's token is issued for
	// at either issuer (its audience); the exchange connectors log in as it.
	a2aEntryAudience       = "a2a-audience"
	a2aEntryAudienceSecret = "a2a-audience-lab-secret" // #nosec G101 -- static throwaway lab credential, by design

	// The exchange client agentgateway exchanges as, the platform audience
	// klaus-gateway checks, and the Secret the chart reads the exchange
	// client's secret from.
	a2aEntryExchangeClient       = "klaus-gateway-exchange"
	a2aEntryExchangeSecret       = "klaus-gateway-exchange-lab-secret" // #nosec G101 -- static throwaway lab credential, by design
	a2aEntryExchangeSecretName   = "agentlab-a2a-entry-exchange"       // #nosec G101 -- a Secret's name
	a2aEntryExchangeSecretKey    = "clientSecret"                      // #nosec G101 -- a key's name
	a2aEntryPlatformAudience     = "klaus-gateway"
	a2aEntryPlatformAudienceText = "klaus-gateway-lab-secret" // #nosec G101 -- static throwaway lab credential, by design

	// The outside issuer: a Dex Deployment, its Service and config Secret,
	// and the lab Dex's CA Secret its exchange connectors read.
	a2aEntryIdPName       = "agentlab-a2a-idp"
	a2aEntryIdPPort       = 5556
	a2aEntryDexCASecret   = "dex-a2a-entry-ca" // #nosec G101 -- a Secret's name
	a2aEntryDexCAMountDir = "/etc/dex/a2a-entry"

	// The groups the applications carry: one every proof application holds,
	// one per organization of the permission matrix.
	a2aEntryAppsGroup = "a2a-entry-apps"
	a2aEntryOrgAGroup = "a2a-entry-org-a"
	a2aEntryOrgBGroup = "a2a-entry-org-b"

	// The proof applications' client IDs.
	a2aEntryAppID      = "a2a-app"
	a2aEntryAppAID     = "a2a-app-a"
	a2aEntryAppBID     = "a2a-app-b"
	a2aEntryAppOtherID = "a2a-app-other"
)

// a2aEntryApp is one proof application: a Dex client with
// client_credentials, its groups, and whether the entry accepts its tokens.
type a2aEntryApp struct {
	ID, Secret string
	Groups     []string
	Allowed    bool
}

// The proof applications of each issuer. a2a-app-other is a client the entry
// does not accept; the outside issuer has no organization B application.
var (
	a2aEntryLabApps = []a2aEntryApp{
		{ID: a2aEntryAppID, Secret: "a2a-app-lab-secret", Groups: []string{a2aEntryAppsGroup}, Allowed: true},    // #nosec G101 -- static throwaway lab credential, by design
		{ID: a2aEntryAppAID, Secret: "a2a-app-a-lab-secret", Groups: []string{a2aEntryOrgAGroup}, Allowed: true}, // #nosec G101 -- static throwaway lab credential, by design
		{ID: a2aEntryAppBID, Secret: "a2a-app-b-lab-secret", Groups: []string{a2aEntryOrgBGroup}, Allowed: true}, // #nosec G101 -- static throwaway lab credential, by design
		{ID: a2aEntryAppOtherID, Secret: "a2a-app-other-lab-secret", Groups: []string{a2aEntryAppsGroup}},        // #nosec G101 -- static throwaway lab credential, by design
	}
	a2aEntryOutsideApps = []a2aEntryApp{
		{ID: a2aEntryAppID, Secret: "a2a-app-outside-secret", Groups: []string{a2aEntryAppsGroup}, Allowed: true},    // #nosec G101 -- static throwaway lab credential, by design
		{ID: a2aEntryAppAID, Secret: "a2a-app-a-outside-secret", Groups: []string{a2aEntryOrgAGroup}, Allowed: true}, // #nosec G101 -- static throwaway lab credential, by design
		{ID: a2aEntryAppOtherID, Secret: "a2a-app-other-outside-secret", Groups: []string{a2aEntryAppsGroup}},        // #nosec G101 -- static throwaway lab credential, by design
	}
)

// a2aEntryValues is what the templates render for the entry: dex.yaml.tmpl
// (clients, connectors), agent-platform-values.yaml.tmpl (the chart's
// a2aServer block) and a2a-entry.yaml.tmpl (the outside issuer).
type a2aEntryValues struct {
	Hostname, LabIssuer, OutsideIssuer, OutsideHost string
	IdPName                                         string
	IdPPort                                         int
	DexImage                                        string
	LabCASecret, DexCASecret, DexCAMountDir         string
	LabConnector, OutsideConnector, OutsidePrefix   string
	Audience, AudienceSecret                        string
	ExchangeClient, ExchangeSecret                  string
	ExchangeSecretName, ExchangeSecretKey           string
	PlatformAudience, PlatformAudienceSecret        string
	KubernetesAudience, DexKeysHost                 string
	LabApps, OutsideApps                            []a2aEntryApp
	LabAllowed, OutsideAllowed                      []string
	LabGroups, OutsideGroups                        []string
	LabPeers, OutsidePeers                          string
	Label, LabelValue                               string
}

// a2aEntryValuesFor is the entry's template values, nil while
// platform.klausGateway.a2aEntry is off or the lab cannot run it.
func a2aEntryValuesFor(cfg *config.Config) *a2aEntryValues {
	if !cfg.A2AEntryEnabled() {
		return nil
	}
	outside := cfg.GatewayURL(a2aEntryIdPPrefix)
	return &a2aEntryValues{
		Hostname:               a2aEntryHostPrefix + "." + cfg.Platform.Domain,
		LabIssuer:              cfg.Issuer(),
		OutsideIssuer:          outside,
		OutsideHost:            a2aEntryIdPPrefix + "." + cfg.Platform.Domain,
		IdPName:                a2aEntryIdPName,
		IdPPort:                a2aEntryIdPPort,
		DexImage:               cfg.DexImage,
		LabCASecret:            labCASecret,
		DexCASecret:            a2aEntryDexCASecret,
		DexCAMountDir:          a2aEntryDexCAMountDir,
		LabConnector:           a2aEntryLabConnector,
		OutsideConnector:       a2aEntryOutsideConnector,
		OutsidePrefix:          a2aEntryOutsidePrefix,
		Audience:               a2aEntryAudience,
		AudienceSecret:         a2aEntryAudienceSecret,
		ExchangeClient:         a2aEntryExchangeClient,
		ExchangeSecret:         a2aEntryExchangeSecret,
		ExchangeSecretName:     a2aEntryExchangeSecretName,
		ExchangeSecretKey:      a2aEntryExchangeSecretKey,
		PlatformAudience:       a2aEntryPlatformAudience,
		PlatformAudienceSecret: a2aEntryPlatformAudienceText,
		KubernetesAudience:     config.KubernetesClientID,
		DexKeysHost:            cfg.DexHost(),
		LabApps:                a2aEntryLabApps,
		OutsideApps:            a2aEntryOutsideApps,
		LabAllowed:             a2aEntryAllowedClients(a2aEntryLabApps),
		OutsideAllowed:         a2aEntryAllowedClients(a2aEntryOutsideApps),
		LabGroups:              a2aEntryGroups(a2aEntryLabApps),
		OutsideGroups:          a2aEntryGroups(a2aEntryOutsideApps),
		LabPeers:               a2aEntryPeers(a2aEntryLabApps),
		OutsidePeers:           a2aEntryPeers(a2aEntryOutsideApps),
		Label:                  a2aEntryLabel,
		LabelValue:             a2aEntryLabelValue,
	}
}

// ensureA2AEntryDexCA places the lab CA where the lab Dex's exchange
// connectors read it: both issuers serve a lab-CA leaf, and Dex mounts its
// serving pair only. Called before the Dex render that mounts it.
func ensureA2AEntryDexCA(cfg *config.Config) error {
	if !cfg.A2AEntryEnabled() {
		return nil
	}
	return ensureSecretFromFiles(componentDex, a2aEntryDexCASecret, map[string]string{caCertKey: trustBundleFile(cfg)})
}

// ensureA2AEntry applies the outside issuer and the exchange client's Secret
// before the platform install, or removes what an earlier run applied once
// the entry is off.
func ensureA2AEntry(ctx context.Context, cfg *config.Config) error {
	if !cfg.A2AEntryEnabled() {
		removed, err := deleteLabelled(ctx, platformNamespace, a2aEntryLabel+"="+a2aEntryLabelValue, a2aEntryKinds...)
		if err != nil {
			return fmt.Errorf("removing the A2A entry's outside issuer: %w", err)
		}
		if removed > 0 {
			note("platform.klausGateway.a2aEntry is off: removed the outside issuer's %d objects", removed)
		}
		return nil
	}
	rendered, _, err := renderManifest(cfg, a2aEntryTemplate)
	if err != nil {
		return err
	}
	if _, err := applyManifests(ctx, rendered); err != nil {
		return fmt.Errorf("the A2A entry's outside issuer: %w", err)
	}
	note("A2A entry: https://%s, issuers %s (%s) and %s (%s, the outside issuer %s)", a2aEntryHostPrefix+"."+cfg.Platform.Domain,
		a2aEntryLabIssuerName, cfg.Issuer(), a2aEntryOutsideIssuerName, cfg.GatewayURL(a2aEntryIdPPrefix), a2aEntryIdPName)
	return nil
}

// waitA2AEntryIdP waits for the outside issuer's Dex after the install.
func waitA2AEntryIdP(ctx context.Context, cfg *config.Config) error {
	if !cfg.A2AEntryEnabled() {
		return nil
	}
	return waitDeploymentRolledOut(ctx, platformNamespace, a2aEntryIdPName, 2*time.Minute)
}

// a2aEntryAllowedClients is the entry's allowedClients of an issuer.
func a2aEntryAllowedClients(apps []a2aEntryApp) []string {
	var ids []string
	for _, a := range apps {
		if a.Allowed {
			ids = append(ids, a.ID)
		}
	}
	return ids
}

// a2aEntryGroups is every group the issuer's applications carry, the
// connector's allowedGroups.
func a2aEntryGroups(apps []a2aEntryApp) []string {
	var groups []string
	for _, a := range apps {
		for _, g := range a.Groups {
			if !slices.Contains(groups, g) {
				groups = append(groups, g)
			}
		}
	}
	return groups
}

// a2aEntryPeers is the clients that may request the audience client's
// audience: every application of the issuer.
func a2aEntryPeers(apps []a2aEntryApp) string {
	ids := make([]string, 0, len(apps))
	for _, a := range apps {
		ids = append(ids, a.ID)
	}
	return strings.Join(ids, ", ")
}

// a2aEntryTemplate renders the outside issuer and the exchange client's
// Secret; a2aEntryKinds are the kinds it writes, by kubectl resource name.
const a2aEntryTemplate = "a2a-entry.yaml.tmpl"

var a2aEntryKinds = []string{"httproutes.gateway.networking.k8s.io", "services", "deployments", resourceSecrets}

// deleteLabelled deletes every object of the kinds in ns that carries the
// label selector, and counts them. A kind the cluster does not serve has
// nothing to delete.
func deleteLabelled(ctx context.Context, ns, selector string, kinds ...string) (int, error) {
	k, err := labKube()
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, kind := range kinds {
		gvr, err := k.gvrFor(kind)
		if err != nil {
			continue
		}
		list, err := k.resource(gvr, ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			return removed, fmt.Errorf("listing %s: %w", describe(gvr, ns, selector), err)
		}
		for _, obj := range list.Items {
			if err := k.resource(gvr, ns).Delete(ctx, obj.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return removed, fmt.Errorf("deleting %s: %w", describe(gvr, ns, obj.GetName()), err)
			}
			removed++
		}
	}
	return removed, nil
}
