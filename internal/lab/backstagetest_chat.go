package lab

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The chat half of the portal proof: the Sessions pages through the routes
// the agent-platform backend serves the browser (plugins/agent-platform-backend
// router.ts), every call carrying the user's forwarded Dex id_token in
// backstage-kagent-authorization, which the backend forwards to the
// controller as the person's bearer. A session is the person's kagent
// Session of the Agent: created on the first
// message with the browser's requestId (idempotent on (creator, requestId)),
// listed for its creator only, renamed, deleted. A turn is A2A v1
// SendStreamingMessage relayed as SSE frames of proto3 JSON (one
// lf.a2a.v1.StreamResponse each); every quiescent turn suspends the actor to
// a snapshot, and the next message resumes it with the conversation intact.
// The agent's own tool call reaches muster with the person's token, which
// muster records as a forwarded_id_token_accepted audit event naming the
// person. A confirmation the agent pauses on (the HITL extension the backend
// requests on every turn) is answered through …/answer naming the task; Stop
// is …/tasks/:taskId/cancel.

// The kagent routes, relative to portalKagentAPI (the installation is
// appended by kagentPath).
const (
	kagentInstallationsPath = "/installations"
	kagentMePath            = "/me"
	kagentSessionsPath      = "/sessions"
	kagentSessionStatesPath = "/session-states"
	kagentSessionUsagePath  = "/session-usage"
	// startSessionTool is agent-manager's tool that starts every session:
	// the portal has no create route of its own.
	startSessionTool = "start_session"
)

// The Session runtime states the controller reports (proto3 JSON enum names)
// and the A2A task states, as the frames spell them.
const (
	instanceStateReady     = "RUNTIME_STATE_READY"
	instanceStateSuspended = "RUNTIME_STATE_SUSPENDED"
	taskStateCompleted     = "TASK_STATE_COMPLETED"
	taskStateCanceled      = "TASK_STATE_CANCELED"
	taskStateInputRequired = "TASK_STATE_INPUT_REQUIRED"
	taskStateFailedA2A     = "TASK_STATE_FAILED"
	taskStateRejected      = "TASK_STATE_REJECTED"
	taskStateAuthRequired  = "TASK_STATE_AUTH_REQUIRED"
	taskStateWorking       = "TASK_STATE_WORKING"
)

// The HITL extension the backend negotiates on every turn and the request
// type a paused tool call carries in the task's status message.
const (
	hitlToolApprovalType   = "tool_approval_request"
	hitlDecisionApprove    = "approve"
	hitlDecisionReject     = "reject"
	musterTokenAcceptedLog = "forwarded_id_token_accepted"
)

// The prompts of the chat proof and their bounds.
const (
	portalSessionName        = "agentlab backstage-test"
	portalSessionRenamed     = portalSessionName + " (renamed)"
	portalPongPrompt         = "Reply with exactly the word pong and nothing else."
	portalToolPrompt         = "Use your tools to count the namespaces of the Kubernetes cluster you can reach. Reply with exactly one line of the form '<count> namespaces'."
	portalRecallPrompt       = "Reply with the codeword of this conversation only, nothing else."
	portalStopPrompt         = "Count slowly from 1 to 400, one number per line, no other text, and do not stop early."
	portalTurnTimeout        = 4 * time.Minute
	portalQuiescentTimeout   = 3 * time.Minute
	portalHITLTimeout        = 8 * time.Minute
	portalHITLResumeTimeout  = 2 * time.Minute
	portalStopSettleTimeout  = time.Minute
	portalSessionGoneTimeout = 30 * time.Second
)

// A2A v1 on the wire, as the portal relays it (proto3 JSON): the parts of
// Task, Message, TaskStatusUpdateEvent and TaskArtifactUpdateEvent the proof
// reads.
type (
	a2aPart struct {
		Text     string         `json:"text"`
		Data     map[string]any `json:"data"`
		Metadata map[string]any `json:"metadata"`
	}
	a2aMessage struct {
		MessageID  string         `json:"messageId"`
		ContextID  string         `json:"contextId"`
		TaskID     string         `json:"taskId"`
		Role       string         `json:"role"`
		Parts      []a2aPart      `json:"parts"`
		Metadata   map[string]any `json:"metadata"`
		Extensions []string       `json:"extensions"`
	}
	a2aTaskStatus struct {
		State     string      `json:"state"`
		Message   *a2aMessage `json:"message"`
		Timestamp string      `json:"timestamp"`
	}
	a2aArtifact struct {
		ArtifactID string         `json:"artifactId"`
		Parts      []a2aPart      `json:"parts"`
		Metadata   map[string]any `json:"metadata"`
	}
	a2aTask struct {
		ID        string        `json:"id"`
		ContextID string        `json:"contextId"`
		Status    a2aTaskStatus `json:"status"`
		History   []a2aMessage  `json:"history"`
		Artifacts []a2aArtifact `json:"artifacts"`
	}
	a2aStatusUpdate struct {
		TaskID    string        `json:"taskId"`
		ContextID string        `json:"contextId"`
		Status    a2aTaskStatus `json:"status"`
		Final     bool          `json:"final"`
	}
	a2aArtifactUpdate struct {
		TaskID    string      `json:"taskId"`
		Artifact  a2aArtifact `json:"artifact"`
		Append    bool        `json:"append"`
		LastChunk bool        `json:"lastChunk"`
	}
)

// The kinds of lf.a2a.v1.StreamResponse frame the proof reads, as the wire
// names them, and the backend's {error} frame.
const (
	frameKindTask           = "task"
	frameKindStatusUpdate   = "statusUpdate"
	frameKindArtifactUpdate = "artifactUpdate"
	frameKindMessage        = "message"
	frameKindError          = "error"
)

// streamFrame is one SSE data frame of the streaming route: one
// lf.a2a.v1.StreamResponse (exactly one of the four set), or the {error}
// frame the backend writes when the upstream stream broke mid-turn. kind is
// the frame's top-level keys as the wire names them, so a kind the proof
// does not read is still counted by name.
type streamFrame struct {
	kind           string
	Task           *a2aTask           `json:"task"`
	StatusUpdate   *a2aStatusUpdate   `json:"statusUpdate"`
	ArtifactUpdate *a2aArtifactUpdate `json:"artifactUpdate"`
	Message        *a2aMessage        `json:"message"`
	Error          *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// wireText is the concatenated text of the parts as the wire carries them.
func wireText(parts []a2aPart) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

// hitlRequest is the typed request a paused task's status message carries
// under the HITL extension URI, when it is a tool approval: the tools the
// agent proposes, each with the id an approval answers.
type hitlRequest struct {
	Type  string
	Hint  string
	Tools []string
}

// hitlRequestOf reads the HITL request off a task's status message: nil for a
// task that is not paused on the extension.
func hitlRequestOf(task *a2aTask) *hitlRequest {
	msg := task.Status.Message
	if msg == nil || !slices.Contains(msg.Extensions, hitlExtensionURI) {
		return nil
	}
	payload, ok := msg.Metadata[hitlExtensionURI].(map[string]any)
	if !ok {
		return nil
	}
	req := &hitlRequest{Type: stringAt(payload, "type"), Hint: stringAt(payload, "hint")}
	tools, _ := payload["tools"].([]any)
	for _, t := range tools {
		if m, ok := t.(map[string]any); ok {
			req.Tools = append(req.Tools, firstNonEmpty(stringAt(m, nameKey), stringAt(m, "id")))
		}
	}
	return req
}

// streamedTurn is what the proof keeps of one streamed turn: the task the
// first frame named, the states seen in order, the frames counted by kind and
// in the order they came, the reply text, and the terminal state.
type streamedTurn struct {
	TaskID  string
	States  []string
	Frames  map[string]int
	Reply   string
	Final   string
	Error   string
	elapsed time.Duration
	// kinds is every frame's kind in order, with the state it carried.
	kinds []string
	// chunks accumulates the streamed text between complete artifacts.
	chunks strings.Builder
}

// absorb folds one frame into the turn. The turn ends on a status update
// flagged final or in a terminal state, or on a task snapshot in a terminal
// state (the relay's closing frame on some paths). The reply is the text of
// the complete artifact (the Go ADK's lastChunk with the whole text), else
// the terminal status message's or task's text, else the streamed chunks
// joined.
func (t *streamedTurn) absorb(f streamFrame) {
	if t.Frames == nil {
		t.Frames = map[string]int{}
	}
	kind, carried := f.kind, ""
	state := func(s string) {
		carried = s
		if s != "" && (len(t.States) == 0 || t.States[len(t.States)-1] != s) {
			t.States = append(t.States, s)
		}
	}
	switch {
	case f.Task != nil:
		kind = frameKindTask
		t.TaskID = firstNonEmpty(t.TaskID, f.Task.ID)
		state(f.Task.Status.State)
		if streamEndsOn(f.Task.Status.State) {
			t.Final = f.Task.Status.State
			if t.Reply == "" {
				t.Reply = taskReplyText(f.Task)
			}
		}
	case f.StatusUpdate != nil:
		kind = frameKindStatusUpdate
		t.TaskID = firstNonEmpty(t.TaskID, f.StatusUpdate.TaskID)
		state(f.StatusUpdate.Status.State)
		if f.StatusUpdate.Final || streamEndsOn(f.StatusUpdate.Status.State) {
			t.Final = f.StatusUpdate.Status.State
			if t.Reply == "" && f.StatusUpdate.Status.Message != nil {
				t.Reply = wireText(f.StatusUpdate.Status.Message.Parts)
			}
		}
	case f.ArtifactUpdate != nil:
		kind = frameKindArtifactUpdate
		text := wireText(f.ArtifactUpdate.Artifact.Parts)
		if f.ArtifactUpdate.LastChunk {
			t.Reply = text
		} else if text != "" {
			t.chunks.WriteString(text)
		}
	case f.Message != nil:
		kind = frameKindMessage
		if t.Reply == "" {
			t.Reply = wireText(f.Message.Parts)
		}
	case f.Error != nil:
		kind = frameKindError
		t.Error = f.Error.Code + ": " + f.Error.Message
	}
	kind = firstNonEmpty(kind, "empty")
	t.Frames[kind]++
	if carried != "" {
		kind += "(" + strings.TrimPrefix(carried, "TASK_STATE_") + ")"
	}
	t.kinds = append(t.kinds, kind)
}

// frameKinds is the frames in the order they came, a run of one kind
// collapsed to kind×n: "task(SUBMITTED) statusUpdate(WORKING)
// artifactUpdate×10 statusUpdate(COMPLETED)".
func (t *streamedTurn) frameKinds() string {
	var runs []string
	for i := 0; i < len(t.kinds); {
		j := i
		for j < len(t.kinds) && t.kinds[j] == t.kinds[i] {
			j++
		}
		if j-i > 1 {
			runs = append(runs, fmt.Sprintf("%s×%d", t.kinds[i], j-i))
		} else {
			runs = append(runs, t.kinds[i])
		}
		i = j
	}
	return fmt.Sprintf("%d frames: %s", len(t.kinds), strings.Join(runs, " "))
}

// reply is the reply text, falling back to the streamed chunks.
func (t *streamedTurn) reply() string {
	return strings.TrimSpace(firstNonEmpty(t.Reply, t.chunks.String()))
}

// streamEndsOn reports whether a status update in this state is the turn's
// terminal one: A2A's terminal and interrupted states. The spec flags that
// event `final: true`; kagent's Go executor path omits the flag and closes the
// stream on the state, so the state is what tells.
func streamEndsOn(state string) bool {
	switch state {
	case taskStateCompleted, taskStateCanceled, taskStateFailedA2A, taskStateRejected, taskStateInputRequired, taskStateAuthRequired:
		return true
	}
	return false
}

// finalState is the terminal state the stream ended in, "" when it ended
// without a terminal status update.
func (t *streamedTurn) finalState() string {
	return t.Final
}

// portalInstallation is one entry of GET /kagent/installations: the
// installation and whether its controller is reachable from the portal
// (true, false or "unknown" while no probe has settled).
type portalInstallation struct {
	Name      string `json:"name"`
	Reachable any    `json:"reachable"`
	Reason    string `json:"reason"`
}

// portalInstance is a Session as the sessions routes return it (the
// controller's Session in proto3 JSON, the SessionService response).
type portalInstance struct {
	ID        string `json:"id"`
	Creator   string `json:"creator"`
	State     string `json:"state"`
	Name      string `json:"name"`
	ContextID string `json:"contextId"`
	Agent     struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
		Ref       *struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"ref"`
	} `json:"agent"`
}

// agent is the agent the session is bound to: kagent 2 names it under
// agent.ref, kagent 1.x flat on agent.
func (i portalInstance) agent() portalAgentRef {
	if r := i.Agent.Ref; r != nil {
		return portalAgentRef{Namespace: r.Namespace, Name: r.Name}
	}
	return portalAgentRef{Namespace: i.Agent.Namespace, Name: i.Agent.Name}
}

// portalAgentRef names the agent a session or a message is for, the way the
// routes take it.
type portalAgentRef struct {
	Namespace, Name string
}

func (a portalAgentRef) body() map[string]any {
	return map[string]any{"agentNamespace": a.Namespace, "agentName": a.Name}
}

// startSession starts the person's Session of the agent the way the portal
// does: agent-manager's start_session through the portal's muster proxy
// (POST /api/muster/call), titled and keyed by requestId. agent-manager
// creates the Session and sends message as its first turn; the answer names
// the session and the task of that turn, which keeps running.
func (ps *portalSession) startSession(agent portalAgentRef, name, requestID, message string) (*portalInstance, string, error) {
	var out struct {
		Session *portalInstance `json:"session"`
		Turn    struct {
			Task *struct {
				ID string `json:"id"`
			} `json:"task"`
			StatusUpdate *struct {
				TaskID string `json:"taskId"`
			} `json:"statusUpdate"`
		} `json:"turn"`
	}
	args := map[string]any{
		namespaceKey:             agent.Namespace,
		nameKey:                  agent.Name,
		startSessionMessageArg:   message,
		startSessionRequestIDArg: requestID,
		"sessionName":            name,
	}
	if err := portalToolCall(ps, startSessionTool, args, &out); err != nil {
		return nil, "", err
	}
	if out.Session == nil || out.Session.ID == "" {
		return nil, "", fmt.Errorf("%s%s answered without a session.id", agentManagerToolPrefix, startSessionTool)
	}
	taskID := ""
	switch {
	case out.Turn.Task != nil:
		taskID = out.Turn.Task.ID
	case out.Turn.StatusUpdate != nil:
		taskID = out.Turn.StatusUpdate.TaskID
	}
	if taskID == "" {
		return nil, "", fmt.Errorf("%s%s started session %s without naming the task of its first turn", agentManagerToolPrefix, startSessionTool, out.Session.ID)
	}
	return out.Session, taskID, nil
}

// agentManagerStarted finds agent-manager's "session started" log line for
// the session since the start began, the call's evidence on the server.
func agentManagerStarted(sessionID string, since time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	logs, err := podLogs(ctx, platformNamespace, "deploy/"+agentManagerMCPServer, agentManagerMCPServer, since+5*time.Second)
	if err != nil {
		return "", fmt.Errorf("reading agent-manager's log: %w", err)
	}
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "session started") && strings.Contains(line, sessionID) {
			return strings.TrimSpace(line), nil
		}
	}
	return "", fmt.Errorf("agent-manager logged no \"session started\" for session %s — the session was not started through start_session", sessionID)
}

// listSessions is GET /kagent/sessions: the caller's instances.
func (ps *portalSession) listSessions() ([]portalInstance, error) {
	var out struct {
		Sessions []portalInstance `json:"sessions"`
	}
	status, raw, err := ps.kagentJSON(http.MethodGet, kagentSessionsPath, nil, &out)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("GET %s answered %d: %.300s", kagentSessionsPath, status, raw)
	}
	return out.Sessions, nil
}

// getSession is GET /kagent/sessions/:id: the instance, or the status the
// route answered (404 for another person's or a deleted one).
func (ps *portalSession) getSession(id string) (int, *portalInstance, error) {
	var out struct {
		Session *portalInstance `json:"session"`
	}
	status, raw, err := ps.kagentJSON(http.MethodGet, kagentSessionsPath+"/"+id, nil, &out)
	if err != nil {
		return status, nil, err
	}
	if status == http.StatusOK && out.Session == nil {
		return status, nil, fmt.Errorf("GET %s/%s answered 200 without a session: %.300s", kagentSessionsPath, id, raw)
	}
	return status, out.Session, nil
}

// renameSession is PUT /kagent/sessions/:id {name}.
func (ps *portalSession) renameSession(id, name string) error {
	status, raw, err := ps.kagentRequest(http.MethodPut, kagentSessionsPath+"/"+id, map[string]any{nameKey: name})
	if err != nil {
		return err
	}
	if status/100 != 2 {
		return fmt.Errorf("PUT %s/%s answered %d: %.300s", kagentSessionsPath, id, status, raw)
	}
	return nil
}

// deleteSession is DELETE /kagent/sessions/:id, then the read that must 404.
// After every turn the controller quiesces the runtime into a snapshot, and
// until that lifecycle work settles kagent refuses the delete with a 409
// naming it; the delete is sent again, as a client must, until it settles,
// bounded by the quiescence a turn is given.
func (ps *portalSession) deleteSession(id string) error {
	var status int
	var raw []byte
	var err error
	unsettled := 0
	var unsettledText string
	accepted := waitFor(int(portalQuiescentTimeout/pollInterval), pollInterval, func() bool {
		status, raw, err = ps.kagentRequest(http.MethodDelete, kagentSessionsPath+"/"+id, nil)
		if err == nil && status == http.StatusConflict && unsettledAnswer(string(raw)) {
			unsettled++
			unsettledText = string(raw)
			return false
		}
		return true
	})
	if err != nil {
		return err
	}
	if !accepted {
		return fmt.Errorf("DELETE %s/%s still answered %d after %s, the session's lifecycle work never settled — the owner is kagent-upstream: %.300s", kagentSessionsPath, id, status, portalQuiescentTimeout, raw)
	}
	if status/100 != 2 {
		return fmt.Errorf("DELETE %s/%s answered %d: %.300s", kagentSessionsPath, id, status, raw)
	}
	if unsettled > 0 {
		note("DELETE %s/%s answered 409 %d time(s) before the session's lifecycle work settled, last: %.200s", kagentSessionsPath, id, unsettled, unsettledText)
	}
	var last int
	gone := waitFor(int(portalSessionGoneTimeout/pollInterval), pollInterval, func() bool {
		last, _, err = ps.getSession(id)
		return err == nil && last == http.StatusNotFound
	})
	if err != nil {
		return err
	}
	if !gone {
		return fmt.Errorf("session %s still answers %d %s after the delete", id, last, portalSessionGoneTimeout)
	}
	return nil
}

// listTasks is GET /kagent/sessions/:id/tasks: the conversation's A2A tasks.
func (ps *portalSession) listTasks(id string) ([]a2aTask, error) {
	var out struct {
		Tasks []a2aTask `json:"tasks"`
	}
	status, raw, err := ps.kagentJSON(http.MethodGet, kagentSessionsPath+"/"+id+"/tasks", nil, &out)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("GET %s/%s/tasks answered %d: %.300s", kagentSessionsPath, id, status, raw)
	}
	return out.Tasks, nil
}

// streamTurn is POST /kagent/sessions/:id/messages/stream: one message,
// the frames folded into a streamedTurn as they arrive. onTask, when given,
// runs once the task frame names the turn (the Stop proof cancels there).
func (ps *portalSession) streamTurn(id string, agent portalAgentRef, text string, onTask func(taskID string)) (*streamedTurn, error) {
	body := agent.body()
	body["messageId"] = uuid.NewString()
	body["text"] = text
	turn := &streamedTurn{}
	started := time.Now()
	err := ps.kagentStream(kagentSessionsPath+"/"+id+"/messages/stream", body, func(f streamFrame) bool {
		named := turn.TaskID
		turn.absorb(f)
		if onTask != nil && named == "" && turn.TaskID != "" {
			onTask(turn.TaskID)
		}
		return true
	})
	turn.elapsed = time.Since(started)
	if err != nil {
		return turn, err
	}
	if turn.TaskID == "" {
		return turn, fmt.Errorf("the stream on session %s ended after %s without a task frame", id, turn.frameKinds())
	}
	return turn, nil
}

// answer is POST /kagent/sessions/:id/answer: the decision on the
// confirmation the named task is paused on. A 202 is the turn still running
// after the answer was accepted — fine, the tasks are polled after.
func (ps *portalSession) answer(id string, agent portalAgentRef, taskID, decision string) error {
	body := agent.body()
	body["messageId"] = uuid.NewString()
	body["taskId"] = taskID
	body["decision"] = decision
	status, raw, err := ps.kagentRequest(http.MethodPost, kagentSessionsPath+"/"+id+"/answer", body)
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusAccepted {
		return fmt.Errorf("POST %s/%s/answer for task %s answered %d: %.300s", kagentSessionsPath, id, taskID, status, raw)
	}
	return nil
}

// cancelTask is POST /kagent/sessions/:id/tasks/:taskId/cancel — the Stop —
// answering the task as the controller left it.
func (ps *portalSession) cancelTask(id, taskID string) (*a2aTask, error) {
	var task a2aTask
	status, raw, err := ps.kagentJSON(http.MethodPost, kagentSessionsPath+"/"+id+"/tasks/"+taskID+"/cancel", nil, &task)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("POST %s/%s/tasks/%s/cancel answered %d: %.300s", kagentSessionsPath, id, taskID, status, raw)
	}
	return &task, nil
}

// waitInstanceState polls the session until the instance reports one of the
// wanted states, bounded; the last state seen comes back either way.
func (ps *portalSession) waitInstanceState(id string, timeout time.Duration, want ...string) (string, bool, error) {
	var last string
	var err error
	reached := waitFor(int(timeout/pollInterval), pollInterval, func() bool {
		var status int
		var inst *portalInstance
		status, inst, err = ps.getSession(id)
		if err != nil || status != http.StatusOK {
			return false
		}
		last = inst.State
		return slices.Contains(want, last)
	})
	return last, reached, err
}

// waitTaskSettled polls the session's tasks until the named task is out of
// the working states (completed, failed, canceled, or paused for input),
// bounded, and returns it.
func (ps *portalSession) waitTaskSettled(id, taskID string, timeout time.Duration) (*a2aTask, error) {
	var found *a2aTask
	var err error
	settled := waitFor(int(timeout/pollInterval), pollInterval, func() bool {
		var tasks []a2aTask
		tasks, err = ps.listTasks(id)
		if err != nil {
			return false
		}
		found = nil
		for i := range tasks {
			if tasks[i].ID == taskID {
				found = &tasks[i]
			}
		}
		return found != nil && found.Status.State != taskStateWorking && found.Status.State != "TASK_STATE_SUBMITTED" && found.Status.State != ""
	})
	if err != nil {
		return nil, err
	}
	if !settled {
		state := "not listed"
		if found != nil {
			state = found.Status.State
		}
		return found, fmt.Errorf("task %s of session %s did not settle within %s (last %s)", taskID, id, timeout, state)
	}
	return found, nil
}

// musterAttributedTurn checks muster's audit log for the person's forwarded
// token being accepted since the turn began — the agent's own tool call
// reaching muster as the person. No portal call touches muster during a turn
// (the kagent routes go to the controller), so the window is the agent's.
func musterAttributedTurn(email string, since time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	logs, err := podLogs(ctx, platformNamespace, "deploy/"+componentMuster, componentMuster, since+5*time.Second)
	if err != nil {
		return fmt.Errorf("reading muster's log: %w", err)
	}
	if loggedAcceptedToken(logs, email) {
		return nil
	}
	return fmt.Errorf("muster logged no %s audit event for %s during the turn — the agent's tool call did not reach muster as the person", musterTokenAcceptedLog, email)
}

// loggedAcceptedToken reports whether a forwarded_id_token_accepted audit
// event in logs names the person. mcp-oauth records the email as email_hash,
// the first 16 hex digits of its SHA-256 (mcp-oauth docs/security.md).
func loggedAcceptedToken(logs, email string) bool {
	sum := sha256.Sum256([]byte(email))
	field := `"email_hash":"` + hex.EncodeToString(sum[:])[:16] + `"`
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, musterTokenAcceptedLog) && strings.Contains(line, field) {
			return true
		}
	}
	return false
}

// ensureMCPKubernetesSignIn is the portal's Sign in for the lab's
// mcp-kubernetes while the person's server list shows it Auth Required: an
// agent calls it with the person's own sign-in (grantScope subject), so
// without one the first turn ends asking for it. The sign-in is walked
// headlessly, as the person's browser would.
func (ps *portalSession) ensureMCPKubernetesSignIn() error {
	server := ps.cfg.MCPServerName()
	status, payload, err := ps.musterGet("/servers" + installationQuery)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("muster /servers answered %d: %.200v", status, payload)
	}
	state := musterServerState(payload, server)
	if state != mcpServerStateAuthRequired {
		return nil
	}
	step("The portal's Sign in for %s as %s, completed headlessly: the agent's tool calls go out on the person's sign-in", server, ps.user.Email)
	challenge, err := signInChallengeViaPortal(ps, server)
	if errors.Is(err, errAlreadySignedIn) {
		// The server list judges the portal's own session; the person's
		// subject-scoped grant from an earlier sign-in serves the agent.
		note("%s already holds a grant for %s (the server list showed %s for this session)", ps.user.Email, server, state)
		return nil
	}
	if err != nil {
		return err
	}
	if err := completeSignIn(challenge, ps.user); err != nil {
		return fmt.Errorf("signing %s in to %s: %w", ps.user.Email, server, err)
	}
	note("%s signed in to %s through the portal", ps.user.Email, server)
	return nil
}

// musterServerState is the state the portal's muster server list gives
// server; "" when the list does not name it.
func musterServerState(payload any, server string) string {
	servers, _ := unwrapKey(payload, "mcpServers").([]any)
	for _, s := range servers {
		if m, ok := s.(map[string]any); ok && m[nameKey] == server {
			state, _ := m["state"].(string)
			return state
		}
	}
	return ""
}

// codeword is the fact turn one tells and turn two must recall: a word the
// model cannot guess, readable in the notes.
func codeword() string {
	return "amber-" + strings.ToLower(rand.Text()[:6])
}

// proveChat drives the Sessions pages for the primary user on the agent, and
// the boundary for the others: the installation is offered, the identity
// probe names the person, a session is started through agent-manager's
// start_session with its first message (agent-manager logs the start), that
// turn completes and the agent's tool call is attributed to the person by
// muster, the instance suspends after the turn and the next message, streamed,
// resumes the conversation with its context, rename and the tasks/states/usage reads work, another user
// sees none of it, and the delete leaves nothing. Returns the verdict lines.
func proveChat(primary *portalSession, others []*portalSession, agent portalAgentRef) ([]string, error) {
	var verdicts []string
	email := primary.user.Email

	step("The Sessions pages as %s: the installation is offered and the identity probe names the person", email)
	var installations struct {
		Installations []portalInstallation `json:"installations"`
	}
	if status, raw, err := primary.kagentJSON(http.MethodGet, kagentInstallationsPath, nil, &installations); err != nil || status != http.StatusOK {
		return nil, fmt.Errorf("GET %s answered %d %v: %.300s", kagentInstallationsPath, status, err, raw)
	}
	idx := slices.IndexFunc(installations.Installations, func(i portalInstallation) bool { return i.Name == platformRelease })
	if idx < 0 {
		return nil, fmt.Errorf("GET %s does not offer installation %s: %+v", kagentInstallationsPath, platformRelease, installations.Installations)
	}
	if reachable := installations.Installations[idx].Reachable; reachable == false {
		return nil, fmt.Errorf("the portal reports installation %s not reachable from where it runs (%s) — the controller route is not what the portal expects", platformRelease, installations.Installations[idx].Reason)
	}
	var me map[string]any
	if status, raw, err := primary.kagentJSON(http.MethodGet, kagentMePath, nil, &me); err != nil || status != http.StatusOK {
		return nil, fmt.Errorf("GET %s answered %d %v: %.300s", kagentMePath, status, err, raw)
	}
	if !slices.Contains(collectStrings(me, "email"), email) && !slices.Contains(collectStrings(me, "sub"), email) {
		return nil, fmt.Errorf("GET %s resolved %v, not the person %s — the controller attributes the call to someone else", kagentMePath, me, email)
	}
	note("installation %s reachable=%v; %s resolves to %s", platformRelease, installations.Installations[idx].Reachable, kagentMePath, email)

	if err := primary.ensureMCPKubernetesSignIn(); err != nil {
		return nil, err
	}

	word := codeword()
	firstMessage := fmt.Sprintf("The codeword of this conversation is %s. %s", word, portalToolPrompt)
	step("A session on %s/%s is started through %s%s with the first message, and its first turn's tool call reaches muster as %s", agent.Namespace, agent.Name, agentManagerToolPrefix, startSessionTool, email)
	started := time.Now()
	instance, taskID, err := primary.startSession(agent, portalSessionName, uuid.NewString(), firstMessage)
	if err != nil {
		return nil, err
	}
	sessionID := instance.ID
	defer func() {
		if status, _, err := primary.getSession(sessionID); err == nil && status != http.StatusNotFound {
			if err := primary.deleteSession(sessionID); err != nil {
				note("cleanup: %v", err)
			}
		}
	}()
	if instance.Creator != email {
		return nil, fmt.Errorf("the instance's creator is %q, not the person %s", instance.Creator, email)
	}
	if bound := instance.agent(); bound != agent {
		return nil, fmt.Errorf("the instance binds %s/%s, not %s/%s", bound.Namespace, bound.Name, agent.Namespace, agent.Name)
	}
	logLine, err := agentManagerStarted(sessionID, time.Since(started))
	if err != nil {
		return nil, err
	}
	turn1, err := primary.waitTaskSettled(sessionID, taskID, portalTurnTimeout)
	if err != nil {
		return nil, err
	}
	reply := taskReplyText(turn1)
	if turn1.Status.State != taskStateCompleted {
		note("the first turn ended %s (%s) — one retry over the stream, a cold worker's ResumeActor deadline is not retried by Substrate", turn1.Status.State, excerpt(reply, 200))
		retried, err := primary.streamTurn(sessionID, agent, firstMessage, nil)
		if err != nil {
			return nil, err
		}
		if retried.finalState() != taskStateCompleted {
			return nil, fmt.Errorf("turn 1 ended %q after %s (error %q): %s", retried.finalState(), retried.frameKinds(), retried.Error, excerpt(retried.reply(), 200))
		}
		reply = retried.reply()
	}
	if reply == "" {
		return nil, fmt.Errorf("turn 1 (task %s) completed without a reply text", turn1.ID)
	}
	if err := musterAttributedTurn(email, time.Since(started)); err != nil {
		return nil, err
	}
	mine, err := primary.listSessions()
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(mine, func(i portalInstance) bool { return i.ID == sessionID }) {
		return nil, fmt.Errorf("GET %s for %s does not list the session %s just started", kagentSessionsPath, email, sessionID)
	}
	note("session %s (creator %s, title %q); task %s %s, reply %q; agent-manager: %s; muster: %s for %s; listed among %d of %s's", sessionID, instance.Creator, instance.Name, turn1.ID, turn1.Status.State, excerpt(reply, 80), excerpt(logLine, 300), musterTokenAcceptedLog, email, len(mine), email)
	verdicts = append(verdicts, fmt.Sprintf("PASS: POST /api/muster/call %s%s starts the person's Session (%s, creator %s) with its first message, agent-manager logs \"session started\" for it, the turn completes and muster attributes the agent's tool call to %s (%s)", agentManagerToolPrefix, startSessionTool, sessionID, email, email, musterTokenAcceptedLog))

	// The gateway gives the worker back at the end of every turn — the
	// runtime is quiesced into a snapshot — while the instance's logical
	// state stays READY; SUSPENDED is the explicit suspend. Either is the
	// quiescent instance the next turn resumes from.
	step("The instance is quiescent after the turn (its runtime a snapshot), then turn 2 resumes the conversation from it")
	state, quiescent, err := primary.waitInstanceState(sessionID, portalQuiescentTimeout, instanceStateReady, instanceStateSuspended)
	if err != nil {
		return nil, err
	}
	if !quiescent {
		return nil, fmt.Errorf("the instance %s is still %s %s after turn 1 completed — a quiescent instance reads %s (its runtime a snapshot) or %s; check `kubectl -n %s logs deploy/kagent-controller`", sessionID, state, portalQuiescentTimeout, instanceStateReady, instanceStateSuspended, kagentNamespace)
	}
	turn2, err := primary.streamTurn(sessionID, agent, portalRecallPrompt, nil)
	if err != nil {
		return nil, err
	}
	if turn2.finalState() != taskStateCompleted {
		return nil, fmt.Errorf("turn 2 ended %q after %s (error %q): %s", turn2.finalState(), turn2.frameKinds(), turn2.Error, excerpt(turn2.reply(), 200))
	}
	if !strings.Contains(turn2.reply(), word) {
		return nil, fmt.Errorf("turn 2 answered %q — the codeword %s of turn 1 is not in it: the resumed instance lost its context", excerpt(turn2.reply(), 200), word)
	}
	note("instance %s after turn 1; turn 2 (%s) recalled %q", state, turn2.elapsed.Round(time.Second), word)
	verdicts = append(verdicts, fmt.Sprintf("PASS: the instance was %s after turn 1 and turn 2 resumed the conversation intact (the codeword %s recalled)", state, word))

	step("Rename, the conversation's tasks, the derived states and usage")
	if err := primary.renameSession(sessionID, portalSessionRenamed); err != nil {
		return nil, err
	}
	status, renamed, err := primary.getSession(sessionID)
	if err != nil || status != http.StatusOK {
		return nil, fmt.Errorf("GET %s/%s after the rename: %d %v", kagentSessionsPath, sessionID, status, err)
	}
	if renamed.Name != portalSessionRenamed {
		return nil, fmt.Errorf("the session is titled %q after the rename, wanted %q", renamed.Name, portalSessionRenamed)
	}
	tasks, err := primary.listTasks(sessionID)
	if err != nil {
		return nil, err
	}
	completed := 0
	for _, t := range tasks {
		if t.Status.State == taskStateCompleted {
			completed++
		}
	}
	if completed < 2 {
		return nil, fmt.Errorf("GET %s/%s/tasks lists %d completed tasks after two turns", kagentSessionsPath, sessionID, completed)
	}
	for _, path := range []string{kagentSessionStatesPath, kagentSessionUsagePath} {
		if status, raw, err := primary.kagentRequest(http.MethodGet, path, nil); err != nil || status != http.StatusOK {
			return nil, fmt.Errorf("GET %s answered %d %v: %.300s", path, status, err, raw)
		}
	}
	note("renamed to %q; %d tasks (%d completed); %s and %s answer 200", renamed.Name, len(tasks), completed, kagentSessionStatesPath, kagentSessionUsagePath)
	verdicts = append(verdicts, fmt.Sprintf("PASS: rename (PUT), the tasks list (%d completed turns), session-states and session-usage read as the person", completed))

	for _, other := range others {
		step("%s sees none of it", other.user.Email)
		theirs, err := other.listSessions()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", other.user.Email, err)
		}
		if slices.ContainsFunc(theirs, func(i portalInstance) bool { return i.ID == sessionID }) {
			return nil, fmt.Errorf("GET %s for %s lists %s's session %s — sessions are not scoped to their creator", kagentSessionsPath, other.user.Email, email, sessionID)
		}
		if status, _, err := other.getSession(sessionID); err != nil || status != http.StatusNotFound {
			return nil, fmt.Errorf("GET %s/%s as %s answered %d %v, wanted 404 (another person's session reads as absent)", kagentSessionsPath, sessionID, other.user.Email, status, err)
		}
		note("%s: %d own sessions, %s not among them; GET → 404", other.user.Email, len(theirs), sessionID)
		verdicts = append(verdicts, fmt.Sprintf("PASS: %s does not see %s's session (not listed, GET → 404)", other.user.Email, email))
	}

	step("Delete leaves nothing")
	if err := primary.deleteSession(sessionID); err != nil {
		return nil, err
	}
	mine, err = primary.listSessions()
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(mine, func(i portalInstance) bool { return i.ID == sessionID }) {
		return nil, fmt.Errorf("GET %s still lists %s after the delete", kagentSessionsPath, sessionID)
	}
	note("session %s deleted: GET → 404, not listed", sessionID)
	verdicts = append(verdicts, fmt.Sprintf("PASS: DELETE %s/:id removes the session (GET → 404, unlisted)", kagentSessionsPath))
	return verdicts, nil
}

// proveHITLAndStop drives the two interruption paths of the session page on
// an agent whose muster binding requires approval: a tool call pauses the
// task (input-required, a tool_approval_request under the HITL extension),
// the answer route approves it naming the task, rounds until the turn
// completes; then Stop — a long turn cancelled server-side from the task the
// stream named — and a following turn that completes. The session is the
// proof's and deleted on every path.
func proveHITLAndStop(primary *portalSession, agent portalAgentRef) ([]string, error) {
	var verdicts []string
	step("HITL on %s: a session, a tool prompt that pauses on approval, the answer through …/answer", agent.Name)
	// The session starts as the portal starts it, on a turn that needs no
	// approval; the paused tool call is the next turn, streamed with the HITL
	// extension the session page requests.
	instance, taskID, err := primary.startSession(agent, portalSessionName+" hitl", uuid.NewString(), portalPongPrompt)
	if err != nil {
		return nil, err
	}
	sessionID := instance.ID
	defer func() {
		if err := primary.deleteSession(sessionID); err != nil {
			note("cleanup: %v", err)
		}
	}()
	if _, err := primary.waitTaskSettled(sessionID, taskID, portalTurnTimeout); err != nil {
		return nil, err
	}
	turn, err := primary.streamTurn(sessionID, agent, portalToolPrompt, nil)
	if err != nil {
		note("the first turn failed (%s) — one retry, a cold worker's ResumeActor deadline is not retried by Substrate", excerpt(err.Error(), 200))
		if turn, err = primary.streamTurn(sessionID, agent, portalToolPrompt, nil); err != nil {
			return nil, err
		}
	}
	if turn.finalState() != taskStateInputRequired {
		return nil, fmt.Errorf("the tool prompt on %s ended %q after %s, wanted %s — the binding did not pause the tool call for approval: %s", agent.Name, turn.finalState(), turn.frameKinds(), taskStateInputRequired, excerpt(turn.reply(), 200))
	}
	task, err := primary.waitTaskSettled(sessionID, turn.TaskID, kubeReadTimeout)
	if err != nil {
		return nil, err
	}
	task, approved, err := approveUntilSettled(task, hitlApprover{
		approve: func(taskID string) error { return primary.answer(sessionID, agent, taskID, hitlDecisionApprove) },
		settle: func(taskID string, timeout time.Duration) (*a2aTask, error) {
			return primary.waitTaskSettled(sessionID, taskID, timeout)
		},
		now: time.Now,
	}, portalHITLTimeout)
	if err != nil {
		return nil, err
	}
	note("task %s paused on %s; approved %d round(s) (%s) through …/answer; completed: %q", task.ID, hitlToolApprovalType, len(approved), approvalRounds(approved), excerpt(taskReplyText(task), 80))
	verdicts = append(verdicts, fmt.Sprintf("PASS: HITL — the tool call pauses the task (%s, %s) and POST %s/:id/answer approving it (%d round(s): %s) resumes the same task to %s", taskStateInputRequired, hitlToolApprovalType, kagentSessionsPath, len(approved), approvalRounds(approved), taskStateCompleted))

	step("Stop: a long turn cancelled server-side from the task the stream named, then a following turn completes")
	var cancelled *a2aTask
	var cancelErr error
	turn, err = primary.streamTurn(sessionID, agent, portalStopPrompt, func(taskID string) {
		cancelled, cancelErr = primary.cancelTask(sessionID, taskID)
	})
	if err != nil {
		return nil, err
	}
	if cancelErr != nil {
		return nil, cancelErr
	}
	settled, err := primary.waitTaskSettled(sessionID, turn.TaskID, portalStopSettleTimeout)
	if err != nil {
		return nil, err
	}
	if settled.Status.State != taskStateCanceled {
		return nil, fmt.Errorf("task %s is %s after the cancel (the cancel answered %s; the stream ended after %s), wanted %s", turn.TaskID, settled.Status.State, cancelled.Status.State, turn.frameKinds(), taskStateCanceled)
	}
	after, err := primary.streamTurn(sessionID, agent, portalPongPrompt, nil)
	if err != nil {
		return nil, err
	}
	if after.finalState() != taskStateCompleted || !strings.Contains(strings.ToLower(after.reply()), "pong") {
		return nil, fmt.Errorf("the turn after the Stop ended %q after %s with %q, wanted a completed pong", after.finalState(), after.frameKinds(), excerpt(after.reply(), 80))
	}
	note("task %s cancelled (the cancel answered %s, the task settled %s; the stream ended after %s); the next turn completed with %q", turn.TaskID, cancelled.Status.State, settled.Status.State, turn.frameKinds(), excerpt(after.reply(), 40))
	verdicts = append(verdicts, fmt.Sprintf("PASS: Stop — POST %s/:id/tasks/:taskId/cancel leaves the task %s and the session takes the next turn", kagentSessionsPath, taskStateCanceled))
	return verdicts, nil
}

// hitlApprover is what the approval loop does to a paused task: approve the
// tools it asks for, wait until it settles again, and read the clock.
type hitlApprover struct {
	approve func(taskID string) error
	settle  func(taskID string, timeout time.Duration) (*a2aTask, error)
	now     func() time.Time
}

// approveUntilSettled approves a paused task until it leaves input-required,
// however many approval-gated calls the model chains, within timeout. It
// returns the settled task and the tools approved per round; it fails unless
// the task completes, naming every round with its tools.
func approveUntilSettled(task *a2aTask, a hitlApprover, timeout time.Duration) (*a2aTask, [][]string, error) {
	deadline := a.now().Add(timeout)
	var approved [][]string
	for task.Status.State == taskStateInputRequired {
		req := hitlRequestOf(task)
		if req == nil || req.Type != hitlToolApprovalType || len(req.Tools) == 0 {
			return nil, approved, fmt.Errorf("task %s is paused (%s) but carries no %s under %s after %d approval round(s) (%s): %+v", task.ID, task.Status.State, hitlToolApprovalType, hitlExtensionURI, len(approved), approvalRounds(approved), task.Status.Message)
		}
		remaining := deadline.Sub(a.now())
		if remaining <= 0 {
			return nil, approved, fmt.Errorf("task %s still asks for approval of %s after %s and %d approval round(s) (%s)", task.ID, strings.Join(req.Tools, "+"), timeout, len(approved), approvalRounds(approved))
		}
		approved = append(approved, req.Tools)
		if err := a.approve(task.ID); err != nil {
			return nil, approved, fmt.Errorf("approving round %d of task %s (%s): %w", len(approved), task.ID, approvalRounds(approved), err)
		}
		next, err := a.settle(task.ID, min(remaining, portalHITLResumeTimeout))
		if err != nil {
			return nil, approved, fmt.Errorf("task %s after approval round %d (%s): %w", task.ID, len(approved), approvalRounds(approved), err)
		}
		task = next
	}
	if task.Status.State != taskStateCompleted {
		return nil, approved, fmt.Errorf("task %s ended %s after %d approval round(s) (%s): %s", task.ID, task.Status.State, len(approved), approvalRounds(approved), excerpt(taskReplyText(task), 200))
	}
	return task, approved, nil
}

// approvalRounds names every approval round with its tools:
// "round 1: filter_tools; round 2: call_tool+call_tool".
func approvalRounds(approved [][]string) string {
	if len(approved) == 0 {
		return "no rounds"
	}
	rounds := make([]string, len(approved))
	for i, tools := range approved {
		rounds[i] = fmt.Sprintf("round %d: %s", i+1, strings.Join(tools, "+"))
	}
	return strings.Join(rounds, "; ")
}

// taskReplyText is the text of a task's last agent message: its status
// message when it carries text, else the last artifact's.
func taskReplyText(task *a2aTask) string {
	if task.Status.Message != nil {
		if text := wireText(task.Status.Message.Parts); text != "" {
			return text
		}
	}
	for i := len(task.Artifacts) - 1; i >= 0; i-- {
		if text := wireText(task.Artifacts[i].Parts); text != "" {
			return text
		}
	}
	return ""
}
