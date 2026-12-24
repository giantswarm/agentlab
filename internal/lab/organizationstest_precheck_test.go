package lab

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agentlab/internal/config"
	apiv1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1"
)

type organizationPrecheckClient struct {
	apiv1.AgentServiceClient
	apiv1.SessionServiceClient

	agent        *apiv1.Agent
	session      *apiv1.Session
	agentError   error
	sessionError error
	sessionReads int
}

func (c *organizationPrecheckClient) GetAgent(context.Context, *apiv1.GetAgentRequest, ...grpc.CallOption) (*apiv1.GetAgentResponse, error) {
	return &apiv1.GetAgentResponse{Agent: c.agent}, c.agentError
}

func (c *organizationPrecheckClient) GetSession(context.Context, *apiv1.GetSessionRequest, ...grpc.CallOption) (*apiv1.GetSessionResponse, error) {
	c.sessionReads++
	return &apiv1.GetSessionResponse{Session: c.session}, c.sessionError
}

func TestOrganizationAuthorizationPrecheck(t *testing.T) {
	agentRef := &apiv1.ResourceReference{Namespace: "org-a", Name: fakeCodingAgent}
	agent := &apiv1.Agent{Ref: agentRef}
	alice, bob := &config.TenantUsers[0], &config.TenantUsers[1]
	session := &apiv1.Session{Id: fakeSessionID, Creator: alice.Email, Agent: &apiv1.AgentProvenance{Ref: agentRef}}

	for _, test := range []struct {
		name         string
		ownAgent     codes.Code
		otherAgent   codes.Code
		otherSession codes.Code
		wantSubject  string
		wantResource string
		wantError    string
	}{
		{name: "private and owner scoped", otherAgent: codes.PermissionDenied, otherSession: codes.NotFound},
		{name: "deny all", ownAgent: codes.PermissionDenied, otherAgent: codes.PermissionDenied, wantSubject: alice.Email, wantResource: "agents", wantError: "GetAgent"},
		{name: "other agent visible", otherAgent: codes.OK, wantSubject: bob.Email, wantResource: "agents", wantError: "was accepted"},
		{name: "other session visible", otherAgent: codes.PermissionDenied, otherSession: codes.OK, wantSubject: bob.Email, wantResource: kagentSessions, wantError: "was accepted"},
		{name: "outage is not a refusal", otherAgent: codes.PermissionDenied, otherSession: codes.Unavailable, wantSubject: bob.Email, wantResource: kagentSessions, wantError: "Unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("KUBECONFIG", "")
			stubKindKubeconfig(t)
			resetKindKubeconfigCache(t)
			require.NoError(t, useClusterKubeconfig(config.Default()))
			lab := newFakeLab(t)
			stubClientsetFor(t, lab.cs)
			lab.cs.PrependReactor("create", "selfsubjectreviews", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, &authenticationv1.SelfSubjectReview{Status: authenticationv1.SelfSubjectReviewStatus{
					UserInfo: authenticationv1.UserInfo{Username: apiserverUserPrefix + test.wantSubject},
				}}, nil
			})
			var reviews []authorizationv1.SubjectAccessReviewSpec
			lab.cs.PrependReactor("create", "subjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
				review := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
				reviews = append(reviews, review.Spec)
				return true, &authorizationv1.SubjectAccessReview{Status: authorizationv1.SubjectAccessReviewStatus{
					Reason: "fixture review",
				}}, nil
			})
			own := &organizationPrecheckClient{agent: agent, session: session, agentError: status.Error(test.ownAgent, test.name)}
			other := &organizationPrecheckClient{agent: agent, session: session, agentError: status.Error(test.otherAgent, test.name), sessionError: status.Error(test.otherSession, test.name)}
			proof := &organizationsProof{
				members: [2]*config.User{alice, bob},
				tokens:  [2]string{fakeToken, fakeToken},
				apis:    [2]*kagentAPI{{agents: own, sessions: own}, {agents: other, sessions: other}},
			}
			err := proof.authorizationPrecheck(t.Context(), agentRef, fakeSessionID)
			if test.wantError == "" {
				require.NoError(t, err)
				require.Equal(t, 1, own.sessionReads)
				require.Equal(t, 1, other.sessionReads)
				require.Empty(t, reviews)
				return
			}
			require.ErrorContains(t, err, test.wantError)
			require.ErrorContains(t, err, `SubjectAccessReview allowed=false denied=false reason="fixture review"`)
			require.Len(t, reviews, 1)
			require.Equal(t, apiserverUserPrefix+test.wantSubject, reviews[0].User)
			name := agentRef.GetName()
			if test.wantResource == kagentSessions {
				name = fakeSessionID
			}
			require.Equal(t, &authorizationv1.ResourceAttributes{
				Namespace: agentRef.GetNamespace(), Group: kagentAPIGroup, Verb: "get", Resource: test.wantResource, Name: name,
			}, reviews[0].ResourceAttributes)
		})
	}
}
