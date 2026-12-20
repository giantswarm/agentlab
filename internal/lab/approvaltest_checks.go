package lab

import (
	"encoding/json"
	"fmt"
	"net/http"
)

func (p *approvalProof) proveSingleUse(sessionID, prompt, usedLink, marker string) error {
	repeated, err := p.portal.streamTurn(sessionID, p.agent, prompt, nil)
	if err != nil {
		return err
	}
	paused, err := p.portal.waitTaskSettled(sessionID, repeated.TaskID, portalTurnTimeout)
	if err != nil {
		return err
	}
	if (paused.Status.State != taskStateInputRequired && paused.Status.State != taskStateAuthRequired) || paused.Status.Message == nil {
		return fmt.Errorf("repeating the approved call did not ask for a fresh approval")
	}
	request, _ := paused.Status.Message.Metadata[hitlExtensionURI].(map[string]any)
	link, _ := request[urlKey].(string)
	if request["type"] != hitlTypeURLElicitationRequest || link == "" || link == usedLink {
		return fmt.Errorf("the used approval was reused")
	}
	if err := p.count(marker, 1); err != nil {
		return err
	}
	body, err := p.approval(p.portal, "view", map[string]any{urlKey: link})
	if err != nil {
		return err
	}
	view, _ := body["view"].(map[string]any)
	out, err := p.approval(p.portal, consentDecisionParam, map[string]any{urlKey: link, consentDecisionParam: approvalDecisionDecline, approvalDigestKey: view[approvalDigestKey]})
	if err != nil {
		return err
	}
	if out["status"] != approvalStatusDeclined {
		return fmt.Errorf("fresh approval could not be declined")
	}
	if err := p.portal.answer(sessionID, p.agent, repeated.TaskID, hitlDecisionReject); err != nil {
		return err
	}
	settled, err := p.portal.waitTaskSettled(sessionID, repeated.TaskID, portalTurnTimeout)
	if err != nil {
		return err
	}
	if settled.Status.State != taskStateCompleted {
		return fmt.Errorf("declining the repeated call did not complete the task")
	}
	return p.count(marker, 1)
}

func approvalRefused(body map[string]any, code string) bool {
	refusal, ok := body["refusal"].(map[string]any)
	return ok && refusal["error"] == code
}

func (p *approvalProof) approval(person *portalSession, operation string, body map[string]any) (map[string]any, error) {
	status, raw, err := person.musterPost("/approvals/"+operation+installationQuery, body)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("portal approval %s returned HTTP %d: %s", operation, status, excerpt(backstageErrorMessage(raw), 250))
	}
	var out map[string]any
	err = json.Unmarshal(raw, &out)
	return out, err
}

func (p *approvalProof) count(marker string, want int) error {
	response, err := p.fixture.client.Get(p.fixture.hostURL + "/calls")
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("fixture count returned HTTP %d", response.StatusCode)
	}
	var counts map[string]int
	if err := json.NewDecoder(response.Body).Decode(&counts); err != nil {
		return err
	}
	if counts[marker] != want {
		return fmt.Errorf("fixture ran marker %d times, wanted %d", counts[marker], want)
	}
	return nil
}
