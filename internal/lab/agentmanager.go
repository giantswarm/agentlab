package lab

import apierrors "k8s.io/apimachinery/pkg/api/errors"

// agentManagerMCPServer is the MCPServer CR (and Deployment, and tool prefix
// x_agent-manager_*) the umbrella's agent-manager chart renders; on whenever
// the kagent component is.
const agentManagerMCPServer = "agent-manager"

// musterActorAudience is the audience muster accepts an Actor's JWT for
// (aggregator.credentialProvider.actorBearer.audience of its config.yaml), what
// an agent's muster.actorJwt.audiences must list; "" when muster accepts none or
// is not deployed.
func musterActorAudience() (string, error) {
	muster, err := readMusterConfig()
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	bearer := muster.Aggregator.CredentialProvider.ActorBearer
	if !bearer.Enabled {
		return "", nil
	}
	return bearer.Audience, nil
}
