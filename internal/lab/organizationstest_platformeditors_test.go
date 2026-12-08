package lab

import (
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/agentlab/internal/config"
)

const (
	testEditorsSubject = "oidc:platform-editors"
	testAdminSubject   = "oidc:" + testPortalUser
)

var (
	labEditor = &config.User{Email: "editor@lab.local", Groups: []string{config.GroupPlatformEditors}}
	labAdmin  = &config.User{Email: testPortalUser, Groups: []string{"platform-admins", "developers"}}
)

func TestParsePlatformEditors(t *testing.T) {
	none, err := parsePlatformEditors("")
	require.NoError(t, err)
	require.Empty(t, none)

	editors, err := parsePlatformEditors(`[{"kind":"Group","name":"oidc:platform-editors"},{"kind":"ServiceAccount","name":"ci","namespace":"kagent"}]`)
	require.NoError(t, err)
	require.Equal(t, []platformEditorSubject{{Kind: organizationAdminGroup, Name: testEditorsSubject}, {Kind: "ServiceAccount", Name: "ci", Namespace: kagentNamespace}}, editors)

	_, err = parsePlatformEditors(`{"kind":"Group"}`)
	require.ErrorContains(t, err, "not a JSON list of subjects")
}

func TestEditorMatches(t *testing.T) {
	group := []platformEditorSubject{{Kind: organizationAdminGroup, Name: testEditorsSubject}}
	require.True(t, editorMatches(group, labEditor))
	require.False(t, editorMatches(group, labAdmin))
	// The API server's spelling: without the oidc: prefix nobody matches.
	require.False(t, editorMatches([]platformEditorSubject{{Kind: organizationAdminGroup, Name: "platform-editors"}}, labEditor))
	require.True(t, editorMatches([]platformEditorSubject{{Kind: organizationAdminUser, Name: testAdminSubject}}, labAdmin))
	require.False(t, editorMatches([]platformEditorSubject{{Kind: "ServiceAccount", Name: testPortalUser, Namespace: kagentNamespace}}, labAdmin))
}

func TestPlatformNamespacesOf(t *testing.T) {
	require.Equal(t, []string{kagentNamespace, testPublicNamespace}, platformNamespacesOf(map[string]string{flagKagentNamespace: kagentNamespace, flagManagedNamespaces: testPublicNamespace}))
	require.Equal(t, []string{kagentNamespace}, platformNamespacesOf(map[string]string{}))
	require.Equal(t, []string{"agents", "a", "b"}, platformNamespacesOf(map[string]string{flagKagentNamespace: "agents", flagManagedNamespaces: "a, b,agents"}))
}

func TestPlatformEditorsSetup(t *testing.T) {
	editors := []platformEditorSubject{{Kind: organizationAdminGroup, Name: testEditorsSubject}}
	for _, test := range []struct {
		name       string
		configured bool
		editors    []platformEditorSubject
		editor     *config.User
		wantGated  bool
		wantError  string
	}{
		{name: "the gate", configured: true, editors: editors, editor: labEditor, wantGated: true},
		{name: "no gate", configured: false},
		{name: "no editor user", configured: true, editors: editors, wantError: "configure --platform-editors"},
		{name: "chart below its floor", configured: true, editor: labEditor, wantError: "platformEditorsFloor"},
		{name: "editor left out", configured: true, editors: []platformEditorSubject{{Kind: organizationAdminGroup, Name: "oidc:someone-else"}}, editor: labEditor, wantError: "leave out editor@lab.local"},
		{name: "admin an editor", configured: true, editors: append([]platformEditorSubject{{Kind: organizationAdminGroup, Name: testPlatformAdminsSubject}}, editors...), editor: labEditor, wantError: "include admin@lab.local"},
		{name: "the chart's default editors", configured: false, editors: []platformEditorSubject{{Kind: organizationAdminGroup, Name: "giantswarm-ad:giantswarm-admins"}}, wantError: "platform.platformEditors is off"},
	} {
		t.Run(test.name, func(t *testing.T) {
			gated, err := platformEditorsSetup(test.configured, test.editors, test.editor, labAdmin)
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.wantGated, gated)
		})
	}
}

func TestPlatformEditorsRefusalProblem(t *testing.T) {
	refusal := func(isError bool, text string) *toolEnvelope {
		env := &toolEnvelope{IsError: isError}
		env.Content = append(env.Content, struct {
			Text string `json:"text"`
		}{Text: text})
		return env
	}
	// agent-manager's refusal (internal/agents/platform_editors.go).
	gate := `forbidden: only the platform editors may create agents in the platform namespace kagent, and User "oidc:admin@lab.local" is not one of them: create the agent in your team's organization (list_organizations names yours; the agent tools take organization), or share it with everyone in that organization's public namespace (public: true)`
	require.Empty(t, platformEditorsRefusalProblem(refusal(true, gate)))
	require.Contains(t, platformEditorsRefusalProblem(refusal(false, `{"name":"x"}`)), "answered, not refused")
	// The API server's refusal is not the gate.
	require.Contains(t, platformEditorsRefusalProblem(refusal(true, `forbidden: helmreleases.helm.toolkit.fluxcd.io is forbidden`)), platformEditorsRefusal)
	require.Contains(t, platformEditorsRefusalProblem(refusal(true, `forbidden: only the platform editors may create agents in the platform namespace kagent`)), "does not name")
}

func TestManagedProblem(t *testing.T) {
	platform := []string{kagentNamespace, testPublicNamespace}
	require.Empty(t, managedProblem([]string{testOrganizationNamespace, "public-agents-default"}, platform, false))
	require.Contains(t, managedProblem([]string{kagentNamespace, testOrganizationNamespace}, platform, false), "lists [kagent]")
	require.Empty(t, managedProblem([]string{kagentNamespace, testPublicNamespace, testOrganizationNamespace}, platform, true))
	require.Contains(t, managedProblem([]string{kagentNamespace}, platform, true), "leaves out [public-agents]")
}

// platform.platformEditors renders the lab group as the platform team and
// empties the chart's default editors; off, nothing of the kind.
func TestPlatformValuesPlatformEditors(t *testing.T) {
	render := func(t *testing.T, cfg *config.Config) map[string]any {
		t.Helper()
		out, err := renderTemplate(cfg, platformValuesTemplate, nil)
		require.NoError(t, err)
		var values map[string]any
		require.NoError(t, yaml.Unmarshal(out, &values), string(out))
		return values
	}
	cfg := config.Default()
	cfg.Platform.Agents = true
	_, ok := render(t, cfg)["tenants"]
	require.False(t, ok, "no tenants block without platform.platformEditors")

	cfg.Platform.PlatformEditors = true
	tenants, ok := render(t, cfg)["tenants"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, map[string]any{"editors": []any{}}, tenants["platform"])
	require.Equal(t, []any{map[string]any{"apiGroup": "rbac.authorization.k8s.io", fieldKind: organizationAdminGroup, nameKey: testEditorsSubject}}, tenants["platformTeam"])
}
