package lab

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	apiv1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1"

	"github.com/giantswarm/agentlab/internal/config"
)

// The move of the public part (giantswarm/agent-manager#531, move_agent):
// agentlab-b's admin moves a private agent of agentlab-b to its public
// namespace and back. Its dry run names the admin's own Session of the
// agent and counts bob's (or states that they go too); alice, no member of
// agentlab-b, starts a Session on the agent while it is public, and not once
// it is back, with public: true or without. bob, an editor of agentlab-b, is
// refused the move by the API server, with nothing deleted.
const (
	// OrganizationPublicMoveFloor is the first agent-manager with move_agent;
	// the move's checks are a skip below it.
	OrganizationPublicMoveFloor = "4.2.0-rc.9"
	// organizationsPublicMoveAgent is the private agent of agentlab-b that
	// the admin moves.
	organizationsPublicMoveAgent = "agentlab-organizations-moved"
	// moveTo is move_agent's argument of the target, moveToPublic and
	// moveToPrivate its values.
	moveTo        = "to"
	moveToPublic  = "public"
	moveToPrivate = "private"
	// organizationsMoveGone bounds the wait for a moved agent's source to go.
	organizationsMoveGone = 3 * time.Minute
	// moveAgentTool is agent-manager's move_agent as muster lists it.
	moveAgentTool = agentManagerToolPrefix + "move_agent"
)

// moveEnd and moveSessions are the parts of move_agent's answer the part
// reads (agent-manager internal/agents/move.go, MoveResult).
type moveEnd struct {
	Namespace string `json:"namespace"`
	Public    bool   `json:"public"`
}

type moveSessions struct {
	Yours []struct {
		ID string `json:"id"`
	} `json:"yours"`
	Others *struct {
		Running int `json:"running"`
		Stopped int `json:"stopped"`
	} `json:"others"`
	OthersUnavailable string `json:"othersUnavailable"`
}

// moveAnswer is move_agent's answer.
type moveAnswer struct {
	Name     string       `json:"name"`
	From     moveEnd      `json:"from"`
	To       moveEnd      `json:"to"`
	Moved    bool         `json:"moved"`
	Sessions moveSessions `json:"sessions"`
}

// moveSkip is why the move's checks do not run, "" when they do: muster
// lists no move_agent of agent-manager (listed false). agent-manager's image
// only shapes the wording: a release before OrganizationPublicMoveFloor is
// named as such, a later release as one that should list the tool, and a
// tag that cannot tell (a digest, a local or dev build) as a build whose
// catalogue lacks it.
func moveSkip(image string, listed bool) string {
	if listed {
		return ""
	}
	fix := fmt.Sprintf("the move needs agent-manager %s or later (giantswarm/agent-manager#531); admit it with the platform.valuesFiles overlay of %s (gitops.prereleases), then `agentlab platform`",
		OrganizationPublicMoveFloor, organizationKindDocs)
	switch v, ok := imageRelease(image); {
	case ok && v.LessThan(semver.MustParse(OrganizationPublicMoveFloor)):
		return fmt.Sprintf("agent-manager %s has no move_agent: %s", image, fix)
	case ok:
		return fmt.Sprintf("agent-manager %s is a release from %s, which should list move_agent (giantswarm/agent-manager#531), but muster lists no %s to agentlab-b's admin: the release lost the tool, or muster's catalogue lacks it",
			image, OrganizationPublicMoveFloor, moveAgentTool)
	}
	return fmt.Sprintf("muster lists no %s to agentlab-b's admin, and agent-manager's image %s does not tell its release: %s", moveAgentTool, image, fix)
}

// moveToolListed reads whether move_agent is among the names muster lists
// of agent-manager's tools. A listing without any of agent-manager's tools
// is an error: muster has not connected agent-manager, so it cannot tell
// whether agent-manager's build has the tool.
func moveToolListed(names []string) (bool, error) {
	if !slices.ContainsFunc(names, func(name string) bool { return strings.HasPrefix(name, agentManagerToolPrefix) }) {
		return false, fmt.Errorf("muster lists none of agent-manager's tools (%s*) to agentlab-b's admin: it has not connected agent-manager, so whether agent-manager has %s cannot be told", agentManagerToolPrefix, moveAgentTool)
	}
	return slices.Contains(names, moveAgentTool), nil
}

// moveProblem words what is wrong with a move's answer, "" when nothing is:
// the agent, from the namespace to the other with its public mark, and moved
// unless it was a dry run.
func moveProblem(a moveAnswer, name, from, to string, toPublic, dryRun bool) string {
	var problems []string
	if a.Name != name {
		problems = append(problems, fmt.Sprintf("names agent %q, want %s", a.Name, name))
	}
	if a.From != (moveEnd{Namespace: from, Public: !toPublic}) || a.To != (moveEnd{Namespace: to, Public: toPublic}) {
		problems = append(problems, fmt.Sprintf("moves from %+v to %+v, want from %s (public %v) to %s (public %v)", a.From, a.To, from, !toPublic, to, toPublic))
	}
	if a.Moved == dryRun {
		problems = append(problems, fmt.Sprintf("answers moved %v on a dry run %v", a.Moved, dryRun))
	}
	return strings.Join(problems, "; ")
}

// moveSessionsProblem words what is wrong with what a move's dry run says of
// the agent's Sessions, "" when nothing is: the caller's own Session yours
// among theirs, and every other person's counted, at least one, or stated
// to go without a count.
func moveSessionsProblem(s moveSessions, yours string) string {
	var problems []string
	found := false
	for _, y := range s.Yours {
		found = found || y.ID == yours
	}
	if !found {
		problems = append(problems, fmt.Sprintf("its own Sessions %+v do not name %s", s.Yours, yours))
	}
	switch {
	case s.Others != nil && s.Others.Running+s.Others.Stopped == 0:
		problems = append(problems, "counts no Session of another person, who holds one")
	case s.Others == nil && strings.TrimSpace(s.OthersUnavailable) == "":
		problems = append(problems, "neither counts other people's Sessions nor states that they go")
	}
	return strings.Join(problems, "; ")
}

// othersLine words what a move's dry run says of other people's Sessions.
func othersLine(s moveSessions) string {
	if s.Others != nil {
		return fmt.Sprintf("counts %d running and %d stopped Session(s) of others", s.Others.Running, s.Others.Stopped)
	}
	return fmt.Sprintf("states that others' Sessions go (%s)", excerpt(s.OthersUnavailable, 120))
}

// moveChecks are the move's verdicts, in the order they run; each is a skip
// where muster lists no move_agent of agent-manager to agentlab-b's admin,
// whatever agent-manager's image tag says, and fails where muster's
// catalogue or agent-manager's image cannot be read.
func (pub *organizationsPublic) moveChecks() []organizationCheck {
	skip, err := pub.moveToolSkip()
	checks := []organizationCheck{
		{surface: surfaceAgentManager, run: pub.moveToPublic,
			boundary: "an organization's admin moves its private agent to the public namespace with move_agent (to: public), whose dry run names the admin's own Session and other people's (a count, or the statement that they go); a person who is no member then starts a Session on it with organization and public: true"},
		{surface: surfaceAgentManager, run: pub.moveToPrivate,
			boundary: "once the admin moves the agent back (to: private), the person cannot start a Session on it: their start with public: true is refused, with whatever code, and they hold no live Session of it; without public they are refused as for an organization that does not exist"},
		{surface: surfaceAgentManager, run: pub.moveRefusedToEditor,
			boundary: "an editor of the organization is refused the move by the API server (forbidden, at whatever step), and nothing is written or deleted: the agent's HelmRelease is the same object, and the public namespace holds none"},
	}
	for i := range checks {
		checks[i].skip = skip
		if err != nil {
			checks[i].run = func() (string, error) { return "", err }
		}
	}
	return checks
}

// moveToolSkip asks muster, as agentlab-b's admin, for agent-manager's tools
// (filter_tools with the pattern x_agent-manager_*, a page that holds them
// all) and whether move_agent is among them; only when it is not, it reads
// agent-manager's image for the skip's wording (moveSkip).
func (pub *organizationsPublic) moveToolSkip() (string, error) {
	s, err := openMusterSession(pub.p.cfg, pub.p.adminToken, organizationsPublicClient+"-move")
	if err != nil {
		return "", err
	}
	tools, err := s.filterTools(map[string]any{"pattern": agentManagerToolPrefix + "*"})
	if err != nil {
		return "", fmt.Errorf("muster's listing of agent-manager's tools, asked for %s: %w", moveAgentTool, err)
	}
	listed, err := moveToolListed(tools.names())
	if err != nil {
		return "", err
	}
	image := ""
	if !listed {
		if image, err = agentManagerImage(); err != nil {
			return "", fmt.Errorf("muster lists no %s, and agent-manager's image cannot be read: %w", moveAgentTool, err)
		}
	}
	return moveSkip(image, listed), nil
}

// agentManagerImage is agent-manager's Deployment's image.
func agentManagerImage() (string, error) {
	k, err := labKube()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	d, err := k.clientset.AppsV1().Deployments(platformNamespace).Get(ctx, agentManagerMCPServer, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	return componentAccessOf(d).image, nil
}

// callMove calls move_agent of agentlab-b's moved agent as the person.
func (pub *organizationsPublic) callMove(token, to string, dryRun bool) (*toolEnvelope, error) {
	s, err := openMusterSession(pub.p.cfg, token, organizationsPublicClient+"-move")
	if err != nil {
		return nil, err
	}
	args := map[string]any{organizationArg: pub.p.names[1], nameKey: organizationsPublicMoveAgent, moveTo: to, modeArg: modeApply}
	if dryRun {
		args[dryRunArg] = true
	}
	return s.callToolEnvelope(moveAgentTool, args)
}

// move calls move_agent as the person and reads its answer, which must be
// the move from one namespace of agentlab-b to the other.
func (pub *organizationsPublic) move(token, to string, dryRun bool) (moveAnswer, error) {
	_, _, _, nsB, _, publicB := pub.names()
	from, target := nsB, publicB
	if to == moveToPrivate {
		from, target = publicB, nsB
	}
	var a moveAnswer
	env, err := pub.callMove(token, to, dryRun)
	if err != nil {
		return a, err
	}
	if env.IsError {
		return a, fmt.Errorf("move_agent %s to %s (dry run %v) was refused: %s", organizationsPublicMoveAgent, to, dryRun, excerpt(envelopeText(env), 400))
	}
	if err := json.Unmarshal([]byte(envelopeText(env)), &a); err != nil {
		return a, fmt.Errorf("move_agent's answer: %w: %s", err, excerpt(envelopeText(env), 300))
	}
	if problem := moveProblem(a, organizationsPublicMoveAgent, from, target, to == moveToPublic, dryRun); problem != "" {
		return a, fmt.Errorf("move_agent %s to %s (dry run %v) %s", organizationsPublicMoveAgent, to, dryRun, problem)
	}
	return a, nil
}

// startAs starts a Session of agentlab-b's agent through agent-manager's
// start_session as the person, with public: true or without, and returns
// the envelope.
func (pub *organizationsPublic) startAs(token, name string, public bool) (*toolEnvelope, error) {
	s, err := openMusterSession(pub.p.cfg, token, organizationsPublicClient+"-move")
	if err != nil {
		return nil, err
	}
	args := map[string]any{organizationArg: pub.p.names[1], nameKey: name, startSessionRequestIDArg: uuid.NewString()}
	if public {
		args[publicArg] = true
	}
	return s.callToolEnvelope(agentManagerToolPrefix+"start_session", args)
}

// startedSession reads a started Session's id, failing on a refusal.
func startedSession(who string, env *toolEnvelope) (string, error) {
	if env.IsError {
		return "", fmt.Errorf("%s's start_session was refused: %s", who, excerpt(envelopeText(env), 400))
	}
	var started publicStarted
	if err := json.Unmarshal([]byte(envelopeText(env)), &started); err != nil || started.Session.ID == "" {
		return "", fmt.Errorf("%s's start_session answered no session: %s", who, excerpt(envelopeText(env), 400))
	}
	return started.Session.ID, nil
}

// waitAgentGone waits until the agent's HelmRelease and Agent are gone from
// the namespace, bounded.
func waitAgentGone(ns, name string) error {
	var left string
	gone := waitFor(int(organizationsMoveGone/pollInterval), pollInterval, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
		defer cancel()
		for _, resource := range []string{fluxHelmReleaseResource, agentResource} {
			gvr, err := gvrFor(resource)
			if err != nil {
				left = err.Error()
				return false
			}
			if exists, err := objectExists(ctx, gvr, ns, name); err != nil || exists {
				left = fmt.Sprintf("%s %s/%s (%v)", resource, ns, name, err)
				return false
			}
		}
		return true
	})
	if !gone {
		return fmt.Errorf("the moved agent's source is still there after %s: %s", organizationsMoveGone, left)
	}
	return nil
}

// moveToPublic: the admin creates the private agent in agentlab-b, the admin
// and bob each start a Session on it; the move's dry run names the admin's
// and counts bob's or states that they go; the move writes the agent in the
// public namespace and deletes its source; alice starts a Session on it with
// public: true.
func (pub *organizationsPublic) moveToPublic() (string, error) {
	p := pub.p
	_, b, _, nsB, _, publicB := pub.names()
	alice, bob := p.members[0], p.members[1]
	step("%s, an admin of %s, creates its private agent %s/%s; %s and %s, its editor, each start a Session on it", p.admin.Email, b, nsB, organizationsPublicMoveAgent, p.admin.Email, bob.Email)
	s, err := openMusterSession(p.cfg, p.adminToken, organizationsPublicClient+"-move")
	if err != nil {
		return "", err
	}
	env, err := s.callToolEnvelope(agentManagerToolPrefix+"create_agent", map[string]any{
		organizationArg: b, nameKey: organizationsPublicMoveAgent, modelConfigKey: organizationModel,
		toolsetKey: []string{presetNone}, modeArg: modeApply,
	})
	if err != nil {
		return "", err
	}
	if env.IsError {
		return "", fmt.Errorf("%s's create_agent %s in %s was refused: %s", p.admin.Email, organizationsPublicMoveAgent, b, excerpt(envelopeText(env), 400))
	}
	if _, err := waitOrganizationAgentReady(nsB, organizationsPublicMoveAgent, organizationsTestReadyTimeout); err != nil {
		return "", err
	}
	adminEnv, err := pub.startAs(p.adminToken, organizationsPublicMoveAgent, false)
	if err != nil {
		return "", err
	}
	adminSession, err := startedSession(p.admin.Email, adminEnv)
	if err != nil {
		return "", err
	}
	bobEnv, err := pub.startAs(p.tokens[1], organizationsPublicMoveAgent, false)
	if err != nil {
		return "", err
	}
	if _, err := startedSession(bob.Email, bobEnv); err != nil {
		return "", err
	}
	dry, err := pub.move(p.adminToken, moveToPublic, true)
	if err != nil {
		return "", err
	}
	if problem := moveSessionsProblem(dry.Sessions, adminSession); problem != "" {
		return "", fmt.Errorf("move_agent's dry run, after %s and %s each started a Session: %s", p.admin.Email, bob.Email, problem)
	}
	if _, err := pub.move(p.adminToken, moveToPublic, false); err != nil {
		return "", err
	}
	if err := waitAgentGone(nsB, organizationsPublicMoveAgent); err != nil {
		return "", err
	}
	if _, err := waitOrganizationAgentReady(publicB, organizationsPublicMoveAgent, organizationsTestReadyTimeout); err != nil {
		return "", err
	}
	started, err := pub.startAs(p.tokens[0], organizationsPublicMoveAgent, true)
	if err != nil {
		return "", err
	}
	id, err := startedSession(alice.Email, started)
	if err != nil {
		return "", err
	}
	p.sessions[0] = append(p.sessions[0], id)
	ctx, cancel := context.WithTimeout(context.Background(), kagentTurnTimeout)
	defer cancel()
	session, err := p.apis[0].getSession(ctx, id)
	if err != nil {
		return "", err
	}
	if session, err = p.apis[0].awaitSessionReady(ctx, session); err != nil {
		return "", err
	}
	if got := session.GetAgent().GetRef(); got.GetNamespace() != publicB || got.GetName() != organizationsPublicMoveAgent || session.GetCreator() != alice.Email {
		return "", fmt.Errorf("the Session %s runs %s/%s for %q, want %s/%s for %s", id, got.GetNamespace(), got.GetName(), session.GetCreator(), publicB, organizationsPublicMoveAgent, alice.Email)
	}
	return fmt.Sprintf("the dry run names %s's Session %s and %s; the move wrote %s/%s and deleted %s/%s; %s started Session %s on it with public: true, %s",
		p.admin.Email, adminSession, othersLine(dry.Sessions), publicB, organizationsPublicMoveAgent, nsB, organizationsPublicMoveAgent, alice.Email, id, sessionState(session)), nil
}

// moveToPrivate: the admin moves the agent back; alice then cannot start a
// Session on it (the plan's criterion, decision (c) on
// giantswarm/agentlab#1399): once its Agent is gone from the public
// namespace, her start with public: true is refused, with whatever code, and
// she holds no live Session of it, read as she lists her own. kagent still
// knows a deleted Agent for a while and refuses it with conflict ("Agent does
// not have a ready prepared revision", for at least two minutes in the live
// runs) where agent-manager would say not_found; the verdict names the code it
// saw. Without public her start reads as for an organization that does not
// exist.
func (pub *organizationsPublic) moveToPrivate() (string, error) {
	p := pub.p
	_, b, _, nsB, _, publicB := pub.names()
	alice := p.members[0]
	if _, err := pub.move(p.adminToken, moveToPrivate, false); err != nil {
		return "", err
	}
	if err := waitAgentGone(publicB, organizationsPublicMoveAgent); err != nil {
		return "", err
	}
	gvr, err := gvrFor(fluxHelmReleaseResource)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	if back, err := objectExists(ctx, gvr, nsB, organizationsPublicMoveAgent); err != nil || !back {
		return "", fmt.Errorf("HelmRelease %s/%s after the move back: exists %v (%v)", nsB, organizationsPublicMoveAgent, back, err)
	}
	env, err := pub.startAs(p.tokens[0], organizationsPublicMoveAgent, true)
	if err != nil {
		return "", err
	}
	if !env.IsError {
		if id, err := startedSession(alice.Email, env); err == nil {
			p.sessions[0] = append(p.sessions[0], id)
		}
	}
	refusal, err := moveBackRefusal(env)
	if err != nil {
		return "", fmt.Errorf("%s's start_session of %s with public: true after the move back: %w", alice.Email, organizationsPublicMoveAgent, err)
	}
	if err := pub.noLiveSessionOf(publicB, organizationsPublicMoveAgent); err != nil {
		return "", fmt.Errorf("%s's start_session of %s with public: true after the move back is %s, but %w", alice.Email, organizationsPublicMoveAgent, refusal, err)
	}
	s, err := openMusterSession(p.cfg, p.tokens[0], organizationsPublicClient+"-move")
	if err != nil {
		return "", err
	}
	tool := agentManagerToolPrefix + "start_session"
	missing, err := answeredAsMissing(s, tool, tool, map[string]any{organizationArg: b, nameKey: organizationsPublicMoveAgent},
		map[string]any{organizationArg: organizationsTestMissing, nameKey: organizationsPublicMoveAgent}, b, organizationsTestMissing)
	if err != nil {
		return "", fmt.Errorf("%s's %w", alice.Email, err)
	}
	if !strings.Contains(missing, codeNotFound+": ") {
		return "", fmt.Errorf("%s's start_session of %s without public was refused with %q, not agent-manager's %s", alice.Email, b, missing, codeNotFound)
	}
	return fmt.Sprintf("the move back wrote %s/%s and deleted %s/%s; %s's start with public: true is %s, and she holds no live Session of %s/%s; without public it reads as for an organization that does not exist (%s)",
		nsB, organizationsPublicMoveAgent, publicB, organizationsPublicMoveAgent, alice.Email, refusal, publicB, organizationsPublicMoveAgent, missing), nil
}

// moveBackRefusal judges alice's start with public: true after the move
// back: one that started a Session fails; any refusal passes, worded with its
// code and message, and a refusal other than agent-manager's not_found is
// named as kagent's stale answer for an Agent it still knows after its
// deletion.
func moveBackRefusal(env *toolEnvelope) (string, error) {
	text := envelopeText(env)
	switch {
	case !env.IsError:
		return "", fmt.Errorf("it started a Session: %s", excerpt(text, 200))
	case strings.Contains(text, codeNotFound+": "):
		return fmt.Sprintf("refused (%s)", excerpt(text, 200)), nil
	}
	return fmt.Sprintf("refused (%s), which is kagent's stale answer for a deleted Agent it still knows, not agent-manager's %s", excerpt(text, 200), codeNotFound), nil
}

// noLiveSessionOf waits until alice holds no live Session of the agent ns/name,
// as she lists her own Sessions: kagent deletes the Sessions of a deleted
// Agent, so the one she started while the agent was public goes too, after
// a while. Bounded by organizationsMoveGone.
func (pub *organizationsPublic) noLiveSessionOf(ns, name string) error {
	var live []string
	var readErr error
	gone := waitFor(int(organizationsMoveGone/pollInterval), pollInterval, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
		defer cancel()
		sessions, err := pub.p.apis[0].listSessions(ctx)
		if err != nil {
			readErr = err
			return false
		}
		readErr = nil
		live = liveSessionsOf(sessions, ns, name)
		return len(live) == 0
	})
	switch {
	case readErr != nil:
		return fmt.Errorf("her Sessions cannot be listed: %w", readErr)
	case !gone:
		return fmt.Errorf("she still holds the live Session(s) %s of %s/%s after %s", strings.Join(live, ", "), ns, name, organizationsMoveGone)
	}
	return nil
}

// liveSessionsOf are the Sessions of the agent ns/name that are not
// DELETED, as id (state).
func liveSessionsOf(sessions []*apiv1.Session, ns, name string) []string {
	var live []string
	for _, s := range sessions {
		if s.GetAgent().GetRef().GetNamespace() != ns || s.GetAgent().GetRef().GetName() != name || s.GetState() == apiv1.RuntimeState_RUNTIME_STATE_DELETED {
			continue
		}
		live = append(live, s.GetId()+" ("+sessionState(s)+")")
	}
	return live
}

// moveRefusedToEditor: bob, an editor of agentlab-b, moves its private agent
// to the public namespace: the API server refuses him (forbidden, at whatever
// step: agent-manager's read of the target as him, or its dry run), so
// agent-manager writes and deletes nothing. The after-state is read right
// after the call, before anything else, whatever the answer was: the agent's
// HelmRelease is the same object, not being deleted, and the public
// namespace holds none of it. The part's cleanup runs only after these reads.
func (pub *organizationsPublic) moveRefusedToEditor() (string, error) {
	p := pub.p
	_, b, _, nsB, _, publicB := pub.names()
	bob := p.members[1]
	gvr, err := gvrFor(fluxHelmReleaseResource)
	if err != nil {
		return "", err
	}
	read := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), kubeReadTimeout)
	}
	ctx, cancel := read()
	before, err := getObject(ctx, gvr, nsB, organizationsPublicMoveAgent)
	cancel()
	if err != nil {
		return "", fmt.Errorf("HelmRelease %s/%s before %s's move: %w", nsB, organizationsPublicMoveAgent, bob.Email, err)
	}
	env, err := pub.callMove(p.tokens[1], moveToPublic, false)
	if err != nil {
		return "", err
	}
	// The after-state, on a context of its own: the call may outlast a read's
	// timeout.
	ctx, cancel = read()
	defer cancel()
	after, afterErr := getObject(ctx, gvr, nsB, organizationsPublicMoveAgent)
	public, publicErr := objectExists(ctx, gvr, publicB, organizationsPublicMoveAgent)
	state := editorMoveStateProblem(before.GetUID(), after, afterErr, public, publicErr)
	refusal, err := editorMoveRefusal(env, bob)
	switch {
	case err != nil:
		return "", fmt.Errorf("%s's move_agent %s of %s to public: %w; after it: %s", bob.Email, organizationsPublicMoveAgent, b, err, firstNonEmpty(state, "nothing changed"))
	case state != "":
		return "", fmt.Errorf("%s's move_agent %s of %s to public is refused (%s), but %s", bob.Email, organizationsPublicMoveAgent, b, excerpt(refusal, 200), state)
	}
	return fmt.Sprintf("%s's move_agent of %s/%s to public is refused by the API server (%s); its HelmRelease is the same object (uid %s), not being deleted, and %s holds none (the admin's dry run of the same move was admitted)",
		bob.Email, nsB, organizationsPublicMoveAgent, excerpt(refusal, 240), before.GetUID(), publicB), nil
}

// editorMoveRefusal judges the editor's move: refused with agent-manager's
// forbidden, carrying the API server's own refusal of that person by name
// (`is forbidden: User "oidc:<email>"`), at whatever step; it returns the
// refusal's text.
func editorMoveRefusal(env *toolEnvelope, editor *config.User) (string, error) {
	return refusedAs(env, codeForbidden, `is forbidden: User "`+apiserverUserPrefix+editor.Email+`"`)
}

// editorMoveStateProblem words what a refused move changed, "" when nothing
// did: the private HelmRelease read again (after, or the read's error) must
// be the object of uid, not being deleted, and the public namespace must hold
// none of it.
func editorMoveStateProblem(uid types.UID, after *unstructured.Unstructured, afterErr error, public bool, publicErr error) string {
	var problems []string
	switch {
	case afterErr != nil:
		problems = append(problems, fmt.Sprintf("the private HelmRelease cannot be read (%v)", afterErr))
	case after.GetUID() != uid:
		problems = append(problems, fmt.Sprintf("the private HelmRelease is another object (uid %s, was %s)", after.GetUID(), uid))
	case after.GetDeletionTimestamp() != nil:
		problems = append(problems, "the private HelmRelease is being deleted")
	}
	switch {
	case publicErr != nil:
		problems = append(problems, fmt.Sprintf("the public namespace cannot be read (%v)", publicErr))
	case public:
		problems = append(problems, "the public namespace holds the agent's HelmRelease")
	}
	return strings.Join(problems, "; ")
}
