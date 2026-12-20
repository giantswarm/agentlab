package lab

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/giantswarm/agentlab/internal/config"
)

const (
	approvalDecisionApprove = "approve"
	approvalDecisionDecline = "decline"
	approvalDigestKey       = "digest"
	approvalStatusDeclined  = "declined"
)

type approvalProof struct {
	configuration *config.Config
	portal        *portalSession
	other         *portalSession
	fixture       *fakeContainer
	agent         portalAgentRef
	sessions      []string
	tool          string
	followUp      bool
}

func ApprovalTest(configuration *config.Config, followUp bool) error {
	if !configuration.DedicatedPortalClientChart() {
		return fmt.Errorf("approval-test needs agent-platform 4.188.0-rc.2 or newer for the dedicated portal client")
	}
	admin := configuration.AdminUser()
	var other *config.User
	for _, candidate := range configuration.Users {
		if candidate.Email != admin.Email {
			other = configuration.FindUser(candidate.Email)
			break
		}
	}
	if other == nil {
		return fmt.Errorf("approval-test needs two distinct lab users")
	}
	if err := useClusterKubeconfig(configuration); err != nil {
		return err
	}
	p := &approvalProof{configuration: configuration, followUp: followUp}
	step("Signing in to the live portal as two distinct lab users")
	var err error
	if p.portal, err = backstageLogin(configuration, admin); err != nil {
		return err
	}
	if p.other, err = backstageLogin(configuration, other); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	name := "approval-test-" + fmt.Sprint(time.Now().Unix())
	step("Starting an isolated read-only MCP fixture with per-marker call counts")
	p.fixture, err = startFakeContainer(configuration, self, fakeContainerSpec{what: "the approval fixture", suffix: "approval-fixture", command: "approval-fixture", healthPath: "/healthz"})
	if err != nil {
		return err
	}
	defer p.fixture.close()
	service := "agentlab-approval-fixture"
	removeService, err := fakeServiceForPods(configuration, service, "the approval fixture", p.fixture.podIP, fakeContainerPort, fakeServicePort, "http://"+service+"."+platformNamespace+".svc/healthz")
	if err != nil {
		return err
	}
	defer removeService()
	manifest := fmt.Sprintf(`apiVersion: muster.giantswarm.io/v1alpha1
kind: MCPServer
metadata:
  name: %s
  namespace: %s
  labels:
    agentlab.giantswarm.io/fixture: approval
spec:
  type: streamable-http
  url: http://%s.%s.svc/mcp
  autoStart: true
  auth:
    type: none
  approval:
    rule: Ask
`, name, platformNamespace, service, platformNamespace)
	if _, err := applyManifests(context.Background(), []byte(manifest)); err != nil {
		return err
	}
	defer func() {
		gvr, err := gvrFor(musterMCPServerResource)
		if err == nil {
			if err := deleteObject(context.Background(), gvr, platformNamespace, name, fixtureDeleteWait); err != nil {
				note("cleanup connector: %v", err)
			}
		}
	}()
	if err := waitMCPServerReachable(name); err != nil {
		return err
	}
	p.tool = "x_" + name + "_read_marker"
	muster, err := openMusterSession(configuration, p.portal.dexIDToken, "approval-test")
	if err != nil {
		return err
	}
	model, err := agentManagerModelConfig(muster)
	if err != nil {
		return err
	}
	p.agent = portalAgentRef{Namespace: kagentNamespace, Name: name}
	step("Creating an agent through the portal's authenticated MCP proxy")
	_, err = (portalAgentManagerWriter{p.portal}).createAgent(agentSpec{Name: name, ModelConfig: model, Toolset: []string{"server:" + name}, Description: "Disposable MCP approval protocol fixture.", SystemMessage: "Call the exact tool the user requests through call_tool exactly once. Do not retry a refused tool call. Quote the result briefly. Never ask a question."})
	if err != nil {
		return err
	}
	defer func() {
		if err := removeAgent(name); err != nil {
			note("cleanup agent: %v", err)
		}
	}()
	defer func() {
		for _, id := range p.sessions {
			if err := p.portal.deleteSession(id); err != nil {
				note("cleanup session: %v", err)
			}
		}
	}()
	boot, err := waitAgentReadyOn(name, kagentHarness, 6*time.Minute)
	if err != nil {
		return err
	}
	if !boot.ready {
		return fmt.Errorf("agent not Ready: %s", boot.reason)
	}
	for _, decision := range []string{approvalDecisionApprove, approvalDecisionDecline, "browser"} {
		if err := p.prove(decision); err != nil {
			return fmt.Errorf("%s: %w", decision, err)
		}
	}
	fmt.Println("PASS: live portal -> kagent -> Muster MCP approval chain, ownership, workload, digest, one-use, decline and browser fallback")
	return nil
}

func (p *approvalProof) prove(decision string) error {
	marker := "approval-" + decision + "-" + uuid.NewString()
	step("%s: starting a real agent turn through the portal", decision)
	prompt := "Call muster's call_tool with name " + p.tool + " and arguments {\"marker\":\"" + marker + "\"} exactly once, then quote its result. Do not simulate the call."
	initialMessage := prompt
	if p.followUp {
		initialMessage = "Reply with exactly READY and do not call any tools."
	}
	session, taskID, err := p.portal.startSession(p.agent, "MCP approval "+decision, uuid.NewString(), initialMessage)
	if err != nil {
		return err
	}
	p.sessions = append(p.sessions, session.ID)
	if p.followUp {
		initial, err := p.portal.waitTaskSettled(session.ID, taskID, portalTurnTimeout)
		if err != nil {
			return err
		}
		if initial.Status.State != taskStateCompleted {
			return fmt.Errorf("initial tool-free turn ended %s", initial.Status.State)
		}
		turn, err := p.portal.streamTurn(session.ID, p.agent, prompt, nil)
		if err != nil {
			return err
		}
		taskID = turn.TaskID
	}
	paused, err := p.portal.waitTaskSettled(session.ID, taskID, portalTurnTimeout)
	if err != nil {
		return err
	}
	if (paused.Status.State != taskStateInputRequired && paused.Status.State != taskStateAuthRequired) || paused.Status.Message == nil {
		if err := p.count(marker, 0); err != nil {
			return err
		}
		note("initial approval did not pause; fixture call count remained zero")
		return fmt.Errorf("turn ended %s instead of waiting for approval: %s", paused.Status.State, excerpt(taskReplyText(paused), 200))
	}
	raw, _ := paused.Status.Message.Metadata[hitlExtensionURI].(map[string]any)
	if raw["type"] != hitlTypeURLElicitationRequest {
		return fmt.Errorf("pause is %v, not a URL elicitation", raw["type"])
	}
	link, _ := raw[urlKey].(string)
	parsed, err := url.Parse(link)
	if err != nil || !strings.HasPrefix(parsed.Path, "/approvals/") {
		return fmt.Errorf("URL elicitation did not name an approval")
	}
	note("session %s task %s paused at %s", session.ID, taskID, parsed.Path)
	if err := p.count(marker, 0); err != nil {
		return err
	}
	view, err := p.approval(p.portal, "view", map[string]any{urlKey: link})
	if err != nil {
		return err
	}
	display, ok := view["view"].(map[string]any)
	if !ok {
		return fmt.Errorf("portal approval read refused: %v", view["refusal"])
	}
	digest, _ := display[approvalDigestKey].(string)
	tool, _ := display["tool"].(map[string]any)
	if digest == "" || tool["exposed"] != p.tool {
		return fmt.Errorf("approval view does not bind the requested tool")
	}
	if decision == approvalDecisionApprove {
		foreign, err := p.approval(p.other, "view", map[string]any{urlKey: link})
		if err != nil {
			return err
		}
		if foreign["view"] != nil || !approvalRefused(foreign, "foreign") {
			return fmt.Errorf("another owner could read the approval")
		}
		foreign, err = p.approval(p.other, consentDecisionParam, map[string]any{urlKey: link, consentDecisionParam: approvalDecisionApprove, approvalDigestKey: digest})
		if err != nil {
			return err
		}
		if !approvalRefused(foreign, "foreign") {
			return fmt.Errorf("another owner could decide the approval")
		}
		wrong, err := p.approval(p.portal, consentDecisionParam, map[string]any{urlKey: link, consentDecisionParam: approvalDecisionApprove, approvalDigestKey: "wrong-display-digest"})
		if err != nil {
			return err
		}
		if !approvalRefused(wrong, "changed") {
			return fmt.Errorf("a different digest was not refused: %v", wrong)
		}
		person, err := openMusterSession(p.configuration, p.portal.dexIDToken, "approval-workload-negative")
		if err != nil {
			return err
		}
		envelope, err := person.callToolEnvelope("core_approval_get", map[string]any{"id": strings.TrimPrefix(parsed.Path, "/approvals/")})
		if err != nil {
			return err
		}
		if !envelope.IsError || !approvalRefused(envelope.StructuredContent, "untrusted_workload") {
			return fmt.Errorf("approval read without a workload was not refused as untrusted_workload")
		}
		note("wrong owner, wrong digest and missing workload refused")
	}
	choice := decision
	if choice == "browser" {
		if err := approveInBrowser(link, p.configuration.AdminUser()); err != nil {
			return err
		}
		out, err := p.approval(p.portal, "view", map[string]any{urlKey: link})
		if err != nil {
			return err
		}
		view, _ := out["view"].(map[string]any)
		if view["status"] != "approved" {
			return fmt.Errorf("browser approval did not settle as approved")
		}
		choice = approvalDecisionApprove
	} else {
		out, err := p.approval(p.portal, consentDecisionParam, map[string]any{urlKey: link, consentDecisionParam: choice, approvalDigestKey: digest})
		if err != nil {
			return err
		}
		if out["status"] != map[string]string{approvalDecisionApprove: "approved", approvalDecisionDecline: approvalStatusDeclined}[choice] {
			return fmt.Errorf("decision did not settle: %v", out)
		}
	}
	if err := p.count(marker, 0); err != nil {
		return err
	}
	if decision == approvalDecisionApprove {
		replay, err := p.approval(p.portal, consentDecisionParam, map[string]any{urlKey: link, consentDecisionParam: approvalDecisionDecline, approvalDigestKey: digest})
		if err != nil {
			return err
		}
		if !approvalRefused(replay, "decided") {
			return fmt.Errorf("a second decision changed the outcome")
		}
	}
	answer := hitlDecisionApprove
	if choice == approvalDecisionDecline {
		answer = hitlDecisionReject
	}
	if err := p.portal.answer(session.ID, p.agent, taskID, answer); err != nil {
		return err
	}
	settled, err := p.portal.waitTaskSettled(session.ID, taskID, portalTurnTimeout)
	if err != nil {
		return err
	}
	if settled.Status.State != taskStateCompleted {
		return fmt.Errorf("resumed task ended %s: %s", settled.Status.State, excerpt(taskReplyText(settled), 200))
	}
	want := 1
	if choice == approvalDecisionDecline {
		want = 0
	}
	if err := p.count(marker, want); err != nil {
		return err
	}
	if choice == approvalDecisionApprove && !strings.Contains(taskReplyText(settled), marker) {
		return fmt.Errorf("completed task did not return the fixture marker")
	}
	if decision == approvalDecisionApprove {
		if err := p.proveSingleUse(session.ID, prompt, link, marker); err != nil {
			return err
		}
	}
	follow, err := p.portal.streamTurn(session.ID, p.agent, "Reply with exactly READY and do not call any tools.", nil)
	if err != nil {
		return err
	}
	if follow.Final != taskStateCompleted || !strings.Contains(follow.Reply, "READY") {
		return fmt.Errorf("conversation did not continue after the decision")
	}
	note("PASS %s: same task completed; fixture call count %d; next turn completed", decision, want)
	return nil
}
