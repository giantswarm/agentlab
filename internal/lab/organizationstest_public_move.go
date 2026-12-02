package lab

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1alpha1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1alpha1"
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
	// nothingWrittenWords end agent-manager's refusal of a move the API
	// server's dry run refused.
	nothingWrittenWords = "nothing was written"
	// organizationsMoveGone bounds the wait for a moved agent's source to go.
	organizationsMoveGone = 3 * time.Minute
	// organizationsMoveNotFound bounds, after the move back, the starts with
	// public: true until one is not_found.
	organizationsMoveNotFound = 2 * time.Minute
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

// moveSkip is why the move's checks do not run on agent-manager's image, ""
// when they do: a release before OrganizationPublicMoveFloor. A tag that
// cannot tell (a local or dev build) runs them.
func moveSkip(image string) string {
	if !releaseBefore(image, semver.MustParse(OrganizationPublicMoveFloor)) {
		return ""
	}
	return fmt.Sprintf("agent-manager %s has no move_agent: the move needs agent-manager %s or later (giantswarm/agent-manager#531); admit it with the platform.valuesFiles overlay of %s (gitops.prereleases), then `agentlab platform`",
		image, OrganizationPublicMoveFloor, organizationKindDocs)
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
// on an agent-manager without move_agent.
func (pub *organizationsPublic) moveChecks() []organizationCheck {
	var skip string
	if image, err := agentManagerImage(); err != nil {
		skip = fmt.Sprintf("agent-manager's image cannot be read (%v)", err)
	} else {
		skip = moveSkip(image)
	}
	return []organizationCheck{
		{surface: surfaceAgentManager, skip: skip, run: pub.moveToPublic,
			boundary: "an organization's admin moves its private agent to the public namespace with move_agent (to: public), whose dry run names the admin's own Session and other people's (a count, or the statement that they go); a person who is no member then starts a Session on it with organization and public: true"},
		{surface: surfaceAgentManager, skip: skip, run: pub.moveToPrivate,
			boundary: "once the admin moves the agent back (to: private), the person cannot start a Session on it: their start with public: true starts none and ends as not_found within " + organizationsMoveNotFound.String() + ", they hold no live Session of it, and without public they are refused as for an organization that does not exist"},
		{surface: surfaceAgentManager, skip: skip, run: pub.moveRefusedToEditor,
			boundary: "an editor of the organization is refused the move by the API server, and nothing is written or deleted"},
	}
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
	return s.callToolEnvelope(agentManagerToolPrefix+"move_agent", args)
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
	if got := session.GetAgent(); got.GetNamespace() != publicB || got.GetName() != organizationsPublicMoveAgent || session.GetCreator() != alice.Email {
		return "", fmt.Errorf("the Session %s runs %s/%s for %q, want %s/%s for %s", id, got.GetNamespace(), got.GetName(), session.GetCreator(), publicB, organizationsPublicMoveAgent, alice.Email)
	}
	return fmt.Sprintf("the dry run names %s's Session %s and %s; the move wrote %s/%s and deleted %s/%s; %s started Session %s on it with public: true, %s",
		p.admin.Email, adminSession, othersLine(dry.Sessions), publicB, organizationsPublicMoveAgent, nsB, organizationsPublicMoveAgent, alice.Email, id, sessionState(session)), nil
}

// moveToPrivate: the admin moves the agent back; alice then cannot start a
// Session on it (the plan's criterion): her start with public: true is
// refused, with whatever code (kagent may still know the agent and answer
// conflict), and afterwards she holds no live Session of it, read as she
// lists her own; without public her start reads as for an organization that
// does not exist.
func (pub *organizationsPublic) moveToPrivate() (string, error) {
	p := pub.p
	_, b, _, nsB, _, publicB := pub.names()
	alice := p.members[0]
	if _, err := pub.move(p.adminToken, moveToPrivate, false); err != nil {
		return "", err
	}
	movedBack := time.Now()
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
	// alice's start with public: true, again until it is not_found: kagent may
	// still know the agent for a moment after its objects went, and refuses
	// it otherwise meanwhile (the window); no attempt may start a Session.
	var attempts []startAttempt
	var notFound bool
	var window string
	var judgeErr, callErr error
	waitFor(int(organizationsMoveNotFound/pollInterval), pollInterval, func() bool {
		env, err := pub.startAs(p.tokens[0], organizationsPublicMoveAgent, true)
		if err != nil {
			callErr = err
			return false
		}
		callErr = nil
		a := startAttempt{refused: env.IsError, text: envelopeText(env), at: time.Since(movedBack)}
		if !a.refused {
			if id, err := startedSession(alice.Email, env); err == nil {
				p.sessions[0] = append(p.sessions[0], id)
			}
		}
		attempts = append(attempts, a)
		notFound, window, judgeErr = judgeMoveBackStarts(attempts)
		return notFound || judgeErr != nil
	})
	switch {
	case judgeErr != nil:
		return "", fmt.Errorf("%s's start_session of %s with public: true: %w", alice.Email, organizationsPublicMoveAgent, judgeErr)
	case len(attempts) == 0 && callErr != nil:
		return "", callErr
	case !notFound:
		last := "no answer"
		if len(attempts) > 0 {
			last = attempts[len(attempts)-1].text
		}
		return "", fmt.Errorf("%s's start_session of %s with public: true is not not_found %s after the move back; the last answer: %q (%s)", alice.Email, organizationsPublicMoveAgent, organizationsMoveNotFound, excerpt(last, 300), firstNonEmpty(window, "no other refusal"))
	}
	refusal := attempts[len(attempts)-1].text
	if window != "" {
		note("the window after the move back: %s", window)
	}
	if err := pub.noLiveSessionOf(publicB, organizationsPublicMoveAgent); err != nil {
		return "", fmt.Errorf("%s's start_session of %s with public: true after the move back is refused (%s), but %w", alice.Email, organizationsPublicMoveAgent, excerpt(refusal, 200), err)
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
	return fmt.Sprintf("the move back wrote %s/%s and deleted %s/%s; %s's start with public: true is refused (%s) after %s, %s; she holds no live Session of %s/%s; without public it reads as for an organization that does not exist (%s)",
		nsB, organizationsPublicMoveAgent, publicB, organizationsPublicMoveAgent, alice.Email, excerpt(refusal, 200), attempts[len(attempts)-1].at.Round(time.Second),
		firstNonEmpty(window, "no other refusal before it"), publicB, organizationsPublicMoveAgent, missing), nil
}

// startAttempt is one of alice's starts with public: true after the move
// back: refused or not, its answer, and when after the move back.
type startAttempt struct {
	refused bool
	text    string
	at      time.Duration
}

// judgeMoveBackStarts reads alice's starts after the move back, in order: one
// that started a Session fails at once; the first not_found ends them
// (notFound); the other refusals before it are the window, worded with their
// count, how long after the move back they came and the first answer.
func judgeMoveBackStarts(attempts []startAttempt) (notFound bool, window string, err error) {
	var others []startAttempt
	for _, a := range attempts {
		switch {
		case !a.refused:
			return false, "", fmt.Errorf("the start %s after the move back started a Session: %s", a.at.Round(time.Second), excerpt(a.text, 200))
		case strings.Contains(a.text, codeNotFound+": "):
			return true, refusalWindow(others), nil
		}
		others = append(others, a)
	}
	return false, refusalWindow(others), nil
}

// refusalWindow words the refusals before not_found: how many, until when
// after the move back, and the first answer; "" for none.
func refusalWindow(others []startAttempt) string {
	if len(others) == 0 {
		return ""
	}
	return fmt.Sprintf("%d start(s) until %s after the move back were refused otherwise, starting no Session, first with %q",
		len(others), others[len(others)-1].at.Round(time.Second), excerpt(others[0].text, 160))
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
func liveSessionsOf(sessions []*apiv1alpha1.Session, ns, name string) []string {
	var live []string
	for _, s := range sessions {
		if s.GetAgent().GetNamespace() != ns || s.GetAgent().GetName() != name || s.GetState() == apiv1alpha1.RuntimeState_RUNTIME_STATE_DELETED {
			continue
		}
		live = append(live, s.GetId()+" ("+sessionState(s)+")")
	}
	return live
}

// moveRefusedToEditor: bob, an editor of agentlab-b, moves its private agent
// to the public namespace: the API server's dry run refuses it, so
// agent-manager writes and deletes nothing; the agent's HelmRelease is the
// same object afterwards, and the public namespace holds none.
func (pub *organizationsPublic) moveRefusedToEditor() (string, error) {
	p := pub.p
	_, b, _, nsB, _, publicB := pub.names()
	bob := p.members[1]
	gvr, err := gvrFor(fluxHelmReleaseResource)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	before, err := getObject(ctx, gvr, nsB, organizationsPublicMoveAgent)
	if err != nil {
		return "", fmt.Errorf("HelmRelease %s/%s before %s's move: %w", nsB, organizationsPublicMoveAgent, bob.Email, err)
	}
	env, err := pub.callMove(p.tokens[1], moveToPublic, false)
	if err != nil {
		return "", err
	}
	refusal, err := refusedAs(env, codeForbidden, nothingWrittenWords)
	if err != nil {
		return "", fmt.Errorf("%s's move_agent %s of %s to public: %w", bob.Email, organizationsPublicMoveAgent, b, err)
	}
	after, err := getObject(ctx, gvr, nsB, organizationsPublicMoveAgent)
	if err != nil {
		return "", fmt.Errorf("HelmRelease %s/%s after %s's refused move: %w", nsB, organizationsPublicMoveAgent, bob.Email, err)
	}
	if after.GetUID() != before.GetUID() || after.GetDeletionTimestamp() != nil {
		return "", fmt.Errorf("HelmRelease %s/%s was replaced or is being deleted after %s's refused move", nsB, organizationsPublicMoveAgent, bob.Email)
	}
	if exists, err := objectExists(ctx, gvr, publicB, organizationsPublicMoveAgent); err != nil || exists {
		return "", fmt.Errorf("HelmRelease %s/%s after %s's refused move: exists %v (%v)", publicB, organizationsPublicMoveAgent, bob.Email, exists, err)
	}
	return fmt.Sprintf("%s's move_agent of %s/%s to public is refused (%s); its HelmRelease is the same object (uid %s), and %s holds none (the admin's dry run of the same move was admitted)",
		bob.Email, nsB, organizationsPublicMoveAgent, excerpt(refusal, 200), before.GetUID(), publicB), nil
}
