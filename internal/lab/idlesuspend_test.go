package lab

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"

	ateapi "github.com/giantswarm/agentlab/internal/kagent/gen/api/ateapi/v1"
	apiv1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1"
)

// testMusterHost is the platform muster's in-cluster host, where kagent
// compiles a RemoteMCPServer with actorJwt.
const testMusterHost = "muster.agent-platform.svc.cluster.local"

// testForgeCredentialURI names a forge credential muster's provider serves.
const testForgeCredentialURI = "ate-secret://muster/github/git" //nolint:gosec // a reference to a credential, no credential

// testCrash is the crash message of a crashed actor.
const testCrash = "the workload exited"

// TestSessionActor: the actor is read off the A2A authority kagent records,
// <actor>.<atespace>.actors.resources.substrate.ate.dev; any other authority
// names no actor.
func TestSessionActor(t *testing.T) {
	ref, err := sessionActor(&apiv1.Session{A2AAuthority: "session-0192f1c2.public-agents.actors.resources.substrate.ate.dev"})
	require.NoError(t, err)
	require.Equal(t, "public-agents", ref.GetAtespace())
	require.Equal(t, "session-0192f1c2", ref.GetName())

	for _, authority := range []string{
		"",
		"session-1.actors.resources.substrate.ate.dev",
		"session-1.a.b.actors.resources.substrate.ate.dev",
		"session-1.kagent.example.com",
		".kagent.actors.resources.substrate.ate.dev",
	} {
		_, err := sessionActor(&apiv1.Session{Id: "s1", A2AAuthority: authority})
		require.ErrorContains(t, err, "names no Substrate actor", authority)
	}
}

// actorStates answers an inventory lookup with each state in turn, the last one for
// good, or with failure first when set.
type actorStates struct {
	states  []ateapi.ActorState
	failure error
	reads   int
}

func (a *actorStates) read(_ context.Context, ref *ateapi.ObjectRef) (*ateapi.Actor, error) {
	a.reads++
	if a.failure != nil {
		return nil, a.failure
	}
	state := a.states[min(a.reads, len(a.states))-1]
	actor := &ateapi.Actor{Metadata: &ateapi.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName()}, Status: &ateapi.ActorStatus{State: state}}
	if state == ateapi.ActorState_ACTOR_STATE_CRASHED {
		actor.Status.Crash = &ateapi.ActorCrash{Message: testCrash}
	}
	return actor, nil
}

// TestAwaitActorState: the wait polls until the actor reads the state, fails
// at once on a crashed actor, and past the bound names the last state or the
// last read's error.
func TestAwaitActorState(t *testing.T) {
	ref := &ateapi.ObjectRef{Atespace: kagentNamespace, Name: "session-s1"}
	synctest.Test(t, func(t *testing.T) {
		ate := &actorStates{states: []ateapi.ActorState{ateapi.ActorState_ACTOR_STATE_RUNNING, ateapi.ActorState_ACTOR_STATE_SUSPENDING, ateapi.ActorState_ACTOR_STATE_SUSPENDED}}
		actor, err := awaitActorState(t.Context(), ate.read, ref, ateapi.ActorState_ACTOR_STATE_SUSPENDED, time.Minute, time.Second)
		require.NoError(t, err)
		require.Equal(t, ateapi.ActorState_ACTOR_STATE_SUSPENDED, actor.GetStatus().GetState())
		require.Equal(t, 3, ate.reads)
	})
	synctest.Test(t, func(t *testing.T) {
		ate := &actorStates{states: []ateapi.ActorState{ateapi.ActorState_ACTOR_STATE_RUNNING, ateapi.ActorState_ACTOR_STATE_CRASHED}}
		_, err := awaitActorState(t.Context(), ate.read, ref, ateapi.ActorState_ACTOR_STATE_SUSPENDED, time.Minute, time.Second)
		require.ErrorContains(t, err, "crashed: "+testCrash)
		require.Equal(t, 2, ate.reads)
	})
	synctest.Test(t, func(t *testing.T) {
		ate := &actorStates{states: []ateapi.ActorState{ateapi.ActorState_ACTOR_STATE_RUNNING}}
		_, err := awaitActorState(t.Context(), ate.read, ref, ateapi.ActorState_ACTOR_STATE_SUSPENDED, 10*time.Second, time.Second)
		require.ErrorContains(t, err, "is not SUSPENDED after 10s (last: RUNNING)")
	})
	synctest.Test(t, func(t *testing.T) {
		failure := errors.New("ate-api unavailable")
		_, err := awaitActorState(t.Context(), (&actorStates{failure: failure}).read, ref, ateapi.ActorState_ACTOR_STATE_SUSPENDED, 10*time.Second, time.Second)
		require.ErrorContains(t, err, "last: ate-api unavailable")
	})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := awaitActorState(ctx, (&actorStates{states: []ateapi.ActorState{ateapi.ActorState_ACTOR_STATE_RUNNING}}).read, ref, ateapi.ActorState_ACTOR_STATE_SUSPENDED, time.Minute, time.Second)
		require.ErrorIs(t, err, context.Canceled)
	})
}

// TestTurnFinalUsage: the usage of kagent's extension is read off the
// metadata of the status update or the task that ended the turn, not off its
// status message; a payload that does not decode is none.
func TestTurnFinalUsage(t *testing.T) {
	var payload, early, malformed map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"inputTokens":120,"outputTokens":30,"cachedInputTokens":100,"totalTokens":150,"models":[{"model":"claude-sonnet","inputTokens":120,"outputTokens":30}]}`), &payload))
	require.NoError(t, json.Unmarshal([]byte(`{"inputTokens":1}`), &early))
	require.NoError(t, json.Unmarshal([]byte(`{"inputTokens":"many"}`), &malformed))
	tr := &turn{}
	tr.observe(&a2a.TaskStatusUpdateEvent{TaskID: "t1", Status: a2a.TaskStatus{State: a2a.TaskStateWorking}, Metadata: map[string]any{usageExtensionURI: early}})
	require.Nil(t, tr.finalMeta)
	tr.observe(&a2a.TaskStatusUpdateEvent{TaskID: "t1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}, Metadata: map[string]any{usageExtensionURI: payload}})

	usage, ok := usageOf(tr.finalMeta)
	require.True(t, ok)
	require.Equal(t, int64(120), usage.InputTokens)
	require.Equal(t, int64(100), usage.CachedInputTokens)
	require.Equal(t, int64(150), usage.TotalTokens)
	require.Equal(t, []modelUsage{{Model: "claude-sonnet", tokenCounts: tokenCounts{InputTokens: 120, OutputTokens: 30}}}, usage.Models)

	snapshot := &turn{}
	snapshot.observe(&a2a.Task{ID: "t1", Status: a2a.TaskStatus{State: a2a.TaskStateWorking}, Metadata: map[string]any{usageExtensionURI: early}})
	require.Nil(t, snapshot.finalMeta)
	snapshot.observe(&a2a.Task{ID: "t1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}, Metadata: map[string]any{usageExtensionURI: payload}})
	require.Equal(t, tr.finalMeta, snapshot.finalMeta)

	_, ok = usageOf(map[string]any{usageExtensionURI: malformed})
	require.False(t, ok)
	_, ok = usageOf(map[string]any{"kagent.dev/a2a/usage": payload})
	require.False(t, ok)
}

// TestResumedTurnUsage: the coding proof's usage stage passes on a task that
// reported usage counting tokens, and names the extension otherwise.
func TestResumedTurnUsage(t *testing.T) {
	var counted map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"inputTokens":5,"outputTokens":2}`), &counted))
	usage, err := resumedTurnUsage(codingTurn{finalMeta: map[string]any{usageExtensionURI: counted}})
	require.NoError(t, err)
	require.Equal(t, int64(5), usage.InputTokens)

	_, err = resumedTurnUsage(codingTurn{})
	require.ErrorContains(t, err, "ended without "+usageExtensionURI)
	_, err = resumedTurnUsage(codingTurn{finalMeta: map[string]any{usageExtensionURI: map[string]any{}}})
	require.ErrorContains(t, err, "counts no tokens")
}

// TestActorJWTHosts: the hosts are those of the rules that replace a header
// with the actor's JWT, once each and sorted; a credential URI replacement
// is not the actor's JWT.
func TestActorJWTHosts(t *testing.T) {
	jwt := &ateapi.HttpRuleEffects{ReplaceHeaders: []*ateapi.CredentialHeader{{Header: authorizationHeader, ActorJwt: &ateapi.ActorJwtSource{}}}}
	policy := &ateapi.EgressPolicy{Rules: []*ateapi.EgressRule{
		{Http: &ateapi.HttpRule{Hostnames: []string{testMusterHost}, Effects: jwt}},
		{Http: &ateapi.HttpRule{Hostnames: []string{egressTestTCPHost}, Effects: &ateapi.HttpRuleEffects{ReplaceHeaders: []*ateapi.CredentialHeader{{Header: authorizationHeader, CredentialUri: testForgeCredentialURI}}}}},
		{Http: &ateapi.HttpRule{Hostnames: []string{"agent-manager.agent-platform.svc.cluster.local", testMusterHost}, Effects: jwt}},
		{Http: &ateapi.HttpRule{Hostnames: []string{"example.com"}}},
	}}
	require.Equal(t, []string{"agent-manager.agent-platform.svc.cluster.local", testMusterHost}, actorJWTHosts(policy))
	require.Empty(t, actorJWTHosts(nil))
}

// TestEveryPage: the walk follows the next page token to the last page with
// the controller's largest page, and refuses a token answered with itself
// and the controller's error.
func TestEveryPage(t *testing.T) {
	pages := map[string]struct {
		items []int
		next  string
	}{"": {[]int{1, 2}, "p1"}, "p1": {[]int{3}, "p2"}, "p2": {[]int{4}, ""}}
	var asked []*apiv1.PageRequest
	all, err := collectPages(func(page *apiv1.PageRequest) ([]int, *apiv1.PageResponse, error) {
		asked = append(asked, page)
		p := pages[page.GetPageToken()]
		return p.items, &apiv1.PageResponse{NextPageToken: p.next}, nil
	})
	require.NoError(t, err)
	require.Equal(t, []int{1, 2, 3, 4}, all)
	require.Len(t, asked, 3)
	require.Equal(t, int32(listPageLimit), asked[0].GetLimit())

	_, err = collectPages(func(page *apiv1.PageRequest) ([]int, *apiv1.PageResponse, error) {
		return nil, &apiv1.PageResponse{NextPageToken: "same"}, nil
	})
	require.ErrorContains(t, err, "with itself")
	failure := errors.New("unavailable")
	_, err = collectPages(func(*apiv1.PageRequest) ([]int, *apiv1.PageResponse, error) { return nil, nil, failure })
	require.ErrorIs(t, err, failure)
}
