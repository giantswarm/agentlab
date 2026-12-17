package lab

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/agentlab/internal/config"
	apiv1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1"
)

// OrganizationsPrecheck checks an existing private Agent and Session as the two
// lab members. Neither request changes the Agent, Session or runtime.
func OrganizationsPrecheck(ctx context.Context, cfg *config.Config, agent, sessionID string) error {
	namespace, name, ok := strings.Cut(agent, "/")
	if !ok || namespace == "" || name == "" || strings.Contains(name, "/") || sessionID == "" {
		return fmt.Errorf("precheck needs --agent <namespace>/<name> and --session <id> owned by the first organization member")
	}
	members, err := organizationsTestMembers(cfg)
	if err != nil {
		return err
	}
	p := &organizationsProof{cfg: cfg, members: members}
	defer func() {
		for _, api := range p.apis {
			if api != nil {
				api.close()
			}
		}
	}()
	if err := p.signInMembers(); err != nil {
		return err
	}
	return p.authorizationPrecheck(ctx, &apiv1.ResourceReference{Namespace: namespace, Name: name}, sessionID)
}

func (p *organizationsProof) precheckNewSession(agent *apiv1.ResourceReference) error {
	ctx, cancel := context.WithTimeout(context.Background(), kagentTurnTimeout)
	defer cancel()
	session, err := p.apis[0].createSessionOf(ctx, agent, uuid.NewString())
	if id := session.GetId(); id != "" {
		defer p.apis[0].removeSession(id)
	}
	if err != nil {
		return p.precheckFailure(0, authorizationv1.ResourceAttributes{
			Namespace: agent.GetNamespace(), Group: kagentAPIGroup, Resource: kagentSessions, Verb: verbCreate,
		}, err)
	}
	return p.authorizationPrecheck(ctx, agent, session.GetId())
}

func (p *organizationsProof) authorizationPrecheck(ctx context.Context, agent *apiv1.ResourceReference, sessionID string) error {
	ctx, cancel := context.WithTimeout(ctx, kubeReadTimeout)
	defer cancel()
	step("kagent authorization for %s and Session %s", agentTenant(agent), sessionID)
	agentAccess := authorizationv1.ResourceAttributes{
		Namespace: agent.GetNamespace(), Group: kagentAPIGroup, Resource: "agents", Name: agent.GetName(), Verb: verbGet,
	}
	sessionAccess := authorizationv1.ResourceAttributes{
		Namespace: agent.GetNamespace(), Group: kagentAPIGroup, Resource: kagentSessions, Name: sessionID, Verb: verbGet,
	}
	request := &apiv1.GetAgentRequest{Ref: agent}
	own, other := p.apis[0], p.apis[1]
	result, err := own.agents.GetAgent(own.callCtx(ctx), request)
	if err != nil {
		return p.precheckFailure(0, agentAccess, fmt.Errorf("GetAgent: %w", err))
	}
	if agentTenant(result.GetAgent().GetRef()) != agentTenant(agent) {
		return p.precheckFailure(0, agentAccess, fmt.Errorf("GetAgent returned a different Agent"))
	}
	session, err := own.getSession(ctx, sessionID)
	if err != nil {
		return p.precheckFailure(0, sessionAccess, err)
	}
	if session.GetId() != sessionID || session.GetCreator() != p.members[0].Email || agentTenant(session.GetAgent().GetRef()) != agentTenant(agent) {
		return p.precheckFailure(0, sessionAccess, fmt.Errorf("GetSession returned a different Session, creator or Agent"))
	}
	note("%s read their own Agent and Session", p.members[0].Email)
	if _, err := other.agents.GetAgent(other.callCtx(ctx), request); status.Code(err) != codes.PermissionDenied {
		return p.precheckFailure(1, agentAccess, wantDenied("GetAgent", err))
	}
	_, err = other.getSession(ctx, sessionID)
	// SessionService conceals other creators' Sessions with NotFound.
	switch status.Code(err) {
	case codes.NotFound, codes.PermissionDenied:
		note("%s was refused the same Agent (PermissionDenied) and Session (%s)", p.members[1].Email, status.Code(err))
		return nil
	default:
		return p.precheckFailure(1, sessionAccess, wantDenied("GetSession", err))
	}
}

func (p *organizationsProof) precheckFailure(member int, access authorizationv1.ResourceAttributes, cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	user := p.members[member].Email
	target := fmt.Sprintf("%s %s.%s %s/%s", access.Verb, access.Resource, access.Group, access.Namespace, access.Name)
	review, err := organizationAccessReview(ctx, p.tokens[member], access)
	if err != nil {
		return fmt.Errorf("%s: %s: %w; SubjectAccessReview unavailable: %v", user, target, cause, err)
	}
	return fmt.Errorf("%s: %s: %w; SubjectAccessReview allowed=%t denied=%t reason=%q evaluationError=%q",
		user, target, cause, review.Allowed, review.Denied, review.Reason, review.EvaluationError)
}

func organizationAccessReview(ctx context.Context, token string, access authorizationv1.ResourceAttributes) (authorizationv1.SubjectAccessReviewStatus, error) {
	lab, err := labKube()
	if err != nil {
		return authorizationv1.SubjectAccessReviewStatus{}, err
	}
	personConfig, err := tokenConfig(token)
	if err != nil {
		return authorizationv1.SubjectAccessReviewStatus{}, err
	}
	user, groups, err := whoAmI(ctx, personConfig)
	if err != nil {
		return authorizationv1.SubjectAccessReviewStatus{}, err
	}
	review, err := lab.clientset.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{User: user, Groups: groups, ResourceAttributes: &access},
	}, metav1.CreateOptions{})
	if err != nil {
		return authorizationv1.SubjectAccessReviewStatus{}, err
	}
	return review.Status, nil
}
