package lab

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/giantswarm/agentlab/internal/config"
	apiv1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1"
)

func dialTurnAPI(cfg *config.Config, email string) (*kagentAPI, error) {
	user := cfg.FindUser(email)
	if user == nil {
		return nil, fmt.Errorf("no lab user %q in agentlab.yaml", email)
	}
	token, err := passwordGrant(cfg, config.AgentPlatformClientID, config.AgentPlatformClientSecret,
		user.Email, user.Password, musterLoginScopes)
	if err != nil {
		return nil, err
	}
	return dialKagentAPI(cfg, token)
}

// ObserveSuspension waits for an existing Session's actor without starting a turn.
func ObserveSuspension(ctx context.Context, cfg *config.Config, email, sessionID string) error {
	api, err := dialTurnAPI(cfg, email)
	if err != nil {
		return err
	}
	defer api.close()
	ctx, cancel := context.WithTimeout(ctx, kagentTurnTimeout)
	defer cancel()
	_, err = api.awaitIdleSuspended(ctx, sessionID)
	return err
}

// Turn is `agentlab turn`: one conversation with an agent as a lab user, the
// way the surfaces drive it — the person's Dex id_token on the kagent
// controller's gRPC route through the edge. With no template it prints the
// roster the person sees in every namespace (ListAgents as that person with
// no namespace, as klaus-gateway and the portal ask, or the gRPC status when
// the controller refuses). With a template and a prompt it starts a Session,
// through agent-manager's start_session as the person, of the Agent that
// pairs the template with a Harness — the Agent named after
// the template, or with harness set the one pairing the template with that
// Harness, among the Agents of namespace when one is given and of every
// namespace otherwise, in the Agent's own namespace —
// streams one turn, prints the answer and the terminal task state,
// and deletes the session — unless keep is set, which leaves the session for
// a later turn, or sessionID names one to continue — after waiting for
// kagent's idle settlement to suspend its actor to the snapshot store when
// suspend is set, so the turn proves the restore. A turn that pauses for tool approval prints the request and
// stops, unless decide is "approve" or "reject": then every request is
// answered that way until the task settles.
func Turn(cfg *config.Config, email, namespace, template, harness, prompt, sessionID, decide, reason, eventsFile, shareWith string, shareTTL time.Duration, keep, suspend bool) error {
	api, err := dialTurnAPI(cfg, email)
	if err != nil {
		return err
	}
	defer api.close()
	ms, err := openMusterSession(cfg, api.token, "agentlab-turn")
	if err != nil {
		return err
	}
	viaManager := managerDelete(ms)
	if eventsFile != "" {
		f, err := os.Create(eventsFile) // #nosec G304 -- a path the lab user names
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		api.events = f
	}
	ctx, cancel := context.WithTimeout(context.Background(), kagentTurnTimeout)
	defer cancel()

	if template == "" && sessionID == "" {
		listings, err := api.rosterListings(ctx)
		if code := status.Code(err); err != nil && code != codes.Unknown {
			fmt.Printf("roster refused for %s: %s: %s\n", email, code, status.Convert(err).Message())
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Printf("roster for %s (%d agents):\n", email, len(listings))
		for _, l := range listings {
			fmt.Println(rosterEntry(l))
		}
		return nil
	}

	started := time.Now()
	var session *apiv1.Session
	created := sessionID == ""
	if created {
		var agent agentListing
		if agent, session, err = startTurnSession(ctx, ms, api, namespace, template, harness); err != nil {
			return err
		}
		sessionID = session.GetId()
		fmt.Printf("session: %s of Agent %s on Harness %s (creator %s, %s)\n", sessionID, agent.qualifiedName(), agent.Harness, session.GetCreator(), sessionState(session))
	} else {
		if session, err = api.getSession(ctx, sessionID); err != nil {
			return err
		}
		fmt.Printf("session: %s of Agent %s (continued)\n", sessionID, agentTenant(session.GetAgent().GetRef()))
		if suspend {
			if session, err = api.awaitIdleSuspended(ctx, sessionID); err != nil {
				return err
			}
		}
	}
	turnAPI := api
	var share *sessionShare
	if shareWith != "" {
		if share, err = shareSession(ctx, cfg, api, sessionID, shareWith, shareTTL); err != nil {
			return err
		}
		turnAPI = share.client
	}
	t, err := turnAPI.decidedTurn(session, prompt, decide, reason)
	if err != nil {
		if rerr := endTurn(viaManager, share, sessionID, created && !keep); rerr != nil {
			note("%v", rerr)
		}
		return fmt.Errorf("A2A turn on session %s: %w", sessionID, err)
	}
	fmt.Printf("state: %s (%s)\nelapsed: %s\nanswer: %s\n", stateName(t.state()), t.statesString(), time.Since(started).Round(time.Millisecond), t.text())
	if len(t.statusMeta) != 0 {
		if raw, err := json.Marshal(t.statusMeta); err == nil {
			fmt.Printf("status metadata: %s\n", raw)
		}
	}
	if usage, ok := usageOf(t.finalMeta); ok {
		if raw, err := json.Marshal(usage); err == nil {
			fmt.Printf("usage: %s\n", raw)
		}
	}
	if err := endTurn(viaManager, share, sessionID, !keep); err != nil {
		return err
	}
	if keep {
		fmt.Println(keptLine(sessionID))
	}
	return nil
}

// keptLine is what `turn --keep` prints for the Session it leaves: its id,
// how to continue it, and how to delete it.
func keptLine(sessionID string) string {
	return fmt.Sprintf("kept: %s (continue with agentlab turn --session %s …; delete with agentlab turn --session %s --delete)", sessionID, sessionID, sessionID)
}

// DeleteSession is `agentlab turn --session <id> --delete`: the lab user
// deletes a Session kept by an earlier `turn --keep`, as its creator, the way
// a turn's own cleanup does — agent-manager's delete_session, retried
// while the Session's runtime work settles — which releases its actor and
// snapshot and muster's binding of the actor.
func DeleteSession(cfg *config.Config, email, sessionID string) error {
	user := cfg.FindUser(email)
	if user == nil {
		return fmt.Errorf("no lab user %q in agentlab.yaml", email)
	}
	token, err := passwordGrant(cfg, config.AgentPlatformClientID, config.AgentPlatformClientSecret,
		user.Email, user.Password, musterLoginScopes)
	if err != nil {
		return err
	}
	api, err := dialKagentAPI(cfg, token)
	if err != nil {
		return err
	}
	defer api.close()
	ms, err := openMusterSession(cfg, token, "agentlab-turn")
	if err != nil {
		return err
	}
	return deleteKeptSession(api, managerDelete(ms), user.Email, sessionID)
}

// managerDelete deletes a Session through agent-manager's delete_session as
// the person ms signs in as, which also removes muster's binding of the
// Session's actor.
func managerDelete(ms *musterSession) func(ctx context.Context, id string) error {
	return func(ctx context.Context, id string) error {
		_, err := deleteThroughManager(ctx, ms, id)
		return err
	}
}

// deleteKeptSession deletes the person's Session and confirms it gone. The
// controller scopes a Session to its creator and answers NotFound for one of
// another user, which deleteSession takes for already gone; the Session is
// therefore read first, so an id the person cannot see — another user's, or
// none at all — is refused instead of reported deleted. remove is the delete:
// agent-manager's delete_session, which also removes muster's binding of
// the Session's actor.
func deleteKeptSession(api *kagentAPI, remove func(ctx context.Context, id string) error, email, sessionID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), sessionDeleteTimeout)
	defer cancel()
	session, err := api.getSession(ctx, sessionID)
	if status.Code(err) == codes.NotFound {
		return fmt.Errorf("%s has no Session %s to delete: it is gone, or another user's", email, sessionID)
	}
	if err != nil {
		return err
	}
	if err := remove(ctx, sessionID); err != nil {
		return err
	}
	if _, err := api.getSession(ctx, sessionID); status.Code(err) != codes.NotFound {
		return fmt.Errorf("session %s still answers GetSession after its delete: %v", sessionID, err)
	}
	fmt.Printf("deleted: %s of Agent %s (creator %s, was %s)\n", sessionID, session.GetAgent().GetRef().GetName(), session.GetCreator(), sessionState(session))
	return nil
}

// endTurn cleans up after a turn in the order the controller needs: the
// share, when there is one, is revoked while its Session still exists and
// the shared client closed, then the Session is deleted with remove when
// drop is set.
func endTurn(remove func(ctx context.Context, id string) error, share *sessionShare, sessionID string, drop bool) error {
	share.end()
	if !drop {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionDeleteTimeout)
	defer cancel()
	if err := remove(ctx, sessionID); err != nil {
		return err
	}
	fmt.Printf("deleted: %s\n", sessionID)
	return nil
}

// rosterEntry is one roster entry as `turn --list` prints it: the technical
// name, the template and the Harness the Agent pairs, the display name, and
// why the Agent cannot start a conversation when it cannot.
func rosterEntry(l agentListing) string {
	line := fmt.Sprintf("  %s/%s", l.Namespace, l.Name)
	if l.Template != "" {
		line += "  template=" + l.Template
	}
	if l.Harness != "" {
		line += "  harness=" + l.Harness
	}
	if l.DisplayName != "" {
		line += fmt.Sprintf("  %q", l.DisplayName)
	}
	if l.Unavailable != "" {
		line += "  unavailable: " + l.Unavailable
	}
	return line
}

// rosterListings is the roster `turn` prints and selects from: every Agent
// the person may list, in every namespace — ListAgents and
// ListAgentTemplates with no namespace, as klaus-gateway and the portal ask —
// each read with the AgentTemplate of its own namespace.
func (a *kagentAPI) rosterListings(ctx context.Context) ([]agentListing, error) {
	agents, err := a.listAgentsIn(ctx, "")
	if err != nil {
		return nil, err
	}
	templates, err := a.listTemplatesIn(ctx, "")
	if err != nil {
		return nil, err
	}
	byRef := templatesByRef(templates)
	listings := make([]agentListing, 0, len(agents))
	for _, agent := range agents {
		listings = append(listings, listingOf(agent, byRef))
	}
	return listings, nil
}

// startTurnSession starts the Session of `turn --template`: of the Agent
// selectAgent picks among the person's roster of every namespace, through
// agent-manager's start_session as the person ms signs in as, in that
// Agent's own namespace.
func startTurnSession(ctx context.Context, ms *musterSession, api *kagentAPI, namespace, template, harness string) (agentListing, *apiv1.Session, error) {
	listings, err := api.rosterListings(ctx)
	if err != nil {
		return agentListing{}, nil, err
	}
	agent, err := selectAgent(listings, namespace, template, harness)
	if err != nil {
		return agentListing{}, nil, err
	}
	session, err := startSessionOf(ctx, ms, api, &sessionSet{api: api, manager: ms}, "", agent.ref(), uuid.NewString())
	if err != nil {
		return agentListing{}, nil, err
	}
	return agent, session, nil
}

// selectAgent is the Agent a conversation with the named template is created
// of: among the listed Agents referencing the template (or written inline
// and named after it) — those of namespace when one is given — the one
// referencing the named Harness, else the one that reports Ready, as the
// roster reads it — the one the portal and Swarmgeist pick. A template the
// person's roster does not list, or one no Harness runs yet, is refused with
// the roster's reason; so is a name whose Agents are in more than one
// namespace when no namespace is given, before the Harness or the readiness
// could pick one of them.
func selectAgent(listings []agentListing, namespace, template, harness string) (agentListing, error) {
	var candidates []agentListing
	for _, l := range listings {
		if namespace != "" && l.Namespace != namespace {
			continue
		}
		if l.Template == template || (l.Template == "" && l.Name == template) {
			candidates = append(candidates, l)
		}
	}
	if len(candidates) == 0 {
		where := "this user's roster"
		if namespace != "" {
			where += " in namespace " + namespace
		}
		return agentListing{}, fmt.Errorf("AgentTemplate %s is not in %s: no Agent pairs it with a Harness (agentlab turn --list)", template, where)
	}
	if namespaces := namespacesOf(candidates); len(namespaces) > 1 {
		return agentListing{}, fmt.Errorf("AgentTemplate %s has Agents in more than one namespace of this user's roster (%s): name one with --namespace", template, strings.Join(namespaces, ", "))
	}
	if harness != "" {
		for _, l := range candidates {
			if l.Harness == harness {
				if l.Unavailable != "" {
					return agentListing{}, fmt.Errorf("agent %s cannot start a conversation: %s", l.qualifiedName(), l.Unavailable)
				}
				return l, nil
			}
		}
		return agentListing{}, fmt.Errorf("no Agent pairs AgentTemplate %s with Harness %s (the roster has %s)", template, harness, agentNames(candidates))
	}
	for _, l := range candidates {
		if l.Unavailable == "" {
			return l, nil
		}
	}
	return agentListing{}, fmt.Errorf("agent %s cannot start a conversation: %s", candidates[0].qualifiedName(), candidates[0].Unavailable)
}

// namespacesOf is the namespaces of the listings, each once, in the order
// first listed.
func namespacesOf(listings []agentListing) []string {
	var namespaces []string
	for _, l := range listings {
		if !slices.Contains(namespaces, l.Namespace) {
			namespaces = append(namespaces, l.Namespace)
		}
	}
	return namespaces
}

// agentNames words the candidates as `namespace/name (harness)`.
func agentNames(listings []agentListing) string {
	names := make([]string, 0, len(listings))
	for _, l := range listings {
		names = append(names, fmt.Sprintf("%s (Harness %s)", l.qualifiedName(), l.Harness))
	}
	return strings.Join(names, ", ")
}

// decidedTurn drives one turn. Paused at input-required with no decision, it
// prints the approval request and returns the paused turn; with one, it
// answers until the task settles, which must then be completed.
func (a *kagentAPI) decidedTurn(session *apiv1.Session, prompt, decide, reason string) (*turn, error) {
	paused, err := a.turnOn(session, userMessage(prompt))
	if err != nil {
		return nil, err
	}
	if paused.state() != a2a.TaskStateInputRequired {
		if _, err := paused.completedText(); err != nil {
			return nil, err
		}
		return paused.turn, nil
	}
	if paused.approval != nil {
		fmt.Printf("paused for approval: %s\n", strings.Join(paused.approval.toolNames(), ", "))
	}
	if decide == "" {
		return paused.turn, nil
	}
	settled, decided, err := a.decideUntilSettled(session, paused, decide == "approve", reason)
	if err != nil {
		return nil, err
	}
	fmt.Printf("decisions: %d %s (%s)\n", len(decided), decide, strings.Join(decided, "; "))
	if _, err := settled.completedText(); err != nil {
		return nil, err
	}
	return settled, nil
}

// sessionShare is a read-write share of a session with another lab user:
// the client whose calls turn as that user, and the share the owner
// withdraws after the turn.
type sessionShare struct {
	owner  *kagentAPI
	client *kagentAPI
	id     string
}

// shareSession shares the session with another lab user: the owner creates
// a read-write share (expiring after ttl when one is given), and the other
// user's calls carry their own bearer plus the share token, which
// supplements their identity.
func shareSession(ctx context.Context, cfg *config.Config, owner *kagentAPI, sessionID, email string, ttl time.Duration) (*sessionShare, error) {
	user := cfg.FindUser(email)
	if user == nil {
		return nil, fmt.Errorf("no lab user %q in agentlab.yaml", email)
	}
	req := &apiv1.CreateSessionShareRequest{
		SessionId:  sessionID,
		Permission: apiv1.SessionSharePermission_SESSION_SHARE_PERMISSION_READ_WRITE,
	}
	if ttl > 0 {
		req.Ttl = durationpb.New(ttl)
	}
	resp, err := owner.sessions.CreateSessionShare(owner.callCtx(ctx), req)
	if err != nil {
		return nil, fmt.Errorf("sharing %s: %w", sessionID, err)
	}
	share := &sessionShare{owner: owner, id: resp.GetShare().GetId()}
	token, err := passwordGrant(cfg, config.AgentPlatformClientID, config.AgentPlatformClientSecret, user.Email, user.Password, musterLoginScopes)
	if err != nil {
		share.revoke()
		return nil, err
	}
	if share.client, err = dialKagentAPI(cfg, token); err != nil {
		share.revoke()
		return nil, err
	}
	share.client.extra = metadata.Pairs("x-share-token", resp.GetToken())
	expiry := "no expiry"
	if at := resp.GetShare().GetExpiresAt(); at != nil {
		expiry = "expires " + at.AsTime().UTC().Format(time.RFC3339)
	}
	fmt.Printf("shared: %s read-write with %s (share %s, %s)\n", sessionID, user.Email, share.id, expiry)
	return share, nil
}

// end withdraws the share and closes the shared client; no share, nothing.
func (s *sessionShare) end() {
	if s == nil {
		return
	}
	s.revoke()
	s.client.close()
}

// revoke withdraws the share. One the controller no longer knows (it
// expired, or its Session is gone) is withdrawn already.
func (s *sessionShare) revoke() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := s.owner.sessions.RevokeSessionShare(s.owner.callCtx(ctx), &apiv1.RevokeSessionShareRequest{ShareId: s.id})
	switch status.Code(err) {
	case codes.OK:
		fmt.Printf("share revoked: %s\n", s.id)
	case codes.NotFound:
	default:
		note("revoking share %s: %v", s.id, err)
	}
}
