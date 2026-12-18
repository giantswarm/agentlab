package lab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agentlab/internal/config"
)

// The sign-in half of the toolset proof, and the portal half.

// signInChallengeViaPortal asks the portal's muster backend for the per-server
// sign-in challenge (POST /api/muster/auth/login — what the Sign in button of
// the servers page and of the Tools step calls), with the session's own
// forwarded Dex id_token, and returns the challenge URL.
func signInChallengeViaPortal(ps *portalSession, server string) (string, error) {
	status, raw, err := ps.musterPost("/auth/login"+installationQuery, map[string]any{serverKey: server})
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("muster /auth/login for %s FAILED %d: %.200s", server, status, raw)
	}
	var login struct {
		Status  string `json:"status"`
		AuthURL string `json:"authUrl"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &login); err != nil {
		return "", fmt.Errorf("parsing /auth/login answer: %w\n%.200s", err, raw)
	}
	if login.Status != statusAuthRequired || login.AuthURL == "" {
		return "", fmt.Errorf("/auth/login for %s answered status %q, not auth_required: %.300s", server, login.Status, login.Message)
	}
	return login.AuthURL, nil
}

// fixtureToolsFor opens a fresh MCP session with the token and the header an
// agent declaring the fixture server would send, and returns what it
// resolves to (the tool names) and the unmatched selectors.
func fixtureToolsFor(cfg *config.Config, server, token, clientName string) ([]string, []string, error) {
	s, err := openMusterSession(cfg, token, clientName)
	if err != nil {
		return nil, nil, err
	}
	s.setHeader(toolsetHeader, serverSelector(server))
	r, err := s.filterTools(nil)
	if err != nil {
		return nil, nil, err
	}
	return r.names(), r.ToolsetUnmatched, nil
}

// fixtureSignInAnswerFor opens a fresh MCP session with the token and the
// fixture's toolset header before any sign-in, and checks that the toolset
// points at the sign-in instead of hiding it: filter_tools lists the fixture
// under toolset_requiring_auth, and a call to one of its tools answers
// auth_required with the sign-in link rather than "outside the toolset".
func fixtureSignInAnswerFor(cfg *config.Config, token, clientName string) error {
	s, err := openMusterSession(cfg, token, clientName)
	if err != nil {
		return err
	}
	s.setHeader(toolsetHeader, toolsetFixtureSelector)
	r, err := s.filterTools(nil)
	if err != nil {
		return err
	}
	env, err := s.callToolEnvelope(fixtureSignedOutTool, nil)
	if err != nil {
		return err
	}
	return judgeSignedOutFixture(r, env)
}

// fixtureSignedOutTool is the fixture tool the signed-out call names: one
// muster serves itself, so it exists under the fixture's prefix once signed in.
const fixtureSignedOutTool = "x_" + oauthFixtureServer + "_list_core_tools"

// judgeSignedOutFixture is fixtureSignInAnswerFor's verdict on muster's two
// answers for a session that has not signed in to the fixture.
func judgeSignedOutFixture(r *filterToolsResponse, env *toolEnvelope) error {
	want := pendingServer{Name: oauthFixtureServer, ToolPrefix: "x_" + oauthFixtureServer + "_"}
	if !slices.Contains(r.ToolsetRequiringAuth, want) {
		return fmt.Errorf("filter_tools under %s lists toolset_requiring_auth %+v, not %s with prefix x_%s_", toolsetFixtureSelector, r.ToolsetRequiringAuth, oauthFixtureServer, oauthFixtureServer)
	}
	text := ""
	if len(env.Content) > 0 {
		text = env.Content[0].Text
	}
	status, _ := env.StructuredContent["status"].(string)
	server, _ := env.StructuredContent[serverKey].(string)
	authURL, _ := env.StructuredContent["authUrl"].(string)
	if !env.IsError || status != statusAuthRequired || server != oauthFixtureServer || !strings.Contains(authURL, oauthProxyStartPath) {
		return fmt.Errorf("call_tool %s under %s should answer auth_required for %s with a sign-in link, got isError=%t status=%q server=%q authUrl=%q: %.300s", fixtureSignedOutTool, toolsetFixtureSelector, oauthFixtureServer, env.IsError, status, server, authURL, text)
	}
	return nil
}

// sessionIDInChallenge decodes the muster session the challenge's state is
// bound to (the state is base64url JSON carrying session_id, the `ext-…`
// identifier muster derives from a forwarded bearer's principal).
func sessionIDInChallenge(challengeURL string) string {
	u, err := url.Parse(challengeURL)
	if err != nil {
		return ""
	}
	state := u.Query().Get("state")
	raw, err := base64URLDecode(state)
	if err != nil {
		return ""
	}
	var payload struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(raw, &payload)
	return payload.SessionID
}

// proveSignInScopedToolset settles ground-truth v3's G6: a sign-in the human
// completes in the portal is what makes that server's tools available to an
// agent request carrying the person's forwarded token — because muster keys
// the session of a forwarded bearer by its principal (iss, sub, azp or aud,
// the act chain), and the portal forwards one id_token to muster and to
// kagent alike. Proven against the lab's OAuth fixture, pinned to Dex so the
// sign-in can complete headlessly:
//
//   - before any sign-in, a toolset naming the fixture resolves to nothing for
//     everyone (toolset_unmatched names the selector), yet points at the
//     sign-in: filter_tools lists the fixture under toolset_requiring_auth,
//     and a call to its tool answers auth_required with the sign-in link,
//     never "outside the toolset";
//   - the portal's Sign in (POST /api/muster/auth/login with the portal's own
//     Dex id_token) yields the challenge, completed as the browser would;
//   - an agent-shaped session on the same id_token then resolves the fixture's
//     tools and can call them; the real agent, in a Session the person
//     started, reports none: its Session is a muster session of its own
//     (proveSubjectSignInReachesAgent proves the subject-scoped path that
//     does reach it);
//   - the same person under a fresh id_token of the portal's client resolves
//     them too (the session is the principal's, iss/sub/azp, so a refreshed
//     token keeps it);
//     a second user, and the same person through another client, resolve
//     nothing (grantScope: session);
//   - after core_auth_logout, the person's fresh id_token resolves nothing.
func proveSignInScopedToolset(cfg *config.Config, user, other *config.User, toolPrefix string, admin *musterSession, opts ToolsetsTestOptions) ([]string, error) {
	var verdicts []string
	step("The OAuth sign-in fixture %s, pinned to Dex so the sign-in can complete", oauthFixtureServer)
	if err := ensureOAuthFixture(cfg); err != nil {
		return nil, err
	}

	step("Before any sign-in: %s resolves to nothing for %s and %s", toolsetFixtureSelector, user.Email, other.Email)
	otherToken, err := passwordGrant(cfg, config.AgentPlatformClientID, config.AgentPlatformClientSecret,
		other.Email, other.Password, musterLoginScopes)
	if err != nil {
		return nil, err
	}
	ps, err := backstageLogin(cfg, user)
	if err != nil {
		return nil, err
	}
	for _, tc := range []struct {
		who   string
		token string
	}{{user.Email + " (portal token)", ps.dexIDToken}, {other.Email, otherToken}} {
		names, unmatched, err := fixtureToolsFor(cfg, oauthFixtureServer, tc.token, "toolsets-test-g6-before")
		if err != nil {
			return nil, err
		}
		if len(names) != 0 || !slices.Contains(unmatched, toolsetFixtureSelector) {
			return nil, fmt.Errorf("%s resolves %s to %d tools (unmatched %v) before any sign-in — a leftover grant? run core_auth_logout for %s", tc.who, toolsetFixtureSelector, len(names), unmatched, oauthFixtureServer)
		}
		if err := fixtureSignInAnswerFor(cfg, tc.token, "toolsets-test-g6-signed-out"); err != nil {
			return nil, fmt.Errorf("%s: %w", tc.who, err)
		}
		note("%s: 0 tools, toolset_unmatched=%v; toolset_requiring_auth names %s and %s answers auth_required with the sign-in link", tc.who, unmatched, oauthFixtureServer, fixtureSignedOutTool)
	}

	step("The portal's Sign in for %s as %s, completed headlessly", oauthFixtureServer, user.Email)
	challenge, err := signInChallengeViaPortal(ps, oauthFixtureServer)
	if err != nil {
		return nil, err
	}
	portalSessionID := sessionIDInChallenge(challenge)
	note("challenge bound to muster session %s (the portal's forwarded token)", portalSessionID)
	if err := completeSignIn(challenge, user); err != nil {
		return nil, err
	}
	// Leave the lab as found: the grant is the session's and the sign-out
	// forgets it, but the pooled connection to the fixture lingers until its
	// next use and keeps the CR at Connected — where an older binary's
	// platform-test waits for Auth Required. A one-shot restart request on
	// the CR (spec.restartRequestedAt) drops the connection right away. The
	// sign-out is the proof's last step; on an earlier failure it runs here.
	signedOut := false
	defer func() {
		if !signedOut {
			_ = signOutOfFixture(cfg, ps.dexIDToken)
		}
		restartOAuthFixture()
	}()
	note("Dex login completed; muster's proxy callback answered Authentication Successful")

	step("An agent-shaped session on the same token: %s resolves to the fixture's tools and can call them", toolsetFixtureSelector)
	var names []string
	resolved := waitFor(10, 2*time.Second, func() bool {
		var unmatched []string
		names, unmatched, err = fixtureToolsFor(cfg, oauthFixtureServer, ps.dexIDToken, "toolsets-test-g6-agent")
		return err == nil && len(names) > 0 && len(unmatched) == 0
	})
	if err != nil {
		return nil, err
	}
	if !resolved {
		return nil, fmt.Errorf("after the sign-in, %s still resolves to nothing on the same token", toolsetFixtureSelector)
	}
	for _, n := range names {
		if !strings.HasPrefix(n, "x_"+oauthFixtureServer+"_") {
			return nil, fmt.Errorf("%s resolved to %s, a tool of another server", toolsetFixtureSelector, n)
		}
	}
	agentSession, err := openMusterSession(cfg, ps.dexIDToken, "toolsets-test-g6-call")
	if err != nil {
		return nil, err
	}
	agentSession.setHeader(toolsetHeader, toolsetFixtureSelector)
	agentChallenge, err := agentSession.callToolEnvelope("core_auth_login", map[string]any{serverKey: oauthFixtureServer})
	if err != nil {
		return nil, err
	}
	if agentChallenge.IsError || agentChallenge.StructuredContent["authUrl"] != nil {
		// core_auth_login of a server the session is signed in to answers
		// no challenge: the two MCP sessions are one muster session.
		if authURL, _ := agentChallenge.StructuredContent["authUrl"].(string); authURL != "" {
			if agentSID := sessionIDInChallenge(authURL); agentSID != portalSessionID {
				return nil, fmt.Errorf("the agent-shaped session is muster session %s, the portal's was %s — the same token gave two sessions", agentSID, portalSessionID)
			}
		}
	}
	fixtureText, err := agentSession.callServerTool("x_"+oauthFixtureServer+"_list_core_tools", nil)
	if err != nil {
		return nil, fmt.Errorf("calling the fixture through the agent-shaped session after the portal's sign-in: %w", err)
	}
	note("%d tools (%s…); x_%s_list_core_tools answered (%s)", len(names), names[0], oauthFixtureServer, excerpt(fixtureText, 60))
	verdicts = append(verdicts, fmt.Sprintf("PASS: G6 — the sign-in completed through the portal (POST /api/muster/auth/login, muster session %s) makes %s resolve to the fixture's %d tools for an agent-shaped request on the same forwarded id_token, callable through it", portalSessionID, toolsetFixtureSelector, len(names)))

	step("The session is the principal's: %s under a fresh id_token of the same client has the fixture's tools; %s and %s through another client have none", user.Email, other.Email, user.Email)
	portal := portalClientOf(cfg)
	freshToken, err := passwordGrant(cfg, portal.id, portal.secret, user.Email, user.Password, portal.scope)
	if err != nil {
		return nil, err
	}
	freshNames, _, err := fixtureToolsFor(cfg, oauthFixtureServer, freshToken, "toolsets-test-g6-fresh")
	if err != nil {
		return nil, err
	}
	if len(freshNames) != len(names) {
		return nil, fmt.Errorf("%s under a fresh id_token of the portal's client %s resolves %s to %d tools, the signed-in token to %d — muster keys a forwarded bearer's session by its principal, so a fresh token of the same person and client shares it", user.Email, portal.id, toolsetFixtureSelector, len(freshNames), len(names))
	}
	note("%s (fresh id_token, client %s): %d tools", user.Email, portal.id, len(freshNames))
	otherClientToken, err := passwordGrant(cfg, config.KubernetesClientID, config.KubernetesClientSecret,
		user.Email, user.Password, "openid email groups profile")
	if err != nil {
		return nil, err
	}
	if err := expectNoFixtureTools(cfg, oauthFixtureServer, otherToken, other.Email, "toolsets-test-g6-other"); err != nil {
		return nil, err
	}
	if err := expectNoFixtureTools(cfg, oauthFixtureServer, otherClientToken, user.Email+" (client "+config.KubernetesClientID+")", "toolsets-test-g6-client"); err != nil {
		return nil, err
	}
	verdicts = append(verdicts, fmt.Sprintf("PASS: G6 boundary — the grant is the principal's session (grantScope: session): %s under a fresh id_token of the portal's client %s resolves %s to the same %d tools, %s and %s through client %s resolve none (toolset_unmatched names the selector)", user.Email, portal.id, toolsetFixtureSelector, len(freshNames), other.Email, user.Email, config.KubernetesClientID))

	if opts.SkipChat {
		note("skipping the model turns (--skip-chat): the real agent's view of the fixture was not exercised")
	} else {
		v, err := proveAgentMissesSessionFixture(cfg, user, ps.dexIDToken)
		if err != nil {
			return nil, err
		}
		verdicts = append(verdicts, v)
	}

	step("core_auth_logout on the portal's token ends the principal's sign-in: %s's fresh id_token resolves nothing", user.Email)
	if err := signOutOfFixture(cfg, ps.dexIDToken); err != nil {
		return nil, err
	}
	signedOut = true
	if err := expectNoFixtureTools(cfg, oauthFixtureServer, freshToken, user.Email+" (fresh id_token, after sign-out)", "toolsets-test-g6-logout-check"); err != nil {
		return nil, err
	}
	verdicts = append(verdicts, fmt.Sprintf("PASS: G6 sign-out — after core_auth_logout for %s on the portal's token, %s's fresh id_token resolves %s to nothing", oauthFixtureServer, user.Email, toolsetFixtureSelector))
	return verdicts, nil
}

// expectNoFixtureTools asserts the token resolves the fixture server's
// selector to nothing, with toolset_unmatched naming it.
func expectNoFixtureTools(cfg *config.Config, server, token, who, clientName string) error {
	names, unmatched, err := fixtureToolsFor(cfg, server, token, clientName)
	if err != nil {
		return err
	}
	if len(names) != 0 || !slices.Contains(unmatched, serverSelector(server)) {
		return fmt.Errorf("%s resolves %s to %d tools (unmatched %v) without a sign-in of its own", who, serverSelector(server), len(names), unmatched)
	}
	note("%s: 0 tools, toolset_unmatched=%v", who, unmatched)
	return nil
}

// signOutOfFixture signs the token's muster session out of the OAuth fixture.
func signOutOfFixture(cfg *config.Config, token string) error {
	return signOutOfServer(cfg, oauthFixtureServer, token)
}

// signOutOfServer runs core_auth_logout for the server on a fresh muster
// session of the token: for a subject-scoped server that ends the person's
// grant, for a session-scoped one that session's.
func signOutOfServer(cfg *config.Config, server, token string) error {
	s, err := openMusterSession(cfg, token, "toolsets-test-g6-logout")
	if err != nil {
		return err
	}
	r, err := s.callToolEnvelope("core_auth_logout", map[string]any{serverKey: server})
	if err != nil {
		return err
	}
	if r.IsError {
		return fmt.Errorf("core_auth_logout for %s answered an error: %v", server, r.StructuredContent)
	}
	return nil
}

// proveAgentMissesSessionFixture drives the real agent through kagent as the
// person who just signed in through the portal. The fixture's grant is
// session-scoped and the agent's Session is a muster session of its own, so
// the agent reports none of the fixture's tools: it signs in itself
// (signin-test).
func proveAgentMissesSessionFixture(cfg *config.Config, user *config.User, userToken string) (string, error) {
	step("The real agent %s through kagent as %s, after the portal's sign-in: a session-scoped grant stays with the portal's session, so it reports none of the fixture's tools", toolsetsAgentOAuth, user.Email)
	if err := awaitAgentsReady(toolsetsAgentOAuth); err != nil {
		return "", err
	}
	reply, err := firstTurnAs(cfg, toolsetsAgentOAuth, userToken, toolListingPrompt)
	if err != nil {
		return "", err
	}
	if reported := toolNamesInReply(reply); len(reported) != 0 {
		return "", fmt.Errorf("%s as %s reported %v: the portal's session-scoped sign-in to %s reached the agent's Session", toolsetsAgentOAuth, user.Email, reported, oauthFixtureServer)
	}
	note("as %s: %s", user.Email, excerpt(reply, 80))
	return fmt.Sprintf("PASS: G6 agent boundary — the agent %s (toolset %s), in a Session %s started, reports none of the fixture's tools after %s's portal sign-in: a session-scoped grant stays with the session that signed in", toolsetsAgentOAuth, toolsetFixtureSelector, user.Email, user.Email), nil
}

// proveSubjectSignInReachesAgent is the subject-scoped half of G6, against
// the fixture's twin with grantScope subject: the person's sign-in through the
// portal belongs to the person, so another client of theirs and the Sessions
// their agent runs in resolve the server's tools, another person does not,
// and the person's sign-out ends it everywhere.
func proveSubjectSignInReachesAgent(cfg *config.Config, user, other *config.User, opts ToolsetsTestOptions) ([]string, error) {
	var verdicts []string
	selector := serverSelector(oauthSubjectFixtureServer)
	step("Before any sign-in: %s resolves to nothing for %s and %s", selector, user.Email, other.Email)
	ps, err := backstageLogin(cfg, user)
	if err != nil {
		return nil, err
	}
	otherToken, err := passwordGrant(cfg, config.AgentPlatformClientID, config.AgentPlatformClientSecret,
		other.Email, other.Password, musterLoginScopes)
	if err != nil {
		return nil, err
	}
	for _, tc := range []struct {
		who   string
		token string
	}{{user.Email + " (portal token)", ps.dexIDToken}, {other.Email, otherToken}} {
		if err := expectNoFixtureTools(cfg, oauthSubjectFixtureServer, tc.token, tc.who, "toolsets-test-subject-before"); err != nil {
			return nil, fmt.Errorf("%w — a leftover subject grant? run core_auth_logout for %s as that person", err, oauthSubjectFixtureServer)
		}
	}

	step("The portal's Sign in for %s as %s, completed headlessly", oauthSubjectFixtureServer, user.Email)
	challenge, err := signInChallengeViaPortal(ps, oauthSubjectFixtureServer)
	if err != nil {
		return nil, err
	}
	if err := completeSignIn(challenge, user); err != nil {
		return nil, err
	}
	signedOut := false
	defer func() {
		if !signedOut {
			_ = signOutOfServer(cfg, oauthSubjectFixtureServer, ps.dexIDToken)
		}
		restartFixtureServer(oauthSubjectFixtureServer)
	}()

	step("The grant is the person's: %s through client %s resolves %s; %s resolves nothing", user.Email, config.KubernetesClientID, selector, other.Email)
	otherClientToken, err := passwordGrant(cfg, config.KubernetesClientID, config.KubernetesClientSecret,
		user.Email, user.Password, "openid email groups profile")
	if err != nil {
		return nil, err
	}
	var names []string
	resolved := waitFor(10, 2*time.Second, func() bool {
		var unmatched []string
		names, unmatched, err = fixtureToolsFor(cfg, oauthSubjectFixtureServer, otherClientToken, "toolsets-test-subject-client")
		return err == nil && len(names) > 0 && len(unmatched) == 0
	})
	if err != nil {
		return nil, err
	}
	if !resolved {
		return nil, fmt.Errorf("after the portal's sign-in to %s, %s through client %s still resolves %s to nothing — the grant is not the person's", oauthSubjectFixtureServer, user.Email, config.KubernetesClientID, selector)
	}
	if err := expectNoFixtureTools(cfg, oauthSubjectFixtureServer, otherToken, other.Email, "toolsets-test-subject-other"); err != nil {
		return nil, err
	}
	verdicts = append(verdicts, fmt.Sprintf("PASS: G6 subject — %s's portal sign-in to %s (grantScope: subject) resolves %s to its %d tools through client %s too; %s resolves none", user.Email, oauthSubjectFixtureServer, selector, len(names), config.KubernetesClientID, other.Email))

	if opts.SkipChat {
		note("skipping the model turns (--skip-chat): the agent's view of %s was not exercised", oauthSubjectFixtureServer)
	} else {
		v, err := proveAgentSeesSubjectFixture(cfg, user, other, ps.dexIDToken, otherToken)
		if err != nil {
			return nil, err
		}
		verdicts = append(verdicts, v)
	}

	step("core_auth_logout on the portal's token ends the person's grant: %s through client %s resolves nothing", user.Email, config.KubernetesClientID)
	if err := signOutOfServer(cfg, oauthSubjectFixtureServer, ps.dexIDToken); err != nil {
		return nil, err
	}
	signedOut = true
	if err := expectNoFixtureTools(cfg, oauthSubjectFixtureServer, otherClientToken, user.Email+" (client "+config.KubernetesClientID+", after sign-out)", "toolsets-test-subject-logout-check"); err != nil {
		return nil, err
	}
	if !opts.SkipChat {
		reply, err := agentTurnAs(cfg, toolsetsAgentOAuthSubject, ps.dexIDToken, toolListingPrompt)
		if err != nil {
			return nil, err
		}
		if reported := toolNamesInReply(reply); len(reported) != 0 {
			return nil, fmt.Errorf("%s as %s reported %v after the sign-out of %s", toolsetsAgentOAuthSubject, user.Email, reported, oauthSubjectFixtureServer)
		}
		note("%s as %s after the sign-out: %s", toolsetsAgentOAuthSubject, user.Email, excerpt(reply, 80))
	}
	verdicts = append(verdicts, fmt.Sprintf("PASS: G6 subject sign-out — after core_auth_logout for %s on the portal's token, %s resolves nothing for %s, in another client and in a new Session of its agent", oauthSubjectFixtureServer, selector, user.Email))
	return verdicts, nil
}

// proveAgentSeesSubjectFixture drives the real agent bound to the subject
// fixture through kagent, in Sessions started through agent-manager's
// start_session: as the signed-in person it reports the fixture's tools, as
// another person none.
func proveAgentSeesSubjectFixture(cfg *config.Config, user, other *config.User, userToken, otherToken string) (string, error) {
	prefix := "x_" + oauthSubjectFixtureServer + "_"
	step("The real agent %s through kagent: as %s it reports the subject fixture's tools, as %s none", toolsetsAgentOAuthSubject, user.Email, other.Email)
	if err := awaitAgentsReady(toolsetsAgentOAuthSubject); err != nil {
		return "", err
	}
	reply, err := firstTurnAs(cfg, toolsetsAgentOAuthSubject, userToken, toolListingPrompt)
	if err != nil {
		return "", err
	}
	reported := toolNamesInReply(reply)
	for _, n := range reported {
		if !strings.HasPrefix(n, prefix) {
			return "", fmt.Errorf("%s reported %s, outside %s", toolsetsAgentOAuthSubject, n, serverSelector(oauthSubjectFixtureServer))
		}
	}
	if len(reported) == 0 {
		return "", fmt.Errorf("%s as %s reported none of %s's tools after the person's subject-scoped sign-in (reply: %s) — muster did not adopt the person's grant for the bound actor", toolsetsAgentOAuthSubject, user.Email, oauthSubjectFixtureServer, excerpt(reply, 300))
	}
	note("as %s: %d fixture tools reported", user.Email, len(reported))
	reply, err = agentTurnAs(cfg, toolsetsAgentOAuthSubject, otherToken, toolListingPrompt)
	if err != nil {
		return "", err
	}
	if reported := toolNamesInReply(reply); len(reported) != 0 {
		return "", fmt.Errorf("%s as %s reported %v although %s never signed in to %s", toolsetsAgentOAuthSubject, other.Email, reported, other.Email, oauthSubjectFixtureServer)
	}
	note("as %s: %s", other.Email, excerpt(reply, 80))
	return fmt.Sprintf("PASS: G6 subject end to end — the agent %s (toolset %s), in a Session %s started through start_session, reports the fixture's tools from %s's portal sign-in; in %s's Session it reports none", toolsetsAgentOAuthSubject, serverSelector(oauthSubjectFixtureServer), user.Email, user.Email, other.Email), nil
}

// portalFilterTools calls the muster backend route the Tools step uses:
// GET /api/muster/tools/filter with one toolset= entry per selector and
// include_presets, with the portal's forwarded token.
func portalFilterTools(ps *portalSession, toolset []string, includePresets bool) (*filterToolsResponse, error) {
	q := url.Values{"installation": {platformRelease}, limitKey: {"1000"}}
	for _, sel := range toolset {
		q.Add(toolsetKey, sel)
	}
	if includePresets {
		q.Set("include_presets", "true")
	}
	status, payload, err := ps.musterGet("/tools/filter?" + q.Encode())
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("muster /tools/filter answered %d: %.300v", status, payload)
	}
	// The route relays muster's result; the tool payload sits in its
	// content[0].text like every meta-tool answer, or is already unwrapped.
	raw, _ := json.Marshal(payload)
	var out filterToolsResponse
	if err := json.Unmarshal(raw, &out); err == nil && (len(out.Tools) > 0 || len(out.Presets) > 0 || len(out.ToolsetUnmatched) > 0) {
		return &out, nil
	}
	if text, ok := unwrapKey(payload, "text").(string); ok {
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			return nil, fmt.Errorf("parsing /tools/filter payload: %w\n%.300s", err, text)
		}
		return &out, nil
	}
	if errText, ok := unwrapKey(payload, "error").(string); ok {
		return nil, fmt.Errorf("muster /tools/filter: %s", errText)
	}
	return &out, nil
}

// proveToolsetPortal is the portal half: the Tools step's backend calls
// (presets, live resolution, unmatched selectors) and the create path — the
// Dev Portal's create flow calls agent-manager's create_agent through the
// muster plugin's backend as the signed-in person, the same tool the MCP
// session drives — asserted on what lands: the HelmRelease as agent-manager's
// write with values.toolset, the AgentTemplate binding the agent's
// RemoteMCPServer that carries the header, Ready on the platform Harness.
func proveToolsetPortal(cfg *config.Config, user *config.User, opts ToolsetsTestOptions) ([]string, error) {
	var verdicts []string
	ps, err := backstageLogin(cfg, user)
	if err != nil {
		return nil, err
	}
	note("portal image %s", deploymentImage(platformNamespace, componentBackstage))

	step("The Tools step's backend calls: presets, live resolution, unmatched selectors (/api/muster/tools/filter)")
	presets, err := portalFilterTools(ps, nil, true)
	if err != nil {
		return nil, err
	}
	presetNames := make([]string, 0, len(presets.Presets))
	for _, p := range presets.Presets {
		presetNames = append(presetNames, p.Name)
	}
	for _, want := range []string{presetReadOnlyName, presetNoneName, presetFullName} {
		if !slices.Contains(presetNames, want) {
			return nil, fmt.Errorf("/tools/filter?include_presets=true lacks the built-in preset %s: %v", want, presetNames)
		}
	}
	note("presets offered: %s", strings.Join(presetNames, ", "))
	ro, err := portalFilterTools(ps, []string{presetReadOnly}, false)
	if err != nil {
		return nil, err
	}
	if len(ro.Tools) == 0 {
		return nil, fmt.Errorf("/tools/filter?toolset=%s resolved to nothing", presetReadOnly)
	}
	for _, t := range ro.Tools {
		if !t.Annotations.readOnly() {
			return nil, fmt.Errorf("/tools/filter?toolset=%s includes %s without readOnlyHint", presetReadOnly, t.Name)
		}
	}
	// The Infrastructure preset is the lab's families, as on an installation
	// with one management cluster: every family the lab's cluster is a
	// member of, and no other server's tools.
	infraNote := ""
	if slices.Contains(presetNames, strings.TrimPrefix(presetInfrastructure, "preset:")) {
		infra, err := portalFilterTools(ps, []string{presetInfrastructure}, false)
		if err != nil {
			return nil, err
		}
		families := labFamilies(ps.cfg)
		for _, t := range infra.Tools {
			if !slices.Contains(families, t.Server) {
				return nil, fmt.Errorf("/tools/filter?toolset=%s includes %s of %q, not one of the lab's families %v", presetInfrastructure, t.Name, t.Server, families)
			}
		}
		for _, f := range families {
			if !slices.ContainsFunc(infra.Tools, func(t toolInfo) bool { return t.Server == f }) {
				return nil, fmt.Errorf("/tools/filter?toolset=%s lacks the %s family's tools", presetInfrastructure, f)
			}
		}
		note("%s -> %d tools of the %s families", presetInfrastructure, len(infra.Tools), strings.Join(families, " and "))
		infraNote = fmt.Sprintf(", %s to the %s families (%d tools)", presetInfrastructure, strings.Join(families, " and "), len(infra.Tools))
	}
	unmatched, err := portalFilterTools(ps, []string{"server:agentlab-no-such-server"}, false)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(unmatched.ToolsetUnmatched, "server:agentlab-no-such-server") || len(unmatched.Tools) != 0 {
		return nil, fmt.Errorf("/tools/filter?toolset=server:agentlab-no-such-server: tools=%d unmatched=%v", len(unmatched.Tools), unmatched.ToolsetUnmatched)
	}
	if _, err := portalFilterTools(ps, []string{presetNoSuch}, false); err == nil || !strings.Contains(err.Error(), "unknown preset") {
		return nil, fmt.Errorf("/tools/filter with an unknown preset should relay muster's error, got %v", err)
	}
	note("%s -> %d read-only tools; an unknown server -> toolset_unmatched; an unknown preset -> muster's error relayed", presetReadOnly, len(ro.Tools))
	verdicts = append(verdicts, fmt.Sprintf("PASS: the Tools step's backend (/api/muster/tools/filter) offers the presets [%s], resolves %s live (%d read-only tools)%s and reports unmatched selectors and unknown presets as muster does", strings.Join(presetNames, ", "), presetReadOnly, len(ro.Tools), infraNote))

	if opts.SkipPortal {
		note("skipping the portal's create path (--skip-portal): create_agent through the portal's muster backend was not exercised")
		return verdicts, nil
	}
	writer := portalAgentManagerWriter{ps}
	spec := toolsetsSpec(toolsetsAgentPortal, opts.ModelConfig, []string{presetReadOnly})
	spec.Description = "Throwaway agent of `agentlab toolsets-test`, created through the portal's muster backend; deleted by the same run."
	step("The portal's create path: %s with toolset %v as %s", writer, spec.Toolset, user.Email)
	readiness, written, err := readyAgent(writer, spec, agentReadyTimeout)
	if err != nil {
		return nil, err
	}
	if written.RequestedBy != user.Email {
		return nil, fmt.Errorf("create_agent through the portal carries requestedBy=%q, wanted %q (the portal forwards the person's token)", written.RequestedBy, user.Email)
	}
	release, err := readAgentRelease(toolsetsAgentPortal)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(release.managers, agentManagerFieldManager) {
		return nil, fmt.Errorf("HelmRelease %s has no %s field manager: %q", toolsetsAgentPortal, agentManagerFieldManager, release.managers)
	}
	declared, set, err := release.toolset()
	if err != nil {
		return nil, err
	}
	if !set || !slices.Equal(declared, spec.Toolset) {
		return nil, fmt.Errorf("HelmRelease %s carries values.toolset=%v, wanted %v", toolsetsAgentPortal, declared, spec.Toolset)
	}
	if err := assertAgentRender(readiness.template, readiness.agent, spec, release.value("muster", "url")); err != nil {
		return nil, err
	}
	note("requestedBy=%s; HelmRelease managers %q, values.toolset %v; AgentTemplate Ready on Harness %s, binds %s carrying %s=%s", written.RequestedBy, release.managers, declared, kagentHarness, toolsetsAgentPortal, toolsetHeader, presetReadOnly)
	verdicts = append(verdicts, fmt.Sprintf("PASS: the portal's create path (POST /api/muster/call %screate_agent with the person's forwarded token) lands HelmRelease %s as agent-manager's write with values.toolset [%s], rendered as the AgentTemplate binding RemoteMCPServer %s with %s=%s and Ready on Harness %s", agentManagerToolPrefix, toolsetsAgentPortal, presetReadOnly, toolsetsAgentPortal, toolsetHeader, presetReadOnly, kagentHarness))
	return verdicts, nil
}

// deploymentImage is the image of a Deployment's first container — what
// `kubectl get deploy -o jsonpath={.spec.template.spec.containers[0].image}`
// printed — or "" when the Deployment cannot be read (a note, not a verdict).
func deploymentImage(ns, name string) string {
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	d, err := getObject(ctx, gvrDeployments, ns, name)
	if err != nil {
		return ""
	}
	containers, _, _ := unstructured.NestedSlice(d.Object, "spec", "template", "spec", "containers")
	if len(containers) == 0 {
		return ""
	}
	first, ok := containers[0].(map[string]any)
	if !ok {
		return ""
	}
	image, _, _ := unstructured.NestedString(first, "image")
	return image
}

// oidcClient is a Dex client the lab can run a password grant on, with the
// scope that gives its token the audiences muster accepts.
type oidcClient struct {
	id, secret, scope string
}

// portalClientOf is the client whose id_token the portal forwards to muster:
// its own client from the dedicated-portal-client chart on, agent-platform
// before. muster's principal carries azp, so only a token of this client
// shares the portal's muster session.
func portalClientOf(cfg *config.Config) oidcClient {
	if cfg.DedicatedPortalClientChart() {
		return oidcClient{config.BackstageClientID, config.BackstageClientSecret,
			musterLoginScopes + " " + crossClientScopePrefix + config.AgentPlatformClientID}
	}
	return oidcClient{config.AgentPlatformClientID, config.AgentPlatformClientSecret, musterLoginScopes}
}
