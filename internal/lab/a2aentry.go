package lab

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/agentlab/internal/config"
)

// The A2A server's entry for outside applications
// (platform.klausGateway.a2aEntry, docs/a2a-entry.md): an application's
// backend sends a token to the edge, agentgateway checks it against one of
// two issuers and exchanges it at the lab Dex (RFC 8693) for a platform
// token, and klaus-gateway's A2A server starts the Session as that identity.
//
// The lab issuer is the lab Dex itself: applications are Dex clients that
// get their own token with client_credentials and act as themselves, the
// path an installation's own applications take. The outside issuer is a
// second Dex in the platform namespace on the edge, the stand-in for a
// customer's identity provider: it issues its users' tokens, with their
// email and groups. The lab Dex's clients, connectors and grant types and
// the chart's values come from giantswarm-platform-manager's render
// (a2aentrygpm.go). Every secret here is the lab's own and guards nothing
// real.
const (
	a2aEntryLabel      = "agentlab.giantswarm.io/fixture"
	a2aEntryLabelValue = "a2a-entry"

	// a2aEntryIdPPrefix is the outside issuer's hostname under the domain.
	a2aEntryIdPPrefix = "a2a-idp"

	// The issuers as the entry and its Agent Card name them.
	a2aEntryLabIssuerName     = "lab"
	a2aEntryOutsideIssuerName = "outside"

	// The lab Dex's exchange connectors, one per issuer. gpm prefixes the
	// outside issuer's groups with its connector id.
	a2aEntryLabConnector     = "a2a-lab"
	a2aEntryOutsideConnector = "a2a-outside"
	a2aEntryOutsidePrefix    = a2aEntryOutsideConnector + ":"

	// a2aEntryAudience is the client the outside issuer issues the entry's
	// tokens for.
	a2aEntryAudience       = "a2a-audience"
	a2aEntryAudienceSecret = "a2a-audience-lab-secret" // #nosec G101 -- static throwaway lab credential, by design

	// The exchange client agentgateway exchanges as, and the Secret the
	// chart reads its secret from.
	a2aEntryExchangeClient     = "klaus-gateway-exchange"
	a2aEntryExchangeSecret     = "klaus-gateway-exchange-lab-secret" // #nosec G101 -- static throwaway lab credential, by design
	a2aEntryExchangeSecretName = "agentlab-a2a-entry-exchange"       // #nosec G101 -- a Secret's name
	a2aEntryExchangeSecretKey  = "clientSecret"                      // #nosec G101 -- a key's name

	// The outside issuer: a Dex Deployment, its Service and config Secret,
	// and the lab Dex's CA Secret its exchange connectors read.
	a2aEntryIdPName       = "agentlab-a2a-idp"
	a2aEntryIdPPort       = 5556
	a2aEntryDexCASecret   = "dex-a2a-entry-ca" // #nosec G101 -- a Secret's name
	a2aEntryDexCAMountDir = "/etc/dex/a2a-entry"

	// The groups the outside issuer's users carry: one every proof user
	// holds, one of the permission matrix's organization A.
	a2aEntryAppsGroup = "a2a-entry-apps"
	a2aEntryOrgAGroup = "a2a-entry-org-a"

	// The proof applications' client IDs, also their names: the name is the
	// application's identity (its email at kagent, its Kubernetes username).
	a2aEntryAppID      = "a2a-app"
	a2aEntryAppAID     = "a2a-app-a"
	a2aEntryAppBID     = "a2a-app-b"
	a2aEntryAppOtherID = "a2a-app-other"

	// a2aEntryUserPassword is the outside issuer's users' password, and
	// a2aEntryUserPasswordHash the bcrypt the issuer checks (the lab users'
	// cached hash of the same password, so the render stays the same).
	a2aEntryUserPassword     = "password"                                                     // #nosec G101 -- static throwaway lab credential, by design
	a2aEntryUserPasswordHash = "$2a$10$wbVwi6elt6D7QKUoEfhyLudUhdXczwLAg4QgMlmYHJLHt7MTj5m0O" // #nosec G101 -- bcrypt of the lab password, by design
)

// a2aEntryApp is one proof application: a Dex client, its name and whether
// the entry accepts its tokens.
type a2aEntryApp struct {
	ID, Name, Secret string
	Allowed          bool
}

// a2aEntryUser is one of the outside issuer's users.
type a2aEntryUser struct {
	Email  string
	Groups []string
}

var (
	// a2aEntryLabApps are the lab Dex's applications: the allowed ones are
	// gpm's applications, a2a-app-other a client the entry does not accept.
	a2aEntryLabApps = []a2aEntryApp{
		{ID: a2aEntryAppID, Name: a2aEntryAppID, Secret: "a2a-app-lab-secret", Allowed: true},     // #nosec G101 -- static throwaway lab credential, by design
		{ID: a2aEntryAppAID, Name: a2aEntryAppAID, Secret: "a2a-app-a-lab-secret", Allowed: true}, // #nosec G101 -- static throwaway lab credential, by design
		{ID: a2aEntryAppBID, Name: a2aEntryAppBID, Secret: "a2a-app-b-lab-secret", Allowed: true}, // #nosec G101 -- static throwaway lab credential, by design
		{ID: a2aEntryAppOtherID, Name: a2aEntryAppOtherID, Secret: "a2a-app-other-lab-secret"},    // #nosec G101 -- static throwaway lab credential, by design
	}
	// a2aEntryOutsideApps are the outside issuer's clients its users sign in
	// through.
	a2aEntryOutsideApps = []a2aEntryApp{
		{ID: a2aEntryAppID, Name: a2aEntryAppID, Secret: "a2a-app-outside-secret", Allowed: true},  // #nosec G101 -- static throwaway lab credential, by design
		{ID: a2aEntryAppOtherID, Name: a2aEntryAppOtherID, Secret: "a2a-app-other-outside-secret"}, // #nosec G101 -- static throwaway lab credential, by design
	}
	// a2aEntryOutsideUsers are the outside issuer's users: one of the
	// default organization's proof group, one of organization A's group.
	a2aEntryOutsideUsers = []a2aEntryUser{
		{Email: "a2a-user@outside.example", Groups: []string{a2aEntryAppsGroup}},
		{Email: "a2a-user-a@outside.example", Groups: []string{a2aEntryOrgAGroup}},
	}
)

// a2aEntryValues is what the templates render for the entry: dex.yaml.tmpl
// (gpm's clients and connectors), a2a-entry.yaml.tmpl (the outside issuer)
// and the platform values gpm renders, merged into the lab's.
type a2aEntryValues struct {
	OutsideIssuer, OutsideHost, LabIssuer string
	IdPName                               string
	IdPPort                               int
	DexImage                              string
	DexCASecret, DexCAMountDir            string
	Audience, AudienceSecret              string
	ExchangeSecretName, ExchangeSecretKey string
	ExchangeSecret                        string
	OtherApp                              a2aEntryApp
	OutsideApps                           []a2aEntryApp
	OutsideUsers                          []a2aEntryUser
	OutsidePeers                          string
	UserPasswordHash                      string
	Label, LabelValue                     string
	Dex                                   *a2aEntryDex
	// PlatformValues is gpm's agent-platform values for the entry.
	PlatformValues map[string]any
}

// a2aEntryValuesFor is the entry's template values, nil while
// platform.klausGateway.a2aEntry is off or the lab cannot run it.
func a2aEntryValuesFor(cfg *config.Config, staff []string) (*a2aEntryValues, error) {
	if !cfg.A2AEntryEnabled() {
		return nil, nil
	}
	var allowed []a2aEntryApp
	var other a2aEntryApp
	secrets := map[string]string{a2aEntryExchangeSecretName: a2aEntryExchangeSecret, gpmKagentSecretName: gpmKagentSecret}
	for _, a := range a2aEntryLabApps {
		if a.Allowed {
			allowed = append(allowed, a)
			secrets[a2aEntryAppSecretName(a.ID)] = a.Secret
		} else {
			other = a
		}
	}
	dexPatch, values, err := gpmRender(cfg, staff, allowed)
	if err != nil {
		return nil, err
	}
	dex, err := a2aEntryDexFor(dexPatch, secrets, a2aEntryDexCAMountDir+"/"+caCertKey)
	if err != nil {
		return nil, err
	}
	peers := make([]string, 0, len(a2aEntryOutsideApps))
	for _, a := range a2aEntryOutsideApps {
		peers = append(peers, a.ID)
	}
	return &a2aEntryValues{
		OutsideIssuer:      cfg.GatewayURL(a2aEntryIdPPrefix),
		OutsideHost:        a2aEntryIdPPrefix + "." + cfg.Platform.Domain,
		LabIssuer:          cfg.Issuer(),
		IdPName:            a2aEntryIdPName,
		IdPPort:            a2aEntryIdPPort,
		DexImage:           cfg.DexImage,
		DexCASecret:        a2aEntryDexCASecret,
		DexCAMountDir:      a2aEntryDexCAMountDir,
		Audience:           a2aEntryAudience,
		AudienceSecret:     a2aEntryAudienceSecret,
		ExchangeSecretName: a2aEntryExchangeSecretName,
		ExchangeSecretKey:  a2aEntryExchangeSecretKey,
		ExchangeSecret:     a2aEntryExchangeSecret,
		OtherApp:           other,
		OutsideApps:        a2aEntryOutsideApps,
		OutsideUsers:       a2aEntryOutsideUsers,
		OutsidePeers:       strings.Join(peers, ", "),
		UserPasswordHash:   a2aEntryUserPasswordHash,
		Label:              a2aEntryLabel,
		LabelValue:         a2aEntryLabelValue,
		Dex:                dex,
		PlatformValues:     values,
	}, nil
}

// a2aEntryStaffConnectors are the lab Dex's connectors for its own people,
// the only ones the lab's own clients may use once the entry is on.
func a2aEntryStaffConnectors(signIn *gitHubSignInValues) []string {
	staff := []string{gpmStaffConnector}
	if signIn != nil {
		staff = append(staff, signIn.ConnectorID)
	}
	return staff
}

// a2aEntryHost is the hostname the entry is served on: gpm leaves the
// entry's own hostname empty, so it is the agentgateway route's.
func a2aEntryHost(cfg *config.Config) string { return "agentgateway." + cfg.Platform.Domain }

// ensureA2AEntryDexCA places the lab CA where the lab Dex's exchange
// connectors read it: both issuers serve a lab-CA leaf, and Dex mounts its
// serving pair only. Called before the Dex render that mounts it; with the
// entry off it removes the Secret.
func ensureA2AEntryDexCA(cfg *config.Config) error {
	if !cfg.A2AEntryEnabled() {
		ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
		defer cancel()
		return deleteObject(ctx, schema.GroupVersionResource{Version: "v1", Resource: resourceSecrets}, componentDex, a2aEntryDexCASecret, 0)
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
	note("A2A entry: https://%s/a2a, issuers %s (%s) and %s (%s), rendered by giantswarm-platform-manager", a2aEntryHost(cfg),
		a2aEntryLabIssuerName, cfg.Issuer(), a2aEntryOutsideIssuerName, cfg.GatewayURL(a2aEntryIdPPrefix))
	return nil
}

// waitA2AEntryIdP waits for the outside issuer's Dex.
func waitA2AEntryIdP(ctx context.Context, cfg *config.Config) error {
	if !cfg.A2AEntryEnabled() {
		return nil
	}
	return waitDeploymentRolledOut(ctx, platformNamespace, a2aEntryIdPName, 2*time.Minute)
}

// a2aEntryAllowedClients is the client IDs of the apps the entry accepts.
func a2aEntryAllowedClients(apps []a2aEntryApp) []string {
	var ids []string
	for _, a := range apps {
		if a.Allowed {
			ids = append(ids, a.ID)
		}
	}
	return ids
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
