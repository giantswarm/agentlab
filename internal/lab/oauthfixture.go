package lab

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/giantswarm/agentlab/internal/config"
)

// Words of OAuth's requests and answers.
const (
	oauthClientID    = "client_id"
	oauthRedirectURI = "redirect_uri"
	oauthCodeParam   = "code"
	oauthStateParam  = "state"
)

// The per-server OAuth sign-in fixture.
//
// Every downstream the lab aggregates (mcp-kubernetes, mcp-prometheus,
// model-manager) authenticates the user through the forwarded Dex id_token
// (auth.forwardToken), so nothing exercises muster's OAuth *client* role: the
// proxy behind core_auth_login and the portal's per-server "Sign in" button,
// which hands the user a challenge URL, walks the browser through the
// downstream's authorization server and keeps the token per session. The lab
// turns that role on (muster.muster.oauth.mcpClient in
// agent-platform-values.yaml.tmpl — the umbrella leaves it off, real
// installations turn it on) and ships one downstream that declares auth.type
// oauth and reads Auth Required until a session signs in, so the path can be
// driven and proven headlessly — challenge AND completed sign-in.
//
// The downstream is muster's own protected /mcp (a 401 with RFC 9728 metadata
// at zero cost); the authorization server is PINNED to the lab Dex with the
// platform client (spec.auth.authorizationServer, the GitHub-App shape), not
// discovered. Discovery would name muster's own authorization server, which
// identifies clients by Client ID Metadata Document, and its SSRF guards
// refuse every lab hostname — the metadata URL and a registered redirect URI
// alike resolve to the edge's cluster IP in-cluster and to loopback outside —
// so no sign-in could ever complete there. Dex matches redirect URIs exactly
// (dex.yaml.tmpl lists muster's proxy callback on the client), and the token
// it issues carries the platform client's audience, which the endpoint
// trusts: signing in connects muster to itself and surfaces its own tools
// under x_lab-oauth-fixture_ for that session. Harmless, per session, and
// exactly what the toolset proof needs (toolsetstest.go: a toolset naming
// the server resolves to its tools only for the session that signed in).
const (
	// oauthFixtureServer is the fixture MCPServer's name — what the proofs
	// sign in to and what the portal lists.
	oauthFixtureServer = "lab-oauth-fixture"
	// oauthSubjectFixtureServer is the fixture's twin with grantScope
	// subject: a sign-in belongs to the person, so it reaches the Sessions
	// their agents run in (toolsets-test).
	oauthSubjectFixtureServer = "lab-oauth-subject-fixture"
	// musterServiceHost is the muster Service's in-cluster host, which
	// reaches the host-network pod on the node and the pod-network replicas
	// of platform.musterPodNetwork alike.
	musterServiceHost = componentMuster + "." + platformNamespace + ".svc.cluster.local"
	// oauthFixtureURL is muster's own protected /mcp, in-cluster, at
	// musterServiceHost.
	oauthFixtureURL = "http://" + musterServiceHost + ":8090/mcp"
	// oauthProxyStartPath is muster's OAuth proxy start endpoint, the path
	// every sign-in challenge points the browser at (muster's
	// DefaultOAuthProxyStartPath; the chart renders no override).
	oauthProxyStartPath = "/oauth/proxy/start"
	// oauthProxyCallbackPath is where the authorization server sends the
	// browser back (the chart's callbackPath default); registered on the
	// platform client in dex.yaml.tmpl.
	oauthProxyCallbackPath = "/oauth/proxy/callback"
	// maxSignInForms bounds the Dex login forms one sign-in answers: the
	// identity check's and the upstream's.
	maxSignInForms = 2
	// maxSignInConsents bounds the consent pages one sign-in answers after
	// the first Dex form: the server's own authorization server's.
	maxSignInConsents = 1
	// mcpServerStateAuthRequired is the CRD status.state of a reachable remote
	// server that answered 401 — muster's api.StateAuthRequired, spelled the
	// CRD way.
	mcpServerStateAuthRequired = "Auth Required"
	// mcpServerStateConnected is the state once a session signed in to the
	// server and muster holds a connection to it.
	mcpServerStateConnected = "Connected"
	// mcpServerStateAwaitingSession is the CRD status.state of a server muster
	// serves per session with the caller's identity (auth.forwardToken or
	// tokenExchange) while no session is connected: muster's token-less probe
	// reached it — muster's api.StateAwaitingSession (from muster 5.28.0; such
	// a server read Auth Required before).
	mcpServerStateAwaitingSession = "Awaiting Session"
	// mcpServerStateFailed is the CRD status.state of a server muster could
	// not reach, while its reconnect backoff runs.
	mcpServerStateFailed = "Failed"
	// fixtureDeleteWait bounds how long a removed fixture member may take to
	// go away — kubectl's default delete waits too.
	fixtureDeleteWait = 2 * time.Minute
)

// ensureOAuthFixture applies the fixture and waits until muster reports it
// Auth Required. After the umbrella install on purpose: the MCPServer CRD
// ships with muster. On a fresh install the first dial 401s at once; on a
// re-run the CR already exists and the new muster pod's startup dial found no
// listener yet (Failed), so the wait spans muster's reconnect backoff — about
// a minute, measured.
func ensureOAuthFixture(cfg *config.Config) error {
	step("Creating the OAuth sign-in fixture (MCPServer %s)", oauthFixtureServer)
	rendered, _, err := renderManifest(cfg, "oauth-fixture.yaml.tmpl")
	if err != nil {
		return err
	}
	if _, err := applyManifests(context.Background(), rendered); err != nil {
		return err
	}
	for _, name := range []string{oauthFixtureServer, oauthSubjectFixtureServer} {
		if err := waitMCPServerState(name, oauthFixtureHealthyStates...); err != nil {
			return err
		}
	}
	return nil
}

// oauthFixtureHealthyStates are the CR states of a reachable fixture: Auth
// Required while no session is signed in, Connected while one is — a
// completed sign-in (toolsets-test, the portal's Sign in) connects muster to
// the endpoint for that session, and the connection outlives the session's
// sign-out until its next use. Failed is the state that means trouble.
var oauthFixtureHealthyStates = []string{mcpServerStateAuthRequired, mcpServerStateConnected}

// isAuthRequiredState accepts both spellings of muster's auth-required state:
// the CRD's "Auth Required" and the service-state token "auth_required".
func isAuthRequiredState(state string) bool {
	return strings.EqualFold(strings.ReplaceAll(state, "_", " "), mcpServerStateAuthRequired)
}

// authChallenge is what core_auth_login answers for a server the session is
// not signed in to: the prose plus the machine-readable sign-in URL (the
// portal reads structuredContent.authUrl, never the text).
type authChallenge struct {
	authURL        string
	state          string
	clientIDMethod string
}

// signInChallenge runs core_auth_login for server on the session and parses
// the challenge, asserting the sign-in URL is muster's OAuth proxy
// start endpoint on the public URL, carrying a state.
func signInChallenge(cfg *config.Config, s *musterSession, server string) (*authChallenge, error) {
	// core_auth_login is a core tool: reachable only through muster's
	// call_tool meta-tool, whose envelope carries the challenge's
	// structuredContent — the same envelope the portal's backend unwraps.
	env, err := s.callToolEnvelope("core_auth_login", map[string]any{serverKey: server})
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(env.Content[0].Text)
	if env.IsError {
		return nil, fmt.Errorf("core_auth_login refused: %s", text)
	}
	authURL, _ := env.StructuredContent["authUrl"].(string)
	if authURL == "" {
		return nil, fmt.Errorf("core_auth_login answered no structuredContent.authUrl — not a challenge:\n%s", text)
	}
	wantPrefix := cfg.MusterBaseURL() + oauthProxyStartPath + "?state="
	if !strings.HasPrefix(authURL, wantPrefix) {
		return nil, fmt.Errorf("sign-in URL %q is not muster's proxy start endpoint (want %s…)", authURL, wantPrefix)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		return nil, fmt.Errorf("sign-in URL %q: %w", authURL, err)
	}
	state := u.Query().Get("state")
	if state == "" {
		return nil, fmt.Errorf("sign-in URL %q carries an empty state", authURL)
	}
	method, _ := env.StructuredContent["clientIdMethod"].(string)
	return &authChallenge{authURL: authURL, state: state, clientIDMethod: method}, nil
}

// proveOAuthSignIn is the headless per-server sign-in proof, on a fresh MCP
// session (the shape of one portal user's session): list_tools flags the
// fixture as requiring auth; core_auth_login answers a challenge whose URL is
// muster's OAuth proxy start endpoint with a state; a second call answers a
// fresh state (every Sign in click gets its own challenge, backstage#2203);
// and the URL is redeemable — GET-ing it redirects the browser on to the
// authorization server (muster's own /oauth/authorize here) instead of
// rejecting the state.
func proveOAuthSignIn(cfg *config.Config, token string) error {
	// The challenge itself does not depend on the CR state, but right after a
	// muster restart the CR reads Failed until muster's retry finds its own
	// listener — and a Failed fixture is what the portal would show. Connected
	// (another session signed in) is as healthy as Auth Required: sign-ins
	// are per session, and this session has none.
	if err := waitMCPServerState(oauthFixtureServer, oauthFixtureHealthyStates...); err != nil {
		return err
	}
	s, err := openMusterSession(cfg, token, "platform-test-oauth")
	if err != nil {
		return err
	}

	res, err := s.callTool("list_tools", nil)
	if err != nil {
		return err
	}
	var listing struct {
		ServersRequiringAuth []struct {
			Name     string `json:"name"`
			Status   string `json:"status"`
			AuthTool string `json:"auth_tool"`
		} `json:"servers_requiring_auth"`
	}
	if err := json.Unmarshal([]byte(innerText(res)), &listing); err != nil {
		return fmt.Errorf("parsing list_tools payload: %w", err)
	}
	flagged := false
	for _, srv := range listing.ServersRequiringAuth {
		if srv.Name == oauthFixtureServer {
			flagged = true
			note("list_tools: %s status=%s auth_tool=%s", srv.Name, srv.Status, srv.AuthTool)
		}
	}
	if !flagged {
		return fmt.Errorf("list_tools does not list %s under servers_requiring_auth", oauthFixtureServer)
	}

	first, err := signInChallenge(cfg, s, oauthFixtureServer)
	if err != nil {
		return err
	}
	note("challenge: %s%s?state=%.12s… (client id via %s)",
		cfg.MusterBaseURL(), oauthProxyStartPath, first.state, first.clientIDMethod)
	second, err := signInChallenge(cfg, s, oauthFixtureServer)
	if err != nil {
		return fmt.Errorf("second core_auth_login: %w", err)
	}
	if second.state == first.state {
		return fmt.Errorf("the second core_auth_login reused the first challenge's state — Sign in cannot be reopened with a fresh challenge")
	}
	note("a second core_auth_login answers a fresh state")

	// Redeem the URL the way the browser would, minus following the redirect:
	// the proxy start endpoint sends the browser to the pinned authorization
	// server's authorization endpoint — the lab Dex.
	transport, err := labTLSTransport()
	if err != nil {
		return err
	}
	noFollow := &http.Client{Transport: transport, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(second.authURL)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	location := resp.Header.Get("Location")
	if resp.StatusCode < 300 || resp.StatusCode > 399 || location == "" {
		return fmt.Errorf("the proxy start endpoint answered %d instead of redirecting to the authorization server:\n%.300s",
			resp.StatusCode, strings.TrimSpace(string(body)))
	}
	target, err := url.Parse(location)
	if err != nil {
		return fmt.Errorf("proxy start redirect %q: %w", location, err)
	}
	// The fixture applied by this binary pins Dex (the browser lands on Dex's
	// authorization endpoint); one applied by an older `agentlab platform`
	// discovers muster's own authorization server instead. Both are the
	// authorization server's endpoint; the pinned one is the one a sign-in
	// can complete against (oauth-fixture.yaml.tmpl).
	switch {
	case strings.HasPrefix(location, cfg.Issuer()+"/auth"):
		note("proxy start redirects to %s://%s%s (the pinned authorization server, client %s)",
			target.Scheme, target.Host, target.Path, target.Query().Get(oauthClientID))
	case strings.Contains(target.Path, "authorize"):
		note("proxy start redirects to %s://%s%s (the discovered authorization server — the fixture is not pinned to Dex: re-run `agentlab platform` with this binary for a sign-in that completes)",
			target.Scheme, target.Host, target.Path)
	default:
		return fmt.Errorf("the proxy start endpoint redirected to %s, not to an authorization endpoint", location)
	}
	return nil
}

// completeSignIn finishes a per-server sign-in the way the browser does after
// the portal (or core_auth_login) handed it the challenge URL: follow the
// proxy start endpoint to the authorization server's login form, submit the
// user's credentials, and follow Dex back through muster's proxy callback to
// its success page (signInCompleted). The session that produced the
// challenge — identified by the state — then holds the server's token.
func completeSignIn(challengeURL string, user *config.User) error {
	return completeSignInAt(challengeURL, user, oauthProxyCallbackPath)
}

// completeSignInAt is completeSignIn for a server whose sign-in comes back
// on callbackPath: an organization namespace's own callback
// (tenantstest_muster.go) instead of muster's proxy callback.
func completeSignInAt(challengeURL string, user *config.User, callbackPath string) error {
	return completeSignInEnding(challengeURL, user, "the success page of muster's callback "+callbackPath, func(end *url.URL, body []byte) bool {
		return end.Path == callbackPath && signInCompleted(body)
	})
}

// completeSignInEnding is completeSignIn for a chain that ends elsewhere
// than on muster's success page: done judges the page the last redirect
// landed on, named by where.
func completeSignInEnding(challengeURL string, user *config.User, where string, done func(end *url.URL, body []byte) bool) error {
	transport, err := labTLSTransport()
	if err != nil {
		return err
	}
	return completeSignInVia(transport, challengeURL, user, where, done)
}

// completeSignInVia is completeSignInEnding on transport.
func completeSignInVia(transport http.RoundTripper, challengeURL string, user *config.User, where string, done func(end *url.URL, body []byte) bool) error {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	browser := &http.Client{Jar: jar, Transport: transport, Timeout: 60 * time.Second}
	resp, err := browser.Get(challengeURL)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	// muster asks before it lets a client it has not seen the person approve
	// (a CIMD client such as klaus-gateway's); the person allows it.
	if resp, body, err = approveConsentPage(browser, resp, body); err != nil {
		return err
	}
	landed := resp.Request.URL.String()
	if local := localConnectorLink(resp.Request.URL, body); resp.StatusCode == http.StatusOK && local != "" && !strings.Contains(landed, "/auth/local") {
		// A Dex with more than one connector (platform.githubSignIn) shows
		// its chooser first; the local connector's link leads to the form.
		resp, err = browser.Get(local)
		if err != nil {
			return err
		}
		body, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		landed = resp.Request.URL.String()
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(landed, "/auth/local") {
		return fmt.Errorf("the sign-in did not reach Dex's login form (landed on %s with %d):\n%.300s",
			landed, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	// muster's identity check signs the person in to Dex before the
	// upstream's own authorization does, so the chain can show a second
	// login form, one per authorization request, and a server's own
	// authorization server asks the person to allow muster's client between
	// them (mcp-oauth's consent page). The walk answers each page as it comes.
	// The same form again is a refused login.
	answered := map[string]bool{}
	for consents := 0; ; {
		if strings.Contains(resp.Request.URL.Path, "/auth/local") && len(answered) < maxSignInForms {
			form := resp.Request.URL.String()
			if answered[form] {
				return fmt.Errorf("the sign-in's Dex login form refused %s's credentials (the form again at %s):\n%.300s", user.Email, form, excerpt(string(body), 300))
			}
			answered[form] = true
			resp, err = browser.PostForm(form, url.Values{"login": {user.Email}, passwordParam: {user.Password}})
			if err != nil {
				return err
			}
			body, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			continue
		}
		if consents == maxSignInConsents {
			break
		}
		next, nextBody, err := approveConsentPage(browser, resp, body)
		if err != nil {
			return err
		}
		if next == resp {
			break
		}
		resp, body = next, nextBody
		consents++
	}
	final := resp.Request.URL.String()
	if resp.StatusCode != http.StatusOK || !done(resp.Request.URL, body) {
		return fmt.Errorf("the sign-in did not end on %s (ended on %s with %d):\n%.300s",
			where, final, resp.StatusCode, excerpt(string(body), 300))
	}
	return nil
}

// approveConsentPage answers an authorization server's consent page the way
// the person does: the page's POST form carrying a consent_id, submitted with
// decision=approve and the form's own origin, redirects followed. Any other
// page is returned as it came.
func approveConsentPage(browser *http.Client, resp *http.Response, body []byte) (*http.Response, []byte, error) {
	if resp.StatusCode != http.StatusOK {
		return resp, body, nil
	}
	for _, form := range htmlForms(body) {
		consentID := form.fields.Get("consent_id")
		if form.method != htmlPost || consentID == "" {
			continue
		}
		ref, err := url.Parse(form.action)
		if err != nil {
			return nil, nil, fmt.Errorf("the consent page at %s has an unreadable form action %q: %w", resp.Request.URL, form.action, err)
		}
		action := resp.Request.URL.ResolveReference(ref)
		request, err := http.NewRequest(http.MethodPost, action.String(), strings.NewReader(url.Values{
			"consent_id": {consentID}, consentDecisionParam: {consentApprove},
		}.Encode()))
		if err != nil {
			return nil, nil, err
		}
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Origin", action.Scheme+"://"+action.Host)
		approved, err := browser.Do(request)
		if err != nil {
			return nil, nil, fmt.Errorf("approving the consent page at %s: %w", action, err)
		}
		approvedBody, _ := io.ReadAll(approved.Body)
		_ = approved.Body.Close()
		return approved, approvedBody, nil
	}
	return resp, body, nil
}

// localConnectorLinkPattern is the local connector's link on Dex's connector
// chooser (`/auth/local?req=…`, relative or absolute).
var localConnectorLinkPattern = regexp.MustCompile(`href="([^"]*/auth/local\?[^"]*)"`)

// localConnectorLink is the local connector's link on Dex's connector
// chooser page, resolved against the page's URL; "" when the page has none.
func localConnectorLink(page *url.URL, body []byte) string {
	m := localConnectorLinkPattern.FindSubmatch(body)
	if m == nil {
		return ""
	}
	ref, err := url.Parse(html.UnescapeString(string(m[1])))
	if err != nil {
		return ""
	}
	return page.ResolveReference(ref).String()
}

// restartOAuthFixture asks muster for a one-shot restart of the fixture's
// service (spec.restartRequestedAt, acted on once per value), which closes
// every pooled connection and returns the CR to Auth Required. Best effort:
// the lab's state is not the proof's verdict.
func restartOAuthFixture() {
	restartFixtureServer(oauthFixtureServer)
}

// restartFixtureServer is restartOAuthFixture for one fixture MCPServer by
// name.
func restartFixtureServer(name string) {
	stamp := time.Now().UTC().Format(time.RFC3339)
	if err := requestMCPServerRestart(name, stamp); err != nil {
		note("could not request a restart of %s (%v); it reads Connected until the signed-in session's token expires", name, err)
		return
	}
	if err := waitMCPServerState(name, mcpServerStateAuthRequired); err != nil {
		note("%s did not return to Auth Required after the restart request: %v", name, err)
		return
	}
	note("%s back to Auth Required", name)
}

// requestMCPServerRestart merge-patches spec.restartRequestedAt on one
// MCPServer with the given stamp: muster restarts the server's service once
// per new value (closing its connections, dialing again at once).
func requestMCPServerRestart(name, stamp string) error {
	gvr, err := gvrFor(musterMCPServerResource)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	body := fmt.Sprintf(`{"spec":{"restartRequestedAt":%q}}`, stamp)
	return patchObject(ctx, gvr, platformNamespace, name, types.MergePatchType, []byte(body))
}
