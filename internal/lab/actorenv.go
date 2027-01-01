package lab

import (
	"context"
	"fmt"
	"strings"

	ateapi "github.com/giantswarm/agentlab/internal/kagent/gen/api/ateapi/v1"
)

// Substrate takes at most actorEnvLimit environment variables per container of
// an ActorTemplate (Container.env in ate-api's contract), and kagent refuses
// an Agent that needs more, which then never becomes Ready. The Harness, the
// runtime, the telemetry and the agent each add theirs, so a chart change of a
// few variables stops every agent of an installation. The proofs count them
// and keep actorEnvReserve free for what an agent adds that the proof's agent
// does not have: a private skill's credential and the toolchains' PATH.
const (
	actorEnvLimit   = 32
	actorEnvReserve = 2
)

// proveActorEnvBudget counts the variables of every ActorTemplate of the
// agent and words the counts; fewer than actorEnvReserve free is the error.
func proveActorEnvBudget(ctx context.Context, agent string) (string, error) {
	api, err := dialAteAPI(ctx)
	if err != nil {
		return "", err
	}
	defer api.Close()
	templates, err := agentAteTemplates(ctx, api, agent)
	if err != nil {
		return "", err
	}
	if len(templates) == 0 {
		return "", fmt.Errorf("ate-api holds no ActorTemplate of the agent %s, which is Ready", agent)
	}
	return actorEnvBudget(templates)
}

// actorEnvBudget is proveActorEnvBudget's judgment of the templates.
func actorEnvBudget(templates []*ateapi.ActorTemplate) (string, error) {
	var counts, over []string
	for _, t := range templates {
		for _, c := range t.GetContainers() {
			n := len(c.GetEnv())
			counts = append(counts, fmt.Sprintf("%s/%s %d", t.GetMetadata().GetName(), c.GetName(), n))
			if n <= actorEnvLimit-actorEnvReserve {
				continue
			}
			names := make([]string, n)
			for i, e := range c.GetEnv() {
				names[i] = e.GetName()
			}
			over = append(over, fmt.Sprintf("%s, container %s: %d (%s)", t.GetMetadata().GetName(), c.GetName(), n, strings.Join(names, ", ")))
		}
	}
	if len(over) > 0 {
		return "", fmt.Errorf("an ActorTemplate has more than %d environment variables: Substrate takes %d, and %d stay free for an agent with a private skill and toolchains, which kagent otherwise refuses:\n%s",
			actorEnvLimit-actorEnvReserve, actorEnvLimit, actorEnvReserve, strings.Join(over, "\n"))
	}
	return strings.Join(counts, ", "), nil
}

// actorEnvTelemetryNote says what the count lacks on a lab whose agents
// export no telemetry.
func actorEnvTelemetryNote(telemetry bool) string {
	if telemetry {
		return ""
	}
	return "; telemetry is off in this lab (platform.observability), so an installation's agents have more"
}
