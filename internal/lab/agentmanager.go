package lab

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// agentManagerMCPServer is the MCPServer CR (and Deployment, and tool prefix
// x_agent-manager_*) the umbrella's agent-manager chart renders; on whenever
// the kagent component is.
const agentManagerMCPServer = "agent-manager"

// agentManagerResourceIdentifierFlag is the flag agent-manager's chart renders
// from muster.resourceIdentifier.
const agentManagerResourceIdentifierFlag = "--muster-resource-identifier="

// agentManagerMusterResourceIdentifier is the muster resource identifier the
// lab's agent-manager composes into every agent as muster.actorJwt.audiences;
// "" when agent-manager is not deployed or runs without one.
func agentManagerMusterResourceIdentifier() (string, error) {
	k, err := labKube()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	d, err := k.clientset.AppsV1().Deployments(platformNamespace).Get(ctx, agentManagerMCPServer, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading Deployment %s/%s: %w", platformNamespace, agentManagerMCPServer, err)
	}
	for _, c := range d.Spec.Template.Spec.Containers {
		for _, a := range c.Args {
			if v, ok := strings.CutPrefix(a, agentManagerResourceIdentifierFlag); ok {
				return v, nil
			}
		}
	}
	return "", nil
}
