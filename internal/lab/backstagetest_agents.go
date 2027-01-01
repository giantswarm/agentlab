package lab

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/agentlab/internal/config"
)

// The Agent Platform half of `agentlab backstage-test`: the Dev Portal's
// create and chat paths on kagent API v2, driven headlessly the way a person
// drives them, per user — the wizard's Deploy through agent-manager over
// muster as the person (backstagetest_create.go), the agents list through
// the Kubernetes proxy (backstagetest_roster.go), the Sessions pages through
// the agent-platform backend (backstagetest_chat.go), the detail page's
// edit, skills update and delete (backstagetest_edit.go). Everything the
// proof creates — two agents, their sessions — is removed on every path.

// backstageTestHITLAgent is the second agent the proof brings along: the
// same shape written by the lab directly, with its muster binding requiring
// approval, so the session page's confirmation and Stop paths have a tool
// call that pauses. It is also the second release of the chart E7 keeps the
// shared source for.
const backstageTestHITLAgent = backstageTestAgent + "-hitl"

// proveAgentPlatform is the whole Agent Platform proof over the signed-in
// sessions: with managed models the Models page's read and write
// (backstagetest_models.go), the create path as the first platform-admin
// (the wizard needs one), the roster as every user, the chat as the admin
// with every other user as the boundary, HITL and Stop on the fixture, the
// edit path, and both agents deleted through agent-manager. Every verdict line is printed
// at the end. With an existing agent the run writes and deletes no agent:
// proveExistingAgent replaces everything after the Models page.
func proveAgentPlatform(cfg *config.Config, sessions []*portalSession, existing *portalAgentRef) error {
	primary := adminSession(sessions)
	if primary == nil {
		fmt.Printf("agent platform pages skipped: the portal's create path runs as a %s user and none is among %s\n", platformAdminsGroup, sessionEmails(sessions))
		return nil
	}
	viewer := sessionInGroup(sessions, viewerGroup)
	if viewer == nil {
		note("no %s-group user among the sessions: the forbidden-write assertions are skipped", viewerGroup)
	}

	if existing == nil {
		// Leftovers of an aborted run first, and everything this run creates
		// on every exit path.
		cleanup := func() {
			for _, name := range []string{backstageTestAgent, backstageTestHITLAgent, backstageTestAgent + "-viewer"} {
				if !agentExists(name) {
					continue
				}
				note("cleanup: removing %s", name)
				if err := removeAgent(name); err != nil {
					note("cleanup: %v", err)
				}
			}
		}
		cleanup()
		defer cleanup()
	}

	var verdicts []string
	// The Models page first: it needs no agent, and its hop is the one the
	// create path takes next.
	if cfg.ModelManagerEnabled() {
		models, err := proveModelsPage(cfg, primary, viewer)
		verdicts = append(verdicts, models...)
		if err != nil {
			return err
		}
	}
	if existing != nil {
		proven, err := proveExistingAgent(sessions, primary, *existing)
		verdicts = append(verdicts, proven...)
		if err != nil {
			return err
		}
		printVerdicts(verdicts)
		return nil
	}
	spec, _, info, created, err := proveCreatePath(primary, viewer)
	verdicts = append(verdicts, created...)
	if err != nil {
		return err
	}

	rostered, err := proveRoster(sessions, rosterWantFor(spec))
	verdicts = append(verdicts, rostered...)
	if err != nil {
		return err
	}

	agent := portalAgentRef{Namespace: kagentNamespace, Name: spec.Name}
	chatted, err := proveChat(primary, otherSessions(sessions, primary), agent)
	verdicts = append(verdicts, chatted...)
	if err != nil {
		return err
	}

	hitlSpec := agentSpec{
		Name: backstageTestHITLAgent, ModelConfig: spec.ModelConfig, DisplayName: backstageTestDisplayName + " (hitl)", Toolset: spec.Toolset,
		Description:   "Throwaway agent of `agentlab backstage-test` whose muster binding requires approval; deleted by the same run.",
		SystemMessage: skillsTestSystemPrompt, RequireApproval: true,
	}
	writer := helmReleaseWriter{}
	step("The HITL fixture %s: %s, its muster binding requiring approval (%s.tools)", hitlSpec.Name, writer, extraAgentSpecKey)
	hitl, _, err := readyAgent(writer, hitlSpec, agentReadyTimeout)
	if err != nil {
		return err
	}
	if err := assertAgentRender(hitl.template, hitl.agent, hitlSpec, firstNonEmpty(info.Muster.URL, defaultMusterMCPURL)); err != nil {
		return err
	}
	if approval, err := templateRequiresApproval(hitlSpec.Name, hitlSpec.Name); err != nil {
		return err
	} else if !approval {
		return fmt.Errorf("AgentTemplate %s binds RemoteMCPServer %s without requireApproval: the chart did not merge %s.tools", hitlSpec.Name, hitlSpec.Name, extraAgentSpecKey)
	}
	note("Ready on Harness %s; the binding of RemoteMCPServer %s requires approval", kagentHarness, hitlSpec.Name)
	interrupted, err := proveHITLAndStop(primary, portalAgentRef{Namespace: kagentNamespace, Name: hitlSpec.Name})
	verdicts = append(verdicts, interrupted...)
	if err != nil {
		return err
	}

	edited, err := proveEditPath(primary, viewer, spec, hitlSpec.Name)
	verdicts = append(verdicts, edited...)
	if err != nil {
		return err
	}

	committed, err := proveCommitPath(cfg, primary, spec, info)
	verdicts = append(verdicts, committed...)
	if err != nil {
		return err
	}

	printVerdicts(verdicts)
	return nil
}

// proveExistingAgent is the Agent Platform proof against an agent the run did
// not write (--agent): the create path, the HITL fixture, the edits and every
// delete are skipped — they write or remove agents — and the agent is waited
// for with the shared readiness wait, listed on every user's roster, chatted
// with as the primary user (the sessions it starts are deleted, the agent is
// not), and found in place at the end.
func proveExistingAgent(sessions []*portalSession, primary *portalSession, agent portalAgentRef) ([]string, error) {
	step("The existing agent %s/%s (--agent): create, HITL fixture, edits and delete skipped; the shared readiness wait", agent.Namespace, agent.Name)
	readiness, err := waitAgentReady(agent.Name, backstageTestReadyTimeout)
	if err != nil {
		return nil, err
	}
	if !readiness.ready {
		return nil, readiness.failure(agent.Name, backstageTestReadyTimeout)
	}
	want := rosterWant{Name: agent.Name, Harness: kagentHarness}
	owner := "no HelmRelease"
	if readiness.release != nil {
		want.OwningRelease, owner = agent.Name, "HelmRelease "+agent.Name
	}
	note("Ready on Harness %s after %s (%s)", kagentHarness, readiness.elapsed.Round(time.Second), owner)
	verdicts := []string{fmt.Sprintf("PASS: the existing agent %s/%s is Ready on Harness %s (%s); this run creates and deletes no agent", agent.Namespace, agent.Name, kagentHarness, owner)}

	rostered, err := proveRoster(sessions, want)
	verdicts = append(verdicts, rostered...)
	if err != nil {
		return verdicts, err
	}
	chatted, err := proveChat(primary, otherSessions(sessions, primary), agent)
	verdicts = append(verdicts, chatted...)
	if err != nil {
		return verdicts, err
	}

	step("The existing agent %s/%s is left in place", agent.Namespace, agent.Name)
	if !agentExists(agent.Name) {
		return verdicts, fmt.Errorf("the existing agent %s/%s is gone after the run — backstage-test --agent must leave it in place", agent.Namespace, agent.Name)
	}
	return append(verdicts, fmt.Sprintf("PASS: %s/%s is still there after the run", agent.Namespace, agent.Name)), nil
}

// printVerdicts prints every verdict line at the end of the proof.
func printVerdicts(verdicts []string) {
	fmt.Println()
	for _, v := range verdicts {
		fmt.Println(v)
	}
}

// templateRequiresApproval reports whether the agent's template's binding of the
// named MCP server carries spec.tools[].mcp.requireApproval, read off the
// object as the apiserver holds it.
func templateRequiresApproval(template, server string) (bool, error) {
	t, err := readAgentTemplate(template)
	if err != nil {
		return false, err
	}
	return t.requiresApproval(server), nil
}

// sessionEmails lists the sessions' users.
func sessionEmails(sessions []*portalSession) string {
	emails := make([]string, 0, len(sessions))
	for _, ps := range sessions {
		emails = append(emails, ps.user.Email)
	}
	return strings.Join(emails, ", ")
}

// collectStrings walks a decoded JSON tree in document order and returns
// every string value stored under key.
func collectStrings(node any, key string) []string {
	var out []string
	var walk func(any)
	walk = func(n any) {
		switch v := n.(type) {
		case map[string]any:
			if s, ok := v[key].(string); ok {
				out = append(out, s)
			}
			for _, k := range mapKeys(v) {
				walk(v[k])
			}
		case []any:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(node)
	return out
}

// mapKeys is the sorted keys of a decoded JSON object.
func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// stringAt is m[key] when it is a string, "" otherwise.
func stringAt(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}
