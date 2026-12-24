package lab

import (
	"fmt"
	"strings"
)

// klausGatewayLostSessionProof deletes a thread's Session at the controller:
// the next reply gets the starting-fresh notice once and an answer on a new one.
func klausGatewayLostSessionProof(p *slackProof, api *kagentAPI, person string) error {
	t := &slackThread{user: person}
	turn, err := p.firstTurn(t, klausGatewayWordPrompt)
	if err != nil {
		return err
	}
	if err := assertSlackTurnSaid(turn, klausGatewayWord); err != nil {
		return err
	}
	session, err := p.boundSession(api, t)
	if err != nil {
		return err
	}
	id := session.GetId()
	step("5e. Lost Session: the thread's Session is deleted at the controller; the next reply gets the starting-fresh notice once and an answer on a new Session")
	api.removeSession(id)
	turn, err = p.say(t, klausGatewayWordPrompt)
	if err != nil {
		return err
	}
	if err := assertSlackTurnSaid(turn, klausGatewayWord); err != nil {
		return fmt.Errorf("the reply after the Session was deleted: %w", err)
	}
	fresh, err := p.boundSession(api, t)
	if err != nil {
		return err
	}
	notices := strings.Count(threadLine(p.fake.thread(p.channel, t.ts)), "the agent starts fresh")
	if fresh.GetId() == id || notices != 1 {
		return fmt.Errorf("the thread is on Session %s (was %s) with %d starting-fresh notices, want a new Session and one notice", fresh.GetId(), id, notices)
	}
	note("Session %s replaced by %s, one starting-fresh notice", id, fresh.GetId())
	return nil
}
