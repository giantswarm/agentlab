package lab

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/giantswarm/agentlab/internal/config"
)

// testGrantClientID is an App's client id in the pin's tests.
const testGrantClientID = "Iv1.pinned"

// testGrantAppID is that App's id, the issuer's last segment.
const testGrantAppID = "4711"

// testWorkspaceManagerRepository is the chart repository the tests resolve
// the workspace-manager from.
const testWorkspaceManagerRepository = "oci://gsoci.azurecr.io/charts/giantswarm"

// testWorkspaceManagerRange is the chart's default workspace-manager range,
// which admits releases below every floor.
const testWorkspaceManagerRange = ">=0.5.0 <1.0.0"

// stubWorkspaceManagerTags answers the workspace-manager repository's tag
// listing with tags, the version memo cleared before and after.
func stubWorkspaceManagerTags(t *testing.T, tags ...string) {
	t.Helper()
	clear := func() {
		componentVersionMu.Lock()
		componentVersionCache = map[componentVersionKey]string{}
		componentVersionMu.Unlock()
	}
	clear()
	listChartTags = func(url string, _ bool) ([]string, error) {
		if !strings.HasSuffix(url, "/workspace-manager") {
			t.Errorf("listed the tags of %s, want the workspace-manager chart", url)
		}
		return tags, nil
	}
	t.Cleanup(func() { listChartTags = helmChartTagsFrom; clear() })
}

// The lab pins a manager only from 0.10.0 on, resolved the way Flux
// resolves the component's range: the chart's default range resolving to a
// 0.10 release pins, one resolving to 0.9 does not, and a range in
// platform.valuesFiles admitting a release candidate wins over the chart's.
func TestWorkspaceManagerTakesGrant(t *testing.T) {
	source := componentSource{repository: testWorkspaceManagerRepository, chart: workspaceManagerMCPServer, versionRange: testWorkspaceManagerRange}
	stubWorkspacesChart(t, chartWorkspaces{Carries: true, Organizations: true, Manager: source})

	stubWorkspaceManagerTags(t, "0.9.0", "0.10.0-rc.5")
	if workspaceManagerTakesGrant(workspaceLab("")) {
		t.Error("a range resolving to 0.9.0 (the rc admitted by no floor of -0) pins the manager")
	}

	stubWorkspaceManagerTags(t, "0.9.0", "0.10.0")
	if !workspaceManagerTakesGrant(workspaceLab("")) {
		t.Error("a range resolving to 0.10.0 does not pin the manager")
	}

	stubWorkspaceManagerTags(t, "0.9.0", "0.10.0-rc.5")
	overlay := filepath.Join(t.TempDir(), "rc.yaml")
	if err := os.WriteFile(overlay, []byte("components:\n  workspace-manager:\n    versionRange: 0.10.0-rc.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := workspaceLab("")
	cfg.Platform.ValuesFiles = []string{overlay}
	if !workspaceManagerTakesGrant(cfg) {
		t.Error("platform.valuesFiles' range of 0.10.0-rc.5 does not pin the manager")
	}

	floored := source
	floored.versionRange = ">=0.10.0-rc.5 <1.0.0"
	stubWorkspacesChart(t, chartWorkspaces{Carries: true, Organizations: true, Manager: floored})
	stubWorkspaceManagerTags(t)
	listChartTags = func(url string, _ bool) ([]string, error) {
		t.Errorf("a range floored at 0.10.0-rc.5 listed the tags of %s", url)
		return nil, nil
	}
	if !workspaceManagerTakesGrant(workspaceLab("")) {
		t.Error("a range floored at 0.10.0-rc.5 does not pin the manager")
	}

	stubWorkspacesChart(t, chartWorkspaces{Carries: true})
	if workspaceManagerTakesGrant(workspaceLab("")) {
		t.Error("a chart without the component pins a manager")
	}
}

// A range pins without a tag listing only when every alternative's lower
// bound is at or above 0.10.0-0.
func TestRangeFloorAdmitsGrant(t *testing.T) {
	for r, want := range map[string]bool{
		">=0.10.0-rc.5 <1.0.0":    true,
		">=0.10.0":                true,
		"0.10.0-rc.5":             true,
		"=0.11.0":                 true,
		">= 0.10.0, < 1.0.0":      true,
		testWorkspaceManagerRange: false,
		">0.9.0":                  false,
		"<1.0.0":                  false,
		"~0.10.0":                 false,
		">=0.10.0 || >=0.9.0":     false,
		">=0.10.0 || 0.12.0-rc.1": true,
	} {
		if got := rangeFloorAdmitsGrant(r); got != want {
			t.Errorf("rangeFloorAdmitsGrant(%q) = %v, want %v", r, got, want)
		}
	}
}

// The pin per instance kind, as the meta chart derives it: github.com's App
// (issuer https://github.com/apps/<App id>) with GitHub's response issuer, a
// GitLab with its scopes; the OAuth client is always the instance's Secret.
func TestWorkspaceGrantOf(t *testing.T) {
	const gitlab = testGitLabURL
	for _, c := range []struct {
		p    workspaceProviderValues
		want workspaceGrantValues
	}{
		{workspaceProviderValues{Name: config.WorkspaceProviderGitHub, Kind: providerKindGitHub, AppID: testGrantAppID, ClientID: testGrantClientID, Secret: config.WorkspaceGitHubSecretName},
			workspaceGrantValues{Provider: config.WorkspaceProviderGitHub, Issuer: "https://github.com/apps/" + testGrantAppID, ExpectedIssuer: githubOAuthIssuer,
				AuthorizationEndpoint: "https://github.com" + githubAuthorizePath, TokenEndpoint: "https://github.com" + githubAccessTokenPath, Secret: config.WorkspaceGitHubSecretName}},
		{workspaceProviderValues{Name: config.WorkspaceProviderGitLab, Kind: providerKindGitLab, URL: gitlab + "/", ClientID: testGrantClientID, Secret: config.WorkspaceGitLabSecretName},
			workspaceGrantValues{Provider: config.WorkspaceProviderGitLab, Issuer: gitlab, AuthorizationEndpoint: gitlab + "/oauth/authorize",
				TokenEndpoint: gitlab + gitlabTokenPath, RevocationEndpoint: gitlab + gitlabRevokePath, Scopes: workspaceGitLabScopes, Secret: config.WorkspaceGitLabSecretName}},
	} {
		if got := *workspaceGrantOf(c.p); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.p.Name, got, c.want)
		}
	}
}

// A pinned manager's values carry muster.mcpServer.auth naming the instance
// and its authorization server, and no token exchange; an unpinned one keeps
// the exchange and no pin.
func TestWorkspaceGrantValues(t *testing.T) {
	stubWorkspacesProbe(t, true)
	cfg := workspaceGitHubLab()
	cfg.Platform.Workspaces.GitHub = config.WorkspaceGitHub{AppID: testGrantAppID, ClientID: testGrantClientID}
	grant := workspaceGrantOf(workspaceProviderValues{Name: config.WorkspaceProviderGitHub, Kind: providerKindGitHub, AppID: testGrantAppID, ClientID: testGrantClientID, Secret: config.WorkspaceGitHubSecretName})
	values, raw, _, _ := renderWorkspaceTemplates(t, cfg, func(d *tmplData) { d.WorkspaceGrant = grant })
	wm, _ := workspaceManagerBlock(t, values)
	auth := musterServerAuth(wm)
	as, _ := auth["authorizationServer"].(map[string]any)
	if auth["provider"] != config.WorkspaceProviderGitHub || as["issuer"] != grant.Issuer || as["expectedIssuer"] != githubOAuthIssuer || as["scopes"] != "" ||
		as["authorizationEndpoint"] != grant.AuthorizationEndpoint || as["tokenEndpoint"] != grant.TokenEndpoint || as["grantScope"] != subjectGrantScope {
		t.Errorf("workspace-manager.muster.mcpServer.auth = %v", auth)
	}
	if ref, _ := as["clientCredentialsSecretRef"].(map[string]any); ref["name"] != config.WorkspaceGitHubSecretName {
		t.Errorf("clientCredentialsSecretRef = %v, want %s", as["clientCredentialsSecretRef"], config.WorkspaceGitHubSecretName)
	}
	if _, ok := wm["tokenExchange"]; ok {
		t.Errorf("a pinned manager's values carry a token exchange:\n%s", raw)
	}

	values, _, _, _ = renderWorkspaceTemplates(t, cfg, func(d *tmplData) { d.WorkspaceGrant = nil })
	wm, _ = workspaceManagerBlock(t, values)
	if auth := musterServerAuth(wm); auth["provider"] != nil || auth[testAuthorizationServerKey] != nil {
		t.Errorf("an unpinned manager's values carry a pin: %v", auth)
	}
	if _, ok := wm["tokenExchange"]; !ok {
		t.Error("an unpinned manager's values lost the token exchange")
	}
}

// A GitLab pin names GitLab's revocation endpoint only for a manager whose
// chart renders it (0.11.0-rc.6 and newer, resolved like the grant floor);
// an earlier chart's schema refuses the key, so its pin goes without.
func TestWorkspaceGrantForRevocationEndpoint(t *testing.T) {
	source := componentSource{repository: testWorkspaceManagerRepository, chart: workspaceManagerMCPServer, versionRange: testWorkspaceManagerRange}
	stubWorkspacesChart(t, chartWorkspaces{Carries: true, Organizations: true, Manager: source})
	const gitlab = testGitLabURL
	providers := []workspaceProviderValues{{Name: config.WorkspaceProviderGitLab, Kind: providerKindGitLab, URL: gitlab, ClientID: testGrantClientID, Secret: config.WorkspaceGitLabSecretName}}
	cfg := workspaceLab(config.WorkspaceProviderGitLab)

	stubWorkspaceManagerTags(t, "0.10.2", "0.11.0-rc.5")
	if g := workspaceGrantFor(cfg, providers); g == nil || g.RevocationEndpoint != "" {
		t.Errorf("a range resolving to 0.10.2: pin %+v, want one without a revocation endpoint", g)
	}

	stubWorkspaceManagerTags(t, "0.10.2", "0.11.0")
	if g := workspaceGrantFor(cfg, providers); g == nil || g.RevocationEndpoint != gitlab+gitlabRevokePath {
		t.Errorf("a range resolving to 0.11.0: pin %+v, want the revocation endpoint %s", g, gitlab+gitlabRevokePath)
	}

	floored := source
	floored.versionRange = ">=0.11.0-rc.6 <0.12.0"
	stubWorkspacesChart(t, chartWorkspaces{Carries: true, Organizations: true, Manager: floored})
	stubWorkspaceManagerTags(t, "0.11.0")
	if g := workspaceGrantFor(cfg, providers); g == nil || g.RevocationEndpoint != gitlab+gitlabRevokePath {
		t.Errorf("a range floored at 0.11.0-rc.6: pin %+v, want the revocation endpoint", g)
	}
}

const (
	// testProviderAppsManagerRange admits only managers muster registers by
	// provider App.
	testProviderAppsManagerRange = ">=0.20.0 <0.21.0"
	testAuthorizationServerKey   = "authorizationServer"
)

// A workspace-manager of 0.19.0 or newer is pinned to nothing: the values
// name the instance's App in providerApps, the grantProvider's alone or, with
// apps, every rendered instance's. The meta chart refuses a pin alone.
func TestWorkspaceProviderAppsFromFloor(t *testing.T) {
	const both = config.WorkspaceProviderGitHub + "," + config.WorkspaceProviderGitLab
	github := workspaceProviderValues{Name: config.WorkspaceProviderGitHub, Kind: providerKindGitHub, AppID: testGrantAppID, ClientID: testGrantClientID, Secret: config.WorkspaceGitHubSecretName}
	gitlab := workspaceProviderValues{Name: config.WorkspaceProviderGitLab, Kind: providerKindGitLab, URL: testGitLabURL, ClientID: testGrantClientID, Secret: config.WorkspaceGitLabSecretName}
	for _, c := range []struct {
		name, versionRange      string
		tags                    []string
		provider, grantProvider string
		rendered                []workspaceProviderValues
		pin                     string
		apps                    []string
	}{
		{"case 0: the last manager with a pin", testWorkspaceManagerRange, []string{"0.18.3"}, config.WorkspaceProviderGitHub, "", []workspaceProviderValues{github}, config.WorkspaceProviderGitHub, nil},
		{"case 1: a range resolving to 0.19.0", testWorkspaceManagerRange, []string{"0.18.3", "0.19.0"}, config.WorkspaceProviderGitHub, "", []workspaceProviderValues{github}, "", []string{config.WorkspaceProviderGitHub}},
		{"case 2: a range floored at 0.20.0", testProviderAppsManagerRange, nil, config.WorkspaceProviderGitHub, "", []workspaceProviderValues{github}, "", []string{config.WorkspaceProviderGitHub}},
		{"case 3: a release candidate of the floor", "0.19.0-rc.1", nil, config.WorkspaceProviderGitHub, "", []workspaceProviderValues{github}, "", []string{config.WorkspaceProviderGitHub}},
		{"case 4: two instances, the first's grant", testProviderAppsManagerRange, nil, both, "", []workspaceProviderValues{github, gitlab}, "", []string{config.WorkspaceProviderGitHub}},
		{"case 5: two instances, gitlab's grant", testProviderAppsManagerRange, nil, both, config.WorkspaceProviderGitLab, []workspaceProviderValues{github, gitlab}, "", []string{config.WorkspaceProviderGitLab}},
		{"case 6: apps", testProviderAppsManagerRange, nil, both, config.WorkspaceGrantProviderApps, []workspaceProviderValues{github, gitlab}, "", []string{config.WorkspaceProviderGitHub, config.WorkspaceProviderGitLab}},
		{"case 7: apps, one instance rendered", testProviderAppsManagerRange, nil, both, config.WorkspaceGrantProviderApps, []workspaceProviderValues{gitlab}, "", []string{config.WorkspaceProviderGitLab}},
		{"case 8: no instance rendered", testProviderAppsManagerRange, nil, config.WorkspaceProviderGitHub, "", nil, "", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			stubWorkspacesChart(t, chartWorkspaces{Carries: true, Organizations: true,
				Manager: componentSource{repository: testWorkspaceManagerRepository, chart: workspaceManagerMCPServer, versionRange: c.versionRange}})
			stubWorkspaceManagerTags(t, c.tags...)
			cfg := workspaceLab(c.provider)
			cfg.Platform.Workspaces.GrantProvider = c.grantProvider
			pin := ""
			if g := workspaceGrantFor(cfg, c.rendered); g != nil {
				pin = g.Provider
			}
			if pin != c.pin {
				t.Errorf("pinned to %q, want %q", pin, c.pin)
			}
			if got := workspaceProviderAppsFor(cfg, c.rendered); !slices.Equal(got, c.apps) {
				t.Errorf("provider Apps %v, want %v", got, c.apps)
			}
		})
	}
}

// The live registration decides how a person grants: through the server while
// it is pinned, a provider App beside the pin included, else each App by its
// name; and which instance's grant it receives.
func TestWorkspaceManagerRegistration(t *testing.T) {
	pin := map[string]any{testAuthorizationServerKey: map[string]any{grantIssuerKey: "https://github.com/apps/" + testGrantAppID}}
	pinBesideApp := map[string]any{testAuthorizationServerKey: pin[testAuthorizationServerKey], "providerApps": []any{config.WorkspaceProviderGitHub}}
	app := map[string]any{"providerApps": []any{config.WorkspaceProviderGitHub}}
	for _, c := range []struct {
		name     string
		auth     map[string]any
		perApp   bool
		pinned   string
		receives map[string]bool
	}{
		{"case 0: pinned", pin, false, config.WorkspaceProviderGitHub, map[string]bool{config.WorkspaceProviderGitHub: true, config.WorkspaceProviderGitLab: false}},
		{"case 1: pinned beside its provider App", pinBesideApp, false, config.WorkspaceProviderGitHub, map[string]bool{config.WorkspaceProviderGitHub: true, config.WorkspaceProviderGitLab: false}},
		{"case 2: a provider App", app, true, "", map[string]bool{config.WorkspaceProviderGitHub: true, config.WorkspaceProviderGitLab: false}},
		{"case 3: neither", map[string]any{}, false, "", map[string]bool{config.WorkspaceProviderGitHub: false}},
	} {
		t.Run(c.name, func(t *testing.T) {
			server := customObject(musterMCPServerGVK, platformNamespace, workspaceManagerMCPServer, nil)
			server.Object[crSpec] = map[string]any{"auth": c.auth}
			newFakeLab(t, server)
			cfg := workspaceGitHubLab()
			r, err := liveWorkspaceManagerRegistration()
			if err != nil {
				t.Fatal(err)
			}
			if r.perApp() != c.perApp {
				t.Errorf("perApp = %t, want %t (%+v)", r.perApp(), c.perApp, r)
			}
			if pinned, err := workspaceManagerPinnedProvider(cfg); err != nil || pinned != c.pinned {
				t.Errorf("pinned to %q, %v; want %q", pinned, err, c.pinned)
			}
			for instance, want := range c.receives {
				if err := workspaceManagerReceives(cfg, instance); (err == nil) != want {
					t.Errorf("receives the grant of %s: %v, want %t", instance, err, want)
				}
			}
		})
	}
}

// The values carry the pin's revocation endpoint when it has one, and no key
// when it has none.
func TestWorkspaceGrantValuesRevocationEndpoint(t *testing.T) {
	stubWorkspacesProbe(t, true)
	gitlabLab := workspaceLab(config.WorkspaceProviderGitLab)
	gitlabLab.Platform.Workspaces.GitLab = testWorkspaceGitLab(testGrantClientID)
	for _, endpoint := range []string{"https://gitlab.example.com/oauth/revoke", ""} {
		grant := &workspaceGrantValues{Provider: config.WorkspaceProviderGitLab, Issuer: "https://gitlab.example.com", // #nosec G101 -- endpoints and a Secret name, no credential
			AuthorizationEndpoint: "https://gitlab.example.com/oauth/authorize",
			TokenEndpoint:         "https://gitlab.example.com/oauth/token", RevocationEndpoint: endpoint, Secret: config.WorkspaceGitLabSecretName}
		values, raw, _, _ := renderWorkspaceTemplates(t, gitlabLab, func(d *tmplData) { d.WorkspaceGrant = grant })
		wm, _ := workspaceManagerBlock(t, values)
		muster, _ := wm["muster"].(map[string]any)
		server, _ := muster["mcpServer"].(map[string]any)
		auth, _ := server["auth"].(map[string]any)
		as, _ := auth["authorizationServer"].(map[string]any)
		got, ok := as["revocationEndpoint"]
		if endpoint == "" && ok || endpoint != "" && got != endpoint {
			t.Errorf("revocationEndpoint %q: rendered %v (present %t)\n%s", endpoint, got, ok, raw)
		}
	}
}

// With grantProvider apps nothing is pinned: the instances are named for
// muster's provider Apps, before workspace-manager 0.19.0 once two render on
// a manager that takes a grant, and the values name them with no pin and no
// token exchange.
func TestWorkspaceProviderApps(t *testing.T) {
	source := componentSource{repository: testWorkspaceManagerRepository, chart: workspaceManagerMCPServer, versionRange: ">=0.11.0 <1.0.0"}
	stubWorkspacesChart(t, chartWorkspaces{Carries: true, Organizations: true, Manager: source})
	stubWorkspaceManagerTags(t, "0.18.3")
	providers := []workspaceProviderValues{
		{Name: config.WorkspaceProviderGitHub, Kind: providerKindGitHub, AppID: testGrantAppID, ClientID: testGrantClientID, Secret: config.WorkspaceGitHubSecretName},
		{Name: config.WorkspaceProviderGitLab, Kind: providerKindGitLab, URL: testGitLabURL, ClientID: testGrantClientID, Secret: config.WorkspaceGitLabSecretName},
	}
	cfg := workspaceLab(config.WorkspaceProviderGitHub + "," + config.WorkspaceProviderGitLab)
	cfg.Platform.Workspaces.GrantProvider = config.WorkspaceGrantProviderApps
	if g := workspaceGrantFor(cfg, providers); g != nil {
		t.Errorf("apps: pin %+v, want none", g)
	}
	if got := workspaceProviderAppsFor(cfg, providers); strings.Join(got, ",") != "github,gitlab" {
		t.Errorf("apps: provider Apps %v, want [github gitlab]", got)
	}
	if got := workspaceProviderAppsFor(cfg, providers[:1]); got != nil {
		t.Errorf("apps with one instance rendered: provider Apps %v, want none (the chart keeps the pin)", got)
	}
	if r := workspaceReleasableFor(cfg); r == nil || r.Provider != config.WorkspaceProviderGitHub {
		t.Errorf("apps: releasable %+v, want the first instance's", r)
	}
	pinned := workspaceLab(cfg.Platform.Workspaces.Provider)
	if got := workspaceProviderAppsFor(pinned, providers); got != nil {
		t.Errorf("a pinned lab: provider Apps %v, want none", got)
	}

	stubWorkspacesProbe(t, true)
	values, raw, _, _ := renderWorkspaceTemplates(t, cfg, func(d *tmplData) {
		d.WorkspaceGrant, d.WorkspaceProviderApps = nil, []string{config.WorkspaceProviderGitHub, config.WorkspaceProviderGitLab}
	})
	wm, _ := workspaceManagerBlock(t, values)
	auth := musterServerAuth(wm)
	if auth["provider"] != nil || auth[testAuthorizationServerKey] != nil {
		t.Errorf("apps: the values carry a pin: %v", auth)
	}
	if apps, _ := auth["providerApps"].([]any); !reflect.DeepEqual(apps, []any{config.WorkspaceProviderGitHub, config.WorkspaceProviderGitLab}) {
		t.Errorf("apps: providerApps = %v, want both instances:\n%s", auth["providerApps"], raw)
	}
	if _, ok := wm["tokenExchange"]; ok {
		t.Errorf("apps: the values carry a token exchange:\n%s", raw)
	}
}

// With devctl's server on, the pin to the github instance names that
// instance in providerApps beside it, the grant muster attaches to devctl's
// calls (gazelle's shape); off, the pin stands alone.
func TestWorkspaceGrantValuesDevctlProviderApp(t *testing.T) {
	stubWorkspacesProbe(t, true)
	cfg := workspaceGitHubLab()
	cfg.Platform.Workspaces.GitHub = config.WorkspaceGitHub{AppID: testGrantAppID, ClientID: testGrantClientID}
	grant := workspaceGrantOf(workspaceProviderValues{Name: config.WorkspaceProviderGitHub, Kind: providerKindGitHub, AppID: testGrantAppID, ClientID: testGrantClientID, Secret: config.WorkspaceGitHubSecretName})
	for _, on := range []bool{false, true} {
		values, raw, _, _ := renderWorkspaceTemplates(t, cfg, func(d *tmplData) { d.WorkspaceGrant, d.DevctlEnabled = grant, on })
		wm, _ := workspaceManagerBlock(t, values)
		muster, _ := wm["muster"].(map[string]any)
		server, _ := muster["mcpServer"].(map[string]any)
		auth, _ := server["auth"].(map[string]any)
		apps, listed := auth["providerApps"].([]any)
		if auth["provider"] != config.WorkspaceProviderGitHub {
			t.Errorf("devctl %v: the pin is gone: %v", on, auth)
		}
		switch {
		case on && (len(apps) != 1 || apps[0] != devctlGrantApp):
			t.Errorf("devctl on: providerApps %v, want [%s] beside the pin:\n%s", auth["providerApps"], devctlGrantApp, raw)
		case !on && listed:
			t.Errorf("devctl off: providerApps %v, want none", apps)
		}
	}
}
