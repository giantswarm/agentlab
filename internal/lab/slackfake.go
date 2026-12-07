package lab

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/giantswarm/agentlab/internal/config"
)

// The Slack side of the Swarmgeist proof, headless.
//
// klaus-gateway's only channel is Slack, and the gateway ships what a proof
// of it needs without a workspace: its Web API client takes a base URL
// (`--slack-api-base`, KLAUS_GATEWAY_SLACK_API_BASE), and in events mode it
// takes Events API callbacks and Block Kit clicks signed with the configured
// signing secret. fakeSlack is that Web API for one run: it answers who the
// bot and the people are (auth.test, users.info), acknowledges every other
// call the way Slack does ({"ok":true,slackKeyTS:…}), and keeps what the gateway
// posted, streamed, rewrote and deleted per thread, so the proof reads the
// thread the way a person in the channel would see it. slackDriver is the
// workspace's other half: it signs and posts the messages and the button
// clicks a person would make.
//
// Where the fake runs follows who calls it. A gateway on this host alone (the
// component off) calls an in-process fake on loopback. The meta chart's
// component calls it from a pod, and a pod reaches a service on this host
// only through the host's firewall — a default-deny one drops that traffic —
// so then the fake runs as a container on the kind network, the proof's own
// binary (`agentlab slack-fake`) in the lab's probe image: pods reach it
// container to container, this host through a port published on loopback,
// and the proof reads the recorded threads back over HTTP.

// The fake workspace's names: the team, the bot user the gateway learns from
// auth.test (Slack ids are upper-case alphanumerics; the gateway parses
// mentions as <@U…>), its name, and the prefix of the proof's people.
const (
	slackFakeTeam    = "TAGENTLAB"
	slackFakeBotUser = "UAGENTLABBOT"
	slackFakeBotName = "agentlab-swarmgeist"
	slackUserPrefix  = "UAGENTLABTEST"
	// slackAPIPath is where the fake serves the Web API: the gateway joins
	// the base and the method with a slash and trims nothing.
	slackAPIPath = "/api"
	// slackResponsePath receives what the gateway posts to an interaction's
	// response_url.
	slackResponsePath = "/response"
	// slackHealthPath answers "ok": what the pre-flight from a pod fetches.
	slackHealthPath = "/healthz"
	// slackThreadPath reads one recorded thread back (?channel=&ts=), for
	// the proof when the fake runs in a container.
	slackThreadPath = "/state/thread"
	// slackViewsPath reads the opened and redrawn modals back, likewise.
	slackViewsPath = "/state/views"
	// slackResponsesPath reads the bodies posted to response_url back,
	// likewise.
	slackResponsesPath = "/state/responses"
)

// slackWorkspace is the fake Slack of one run as the proof uses it: the Web
// API base a gateway on this host calls, the threads and modals the fake
// recorded, the private answers posted to an interaction's response_url,
// fresh timestamps for the people's messages, and its end.
type slackWorkspace interface {
	baseURL() string
	thread(channel, threadTS string) []slackMessage
	openedViews() []map[string]any
	responses() []string
	nextTS() string
	close()
}

// The Web API methods the fake keeps a thread of, by name.
const (
	slackPostMessage   = "chat.postMessage"
	slackPostEphemeral = "chat.postEphemeral"
	slackUpdate        = "chat.update"
	slackDelete        = "chat.delete"
	slackStartStream   = "chat.startStream"
	slackAppendStream  = "chat.appendStream"
	slackStopStream    = "chat.stopStream"
	slackAuthTest      = "auth.test"
	slackUsersInfo     = "users.info"
	slackUsersByEmail  = "users.lookupByEmail"
	slackUserGroups    = "usergroups.list"
	slackViewsOpen     = "views.open"
	slackViewsUpdate   = "views.update"
	slackReplies       = "conversations.replies"
)

// The fields of Slack's payloads the fake and the driver read and write, and
// the block and chunk types among their values, named once.
const (
	slackKeyChannel    = "channel"
	slackKeyThreadTS   = "thread_ts"
	slackKeyTS         = "ts"
	slackKeyText       = "text"
	slackKeyBlocks     = "blocks"
	slackKeyChunks     = "chunks"
	slackKeyUser       = "user"
	slackKeyTeamID     = "team_id"
	slackKeyActionID   = "action_id"
	slackKeyElements   = "elements"
	slackKeyValue      = "value"
	slackKeyURL        = "url"
	slackKeyMessage    = "message"
	slackKeyChanType   = "channel_type"
	slackKeyParentUser = "parent_user_id"
	slackKeyEventTS    = "event_ts"
	slackKeyState      = "state"
	slackKeyTeam       = "team"
	slackMrkdwn        = "mrkdwn"
	slackMarkdownChunk = "markdown_text"
	slackBlockActions  = "actions"
	slackBlockSection  = "section"
	slackBlockHeader   = "header"
	slackBlockContext  = "context"
	slackBlockMarkdown = "markdown"
	slackBlockRichText = "rich_text"
	slackPlainText     = "plain_text"
	slackButton        = "button"
	slackStaticSelect  = "static_select"
	// slackSelectedOption is a select's pick in an action or a view's state.
	slackSelectedOption = "selected_option"
	slackPlainTextInput = "plain_text_input"
	// The keys of a modal (a view) and of its blocks.
	slackKeyView       = "view"
	slackKeyCallbackID = "callback_id"
	slackKeyBlockID    = "block_id"
	slackKeyOptions    = "options"
	slackKeyTriggerID  = "trigger_id"
	// slackKeyResponseURL is where an interaction's private answers go.
	slackKeyResponseURL = "response_url"
	slackKeyElement     = "element"
)

// The gateway's Block Kit action ids and texts the proof reads.
const (
	slackActionApprove = "hitl_approve"
	slackActionDeny    = "hitl_deny"
	slackActionSignIn  = "obo_sign_in"
	// slackRosterTitle is the header of the roster `@bot agents` posts.
	slackRosterTitle = "Agents"
	// slackActionAgentSelect is a roster row's Select button: its value is
	// the agent's ref, and it opens the agent picker with that agent
	// preselected.
	slackActionAgentSelect = "agent_select"
	// slackNotRunnable is the refusal of an agent that exists but cannot
	// start a conversation (the reason follows it).
	slackNotRunnable = "cannot start a conversation right now"
	slackNotStarted  = "Nothing was started"
	slackStopped     = "Stopped."
	// slackRestartPromise is the restart notice's promise that the turn left
	// running is posted in the thread when it is done; slackReplyToGetIt the
	// note of a restarted gateway that gave up on keeping it.
	slackRestartPromise = "it is posted here when it is done"
	slackReplyToGetIt   = "Reply in this thread to get it"
	slackApprovedBy     = "Approved by <@"
	slackDeniedBy       = "Denied by <@"
	// slackStopWord is the thread reply that stops a running turn.
	slackStopWord = "stop"
	// slackAgentsWord lists the agents, a row per agent with its Select
	// button.
	slackAgentsWord = "agents"
)

// The agent picker the gateway opens (views.open): its callback, and the
// blocks and actions of its agent select and question box, as a submission
// reports them in state.values.
const (
	slackPickerCallback       = "ask_agent"
	slackPickerAgentBlock     = "ask_agent_agent"
	slackPickerAgentAction    = "agent"
	slackPickerQuestionBlock  = "ask_agent_question"
	slackPickerQuestionAction = "question"
	// slackPickerWorkspaceBlock prefixes the optional Workspace input's
	// block_id (a revision follows it); a submission that leaves it empty
	// picks No workspace.
	slackPickerWorkspaceBlock  = "ask_agent_workspace"
	slackPickerWorkspaceAction = "workspace"
)

// The "Ask an agent here" message shortcut: invoked on a message, it opens the
// agent picker for that message's thread, whose submission opens the
// conversation there — with the slash command the only way a conversation
// opens (klaus-gateway 4.13.0 and later answer a mention outside one with the
// help). A person with no link is told to sign in first with `@bot login`.
const (
	slackShortcutAskAgent = "ask_agent_here"
	slackLoginWord        = "login"
	slackSignInFirst      = "sign in first"
)

// slackMessage is one message of a fake thread as it stands: posted,
// streamed into, rewritten, or deleted.
type slackMessage struct {
	TS       string
	Channel  string
	ThreadTS string
	Method   string
	// Recipient is the one person an ephemeral message is shown to.
	Recipient string
	// Text is the message's text, or for a streamed message the prose of
	// every markdown chunk in order.
	Text     string
	Blocks   []map[string]any
	Username string
	IconURL  string
	Deleted  bool
}

// streamed reports a message the gateway streamed (chat.startStream).
func (m slackMessage) streamed() bool { return m.Method == slackStartStream }

// action returns the Block Kit button with the action id, if the message
// carries one: in an actions block, or as a section's accessory.
func (m slackMessage) action(id string) (map[string]any, bool) {
	buttons := m.actions(id)
	if len(buttons) == 0 {
		return nil, false
	}
	return buttons[0], true
}

// actions returns every Block Kit button of the message with the action id,
// in block order: a roster carries one Select button per row.
func (m slackMessage) actions(id string) []map[string]any {
	var buttons []map[string]any
	for _, block := range m.Blocks {
		if acc, ok := block["accessory"].(map[string]any); ok && acc[slackKeyActionID] == id {
			buttons = append(buttons, acc)
		}
		elements, _ := block[slackKeyElements].([]any)
		for _, e := range elements {
			if el, ok := e.(map[string]any); ok && el[slackKeyActionID] == id {
				buttons = append(buttons, el)
			}
		}
	}
	return buttons
}

// fakeSlack is the Slack Web API of one proof run.
type fakeSlack struct {
	listener net.Listener
	server   *http.Server
	// emails is what users.info answers per Slack user id.
	emails map[string]string
	// groups are the user groups usergroups.list answers: handle -> user ids.
	groups map[string][]string

	mu       sync.Mutex
	seq      int
	messages []*slackMessage
	byTS     map[string]*slackMessage
	calls    map[string]int
	// posted are the bodies posted to response_url.
	posted []string
	// views are the modals views.open and views.update were asked for, in
	// order: an update is the modal as the gateway redrew it.
	views []map[string]any
}

// startFakeSlack serves the fake Web API on addr (host:port; port 0 picks
// one). emails maps the proof's Slack user ids to what users.info answers,
// groups the user groups' handles to their members' ids.
func startFakeSlack(addr string, emails map[string]string, groups map[string][]string) (*fakeSlack, error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("the fake Slack Web API cannot listen on %s: %w", addr, err)
	}
	f := &fakeSlack{listener: l, emails: emails, groups: groups, byTS: map[string]*slackMessage{}, calls: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+slackAPIPath+"/{method}", f.serveAPI)
	mux.HandleFunc("POST "+slackResponsePath, f.serveResponse)
	mux.HandleFunc("GET "+slackHealthPath, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("GET "+slackThreadPath, func(w http.ResponseWriter, r *http.Request) {
		writeSlackJSON(w, f.thread(r.URL.Query().Get(slackKeyChannel), r.URL.Query().Get(slackKeyTS)))
	})
	mux.HandleFunc("GET "+slackViewsPath, func(w http.ResponseWriter, _ *http.Request) { writeSlackJSON(w, f.openedViews()) })
	mux.HandleFunc("GET "+slackResponsesPath, func(w http.ResponseWriter, _ *http.Request) { writeSlackJSON(w, f.responses()) })
	f.server = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = f.server.Serve(l) }()
	return f, nil
}

// baseURL is the Web API base as a gateway on the host dials it.
func (f *fakeSlack) baseURL() string { return "http://" + f.listener.Addr().String() + slackAPIPath }

// close stops the fake.
func (f *fakeSlack) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = f.server.Shutdown(ctx)
}

// nextTS is a fresh Slack timestamp: the current second and a run-wide
// sequence, so every message — the gateway's and the proof's own — has a
// distinct, increasing ts near now (the gateway drops stale events when told
// to, and dedups by channel and ts).
func (f *fakeSlack) nextTS() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nextTSLocked()
}

func (f *fakeSlack) nextTSLocked() string {
	f.seq++
	return fmt.Sprintf("%d.%06d", time.Now().Unix(), f.seq%1_000_000)
}

// callCount is how many times the gateway called a method.
func (f *fakeSlack) callCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

// thread is the thread's live messages (deleted ones left out) in post
// order: the root's replies the gateway posted, ephemeral ones included.
func (f *fakeSlack) thread(channel, threadTS string) []slackMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []slackMessage
	for _, m := range f.messages {
		if m.Channel == channel && m.ThreadTS == threadTS && !m.Deleted {
			out = append(out, *m)
		}
	}
	return out
}

// waitThread polls the thread until pred holds and returns its messages;
// on the deadline it returns them with false.
func waitThread(ws slackWorkspace, channel, threadTS string, timeout time.Duration, pred func([]slackMessage) bool) ([]slackMessage, bool) {
	var msgs []slackMessage
	ok := waitFor(int(timeout/(250*time.Millisecond))+1, 250*time.Millisecond, func() bool {
		msgs = ws.thread(channel, threadTS)
		return pred(msgs)
	})
	return msgs, ok
}

// ServeFakeSlack serves the fake Slack Web API on addr until ctx ends:
// `agentlab slack-fake`, what the proof runs in a container on the kind
// network. emails are the people's `<slack user id>=<e-mail>` pairs
// users.info answers, groups the user groups' `<handle>=<id>,<id>…`
// usergroups.list answers.
func ServeFakeSlack(ctx context.Context, addr string, emails, groups []string) error {
	people := make(map[string]string, len(emails))
	for _, pair := range emails {
		id, email, ok := strings.Cut(pair, "=")
		if !ok || id == "" {
			return fmt.Errorf("--email %q is not <slack user id>=<e-mail>", pair)
		}
		people[id] = email
	}
	members := make(map[string][]string, len(groups))
	for _, pair := range groups {
		handle, ids, ok := strings.Cut(pair, "=")
		if !ok || handle == "" {
			return fmt.Errorf("--group %q is not <handle>=<slack user id>,…", pair)
		}
		members[handle] = strings.Split(ids, ",")
	}
	f, err := startFakeSlack(addr, people, members)
	if err != nil {
		return err
	}
	fmt.Printf("fake Slack Web API on %s (%d people)\n", f.listener.Addr(), len(people))
	<-ctx.Done()
	f.close()
	return nil
}

// --- the fake in a container on the kind network -----------------------------

// slackFakeCommand is the command the container runs.
const slackFakeCommand = "slack-fake"

// slackFakeContainer is the fake running as a container on the kind network
// (fakecontainer.go). The people's message timestamps are made here, in the
// upper half of the microsecond field, so they never meet the ones the fake
// gives the gateway's messages.
type slackFakeContainer struct {
	*fakeContainer

	mu  sync.Mutex
	seq int
}

func (c *slackFakeContainer) baseURL() string { return c.hostURL + slackAPIPath }

func (c *slackFakeContainer) nextTS() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	return fmt.Sprintf("%d.%06d", time.Now().Unix(), 500_000+c.seq%500_000)
}

// thread reads the recorded thread back; a failed read is an empty thread,
// which every wait on it outlasts or reports.
func (c *slackFakeContainer) thread(channel, threadTS string) []slackMessage {
	q := url.Values{slackKeyChannel: {channel}, slackKeyTS: {threadTS}}
	var msgs []slackMessage
	c.read(slackThreadPath+"?"+q.Encode(), &msgs)
	return msgs
}

// openedViews reads the opened and redrawn modals back; a failed read is none.
func (c *slackFakeContainer) openedViews() []map[string]any {
	var views []map[string]any
	c.read(slackViewsPath, &views)
	return views
}

// responses reads the response_url bodies back; a failed read is none.
func (c *slackFakeContainer) responses() []string {
	var bodies []string
	c.read(slackResponsesPath, &bodies)
	return bodies
}

// read decodes what the fake serves at path into v, leaving v as it is when
// the read fails.
func (c *slackFakeContainer) read(path string, v any) {
	resp, err := c.client.Get(c.hostURL + path)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	_ = json.NewDecoder(resp.Body).Decode(v)
}

// startSlackFakeContainer runs `<binary> slack-fake` on the kind network.
func startSlackFakeContainer(cfg *config.Config, binary string, emails map[string]string, groups map[string][]string) (*slackFakeContainer, error) {
	var args []string
	for _, id := range slices.Sorted(maps.Keys(emails)) {
		args = append(args, "--email", id+"="+emails[id])
	}
	for _, handle := range slices.Sorted(maps.Keys(groups)) {
		args = append(args, "--group", handle+"="+strings.Join(groups[handle], ","))
	}
	c, err := startFakeContainer(cfg, binary, fakeContainerSpec{
		what: "the fake Slack Web API", suffix: "slack-fake", command: slackFakeCommand,
		binaryFlag: "--slack-fake-binary", healthPath: slackHealthPath, args: args,
	})
	if err != nil {
		return nil, err
	}
	return &slackFakeContainer{fakeContainer: c}, nil
}

// serveAPI answers one Web API call. The gateway sends plain posts
// form-encoded and block, markdown and stream calls as JSON; both land in
// one parameter map.
func (f *fakeSlack) serveAPI(w http.ResponseWriter, r *http.Request) {
	method := r.PathValue("method")
	params, err := slackParams(r)
	if err != nil {
		writeSlackJSON(w, map[string]any{"ok": false, "error": "invalid_arguments"})
		return
	}
	writeSlackJSON(w, f.answer(method, params))
}

// answer records the call and returns what Slack would.
func (f *fakeSlack) answer(method string, params map[string]any) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[method]++
	ok := map[string]any{"ok": true}
	switch method {
	case slackAuthTest:
		return map[string]any{"ok": true, "user_id": slackFakeBotUser, slackKeyUser: slackFakeBotName, slackKeyTeamID: slackFakeTeam, slackKeyTeam: "agentlab", "bot_id": "BAGENTLAB"}
	case slackUsersInfo:
		id := paramString(params, "user")
		name := strings.ToLower(id)
		if id == slackFakeBotUser {
			name = slackFakeBotName
		}
		return map[string]any{"ok": true, slackKeyUser: map[string]any{
			"id": id, "name": name, slackKeyTeamID: slackFakeTeam,
			"profile": map[string]any{"email": f.emails[id], "display_name": name, "real_name": name},
		}}
	case slackUsersByEmail:
		if id, found := slackUserByEmail(f.emails, paramString(params, "email")); found {
			return map[string]any{"ok": true, slackKeyUser: map[string]any{"id": id, slackKeyTeamID: slackFakeTeam}}
		}
		return map[string]any{"ok": false, "error": "users_not_found"}
	case slackUserGroups:
		groups := []any{}
		for _, handle := range slices.Sorted(maps.Keys(f.groups)) {
			groups = append(groups, map[string]any{"handle": handle, "users": f.groups[handle]})
		}
		return map[string]any{"ok": true, "usergroups": groups}
	case slackViewsOpen, slackViewsUpdate:
		if view, ok := params[slackKeyView].(map[string]any); ok {
			f.views = append(f.views, view)
		}
		return ok
	case slackReplies:
		// The proof's threads start with the mention itself, so a thread
		// holds nothing the gateway did not see.
		return map[string]any{"ok": true, "messages": []any{}, "has_more": false, "response_metadata": map[string]any{"next_cursor": ""}}
	case slackPostMessage, slackPostEphemeral, slackStartStream:
		m := &slackMessage{
			TS:        f.nextTSLocked(),
			Channel:   directChannel(paramString(params, "channel")),
			ThreadTS:  paramString(params, "thread_ts"),
			Method:    method,
			Text:      paramString(params, "text") + chunkText(params[slackKeyChunks]),
			Blocks:    paramBlocks(params[slackKeyBlocks]),
			Username:  paramString(params, "username"),
			IconURL:   paramString(params, "icon_url"),
			Recipient: paramString(params, "user"),
		}
		f.messages = append(f.messages, m)
		f.byTS[m.TS] = m
		ok[slackKeyTS], ok[slackKeyChannel] = m.TS, m.Channel
		if method == slackPostEphemeral {
			ok["message_ts"] = m.TS
		}
		return ok
	case slackAppendStream, slackStopStream:
		if m := f.byTS[paramString(params, "ts")]; m != nil {
			m.Text += chunkText(params[slackKeyChunks])
		}
		ok[slackKeyTS] = paramString(params, "ts")
		return ok
	case slackUpdate:
		if m := f.byTS[paramString(params, "ts")]; m != nil {
			m.Text = paramString(params, "text")
			m.Blocks = paramBlocks(params[slackKeyBlocks])
		}
		ok[slackKeyTS] = paramString(params, "ts")
		return ok
	case slackDelete:
		if m := f.byTS[paramString(params, "ts")]; m != nil {
			m.Deleted = true
		}
		ok[slackKeyTS] = paramString(params, "ts")
		return ok
	}
	ok[slackKeyTS] = f.nextTSLocked()
	return ok
}

// slackUserByEmail is the Slack user users.lookupByEmail answers for an
// e-mail: the lowest of the ids carrying it, so the proof knows whose direct
// message a notice to that address lands in when several of its people share
// one lab user.
func slackUserByEmail(emails map[string]string, email string) (string, bool) {
	for _, id := range slices.Sorted(maps.Keys(emails)) {
		if emails[id] == email {
			return id, true
		}
	}
	return "", false
}

// directChannel is the conversation a post lands in: a post addressed to a
// person's user ID is their direct message with the app, D… for U…, as
// Slack names it in the response.
func directChannel(channel string) string {
	if strings.HasPrefix(channel, "U") {
		return "D" + channel[1:]
	}
	return channel
}

// openedViews are the modals the gateway opened or redrew, in order.
func (f *fakeSlack) openedViews() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.views...)
}

// serveResponse keeps what the gateway posts to an interaction's
// response_url (an ephemeral answer to the clicker).
func (f *fakeSlack) serveResponse(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	f.mu.Lock()
	f.posted = append(f.posted, string(body))
	f.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// responses are the bodies posted to response_url, in order.
func (f *fakeSlack) responses() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posted)
}

// slackParams reads a Web API call's parameters, form or JSON.
func slackParams(r *http.Request) (map[string]any, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		params := map[string]any{}
		if len(bytes.TrimSpace(body)) == 0 {
			return params, nil
		}
		return params, json.Unmarshal(body, &params)
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, err
	}
	params := make(map[string]any, len(values))
	for k, v := range values {
		params[k] = v[0]
	}
	return params, nil
}

// paramString is a parameter as a string, whatever the encoding.
func paramString(params map[string]any, key string) string {
	switch v := params[key].(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

// paramBlocks is the blocks parameter: a JSON array, or its string form in a
// form-encoded call.
func paramBlocks(v any) []map[string]any {
	var raw []any
	switch b := v.(type) {
	case []any:
		raw = b
	case string:
		if json.Unmarshal([]byte(b), &raw) != nil {
			return nil
		}
	}
	var out []map[string]any
	for _, block := range raw {
		if m, ok := block.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// chunkText is the prose of a stream call's chunks: the markdown ones, in
// order (the task_update chunks are the tool steps, not the answer).
func chunkText(v any) string {
	chunks, _ := v.([]any)
	var b strings.Builder
	for _, c := range chunks {
		if m, ok := c.(map[string]any); ok && m[fieldTypeKey] == slackMarkdownChunk {
			s, _ := m[slackKeyText].(string)
			b.WriteString(s)
		}
	}
	return b.String()
}

func writeSlackJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// --- the workspace's people, as signed requests to the gateway ---------------

// slackDriver posts what the people of the fake workspace do to one gateway:
// messages as Events API callbacks and button clicks as interaction
// payloads, each signed with the gateway's signing secret the way Slack signs
// them.
type slackDriver struct {
	// base is the gateway's public base URL.
	base          string
	signingSecret string
	fake          slackWorkspace
	channel       string
	client        *http.Client
	eventSeq      int
}

func newSlackDriver(base, signingSecret string, fake slackWorkspace, channel string) *slackDriver {
	return &slackDriver{base: base, signingSecret: signingSecret, fake: fake, channel: channel, client: &http.Client{Timeout: 30 * time.Second}}
}

// The gateway's inbound Slack endpoints, and the slash command the proof's
// app would carry (the gateway serves any command at its endpoint).
const (
	slackEventsPath       = "/channels/slack/events"
	slackInteractionsPath = "/channels/slack/interactions"
	slackCommandsPath     = "/channels/slack/commands"
	slackCommand          = "/swarmgeist"
)

// slackSignature is Slack's v0 request signature: HMAC-SHA256 over
// "v0:<timestamp>:<body>" with the signing secret, hex, prefixed v0=.
func slackSignature(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + timestamp + ":"))
	mac.Write(body)
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

// slackEventRetryWaits are the waits before Slack's three redeliveries of an
// event it could not deliver: nearly at once, after a minute, after five,
// compressed so a proof does not sit out the minutes.
var slackEventRetryWaits = []time.Duration{0, time.Second, 5 * time.Second}

// slackAckTimeout is how long Slack waits for an acknowledgement before it
// counts a delivery as failed.
const slackAckTimeout = 3 * time.Second

// post sends one signed request and wants the gateway's 200. An Events API
// callback is delivered as Slack delivers it: an attempt that is not
// acknowledged with a 2xx within three seconds is sent again, at most three
// times, carrying X-Slack-Retry-Num and X-Slack-Retry-Reason. An interaction
// or a command gets one attempt: Slack shows the person an error instead.
func (d *slackDriver) post(path, contentType string, body []byte) error {
	if path != slackEventsPath {
		return d.attempt(path, contentType, body, 0, "")
	}
	err := d.attempt(path, contentType, body, 0, "")
	for n, wait := range slackEventRetryWaits {
		var failed *slackDeliveryError
		if err == nil || !errors.As(err, &failed) {
			return err
		}
		note("Slack redelivers the event (retry %d, %s): %v", n+1, failed.reason, err)
		time.Sleep(wait)
		err = d.attempt(path, contentType, body, n+1, failed.reason)
	}
	return err
}

// slackDeliveryError is a delivery Slack counts as failed and retries, with
// the X-Slack-Retry-Reason its retry carries.
type slackDeliveryError struct {
	reason string
	err    error
}

func (e *slackDeliveryError) Error() string { return e.err.Error() }
func (e *slackDeliveryError) Unwrap() error { return e.err }

// attempt sends one signed request; a retry names its number and reason.
func (d *slackDriver) attempt(path, contentType string, body []byte, retry int, reason string) error {
	ctx := context.Background()
	if path == slackEventsPath {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, slackAckTimeout)
		defer cancel()
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", slackSignature(d.signingSecret, ts, body))
	if retry > 0 {
		req.Header.Set("X-Slack-Retry-Num", strconv.Itoa(retry))
		req.Header.Set("X-Slack-Retry-Reason", reason)
	}
	resp, err := d.client.Do(req)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return &slackDeliveryError{reason: "http_timeout", err: fmt.Errorf("POST %s: no acknowledgement within %s", path, slackAckTimeout)}
	case err != nil:
		return &slackDeliveryError{reason: "connection_failed", err: fmt.Errorf("POST %s: %w", path, err)}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &slackDeliveryError{reason: "http_error", err: fmt.Errorf("POST %s answered HTTP %d: %s", path, resp.StatusCode, excerpt(string(b), 200))}
	}
	return nil
}

// event posts one event_callback carrying event and returns nothing but the
// gateway's acknowledgement: the turn runs after it.
func (d *slackDriver) event(event map[string]any) error {
	d.eventSeq++
	body, err := json.Marshal(map[string]any{
		fieldTypeKey: "event_callback", slackKeyTeamID: slackFakeTeam, "api_app_id": "AAGENTLAB",
		"event_id": fmt.Sprintf("Ev%s%04d", strings.ToUpper(randomSuffix()), d.eventSeq), "event_time": time.Now().Unix(),
		"event": event,
	})
	if err != nil {
		return err
	}
	return d.post(slackEventsPath, "application/json", body)
}

// mention is a person's `@bot <text>` in the channel: a new thread when
// threadTS is empty, else a reply in that thread. It returns the message's
// ts — the thread's ts for a new thread.
func (d *slackDriver) mention(user, threadTS, text string) (string, error) {
	ts := d.fake.nextTS()
	ev := map[string]any{
		fieldTypeKey: "app_mention", slackKeyUser: user, slackKeyChannel: d.channel, slackKeyChanType: slackKeyChannel,
		slackKeyText: "<@" + slackFakeBotUser + "> " + text, slackKeyTS: ts, slackKeyEventTS: ts,
	}
	if threadTS != "" {
		ev[slackKeyThreadTS] = threadTS
	}
	return ts, d.event(ev)
}

// reply is a person's plain message in a thread, no mention: what the
// gateway serves as a reply in a thread it already carries.
func (d *slackDriver) reply(user, threadTS, text string) (string, error) {
	ts := d.fake.nextTS()
	return ts, d.event(map[string]any{
		fieldTypeKey: slackKeyMessage, slackKeyUser: user, slackKeyChannel: d.channel, slackKeyChanType: slackKeyChannel,
		slackKeyText: text, slackKeyTS: ts, slackKeyEventTS: ts, slackKeyThreadTS: threadTS,
	})
}

// click is a person pressing a button of a message the gateway posted: a
// block_actions payload with the button's action id and value, the
// message's ts and blocks as Slack sends them.
func (d *slackDriver) click(user string, msg slackMessage, actionID string) error {
	button, ok := msg.action(actionID)
	if !ok {
		return fmt.Errorf("message %s carries no %s button", msg.TS, actionID)
	}
	value, _ := button[slackKeyValue].(string)
	return d.press(user, msg, actionID, value)
}

// press is a block_actions payload for the button of msg with the action id
// and value: click for a message with several buttons of one action.
func (d *slackDriver) press(user string, msg slackMessage, actionID, value string) error {
	return d.onMessage(user, msg, map[string]any{fieldTypeKey: slackButton, slackKeyActionID: actionID, slackKeyValue: value})
}

// pick is a person choosing the option with value in the static select of
// msg with the action id.
func (d *slackDriver) pick(user string, msg slackMessage, actionID, value string) error {
	return d.onMessage(user, msg, map[string]any{fieldTypeKey: slackStaticSelect, slackKeyActionID: actionID, slackSelectedOption: map[string]any{slackKeyValue: value}})
}

// onMessage is a block_actions payload for one action on msg, as Slack sends
// it: the message's ts and blocks, its thread, whether it is an ephemeral, a
// response_url.
func (d *slackDriver) onMessage(user string, msg slackMessage, action map[string]any) error {
	return d.interaction(map[string]any{
		fieldTypeKey: "block_actions", slackKeyUser: map[string]any{"id": user}, slackKeyTeam: map[string]any{"id": slackFakeTeam},
		slackKeyChannel: map[string]any{"id": msg.Channel},
		"container": map[string]any{fieldTypeKey: slackKeyMessage, "message_ts": msg.TS, "channel_id": msg.Channel, slackKeyThreadTS: msg.ThreadTS,
			"is_ephemeral": msg.Method == slackPostEphemeral},
		slackKeyMessage:     map[string]any{slackKeyTS: msg.TS, slackKeyThreadTS: msg.ThreadTS, slackKeyBlocks: msg.Blocks},
		slackBlockActions:   []any{action},
		slackKeyTriggerID:   "trigger-" + randomSuffix(),
		slackKeyResponseURL: d.responseURL(),
	})
}

// pickInView is a person choosing the option with value in a static select
// of an open modal: a block_actions payload carrying the view as Slack holds
// it (its blocks, its callback and private metadata, a hash), which the
// gateway redraws with views.update.
func (d *slackDriver) pickInView(user string, view map[string]any, blockID, actionID, value string) error {
	held := maps.Clone(view)
	held["id"] = cmp.Or(paramString(view, "id"), "V"+strings.ToUpper(randomSuffix()))
	held["hash"] = "hash-" + randomSuffix()
	return d.interaction(map[string]any{
		fieldTypeKey: "block_actions", slackKeyUser: map[string]any{"id": user}, slackKeyTeam: map[string]any{"id": slackFakeTeam},
		"container":  map[string]any{fieldTypeKey: slackKeyView, "view_id": held["id"]},
		slackKeyView: held,
		slackBlockActions: []any{map[string]any{
			fieldTypeKey: slackStaticSelect, slackKeyBlockID: blockID, slackKeyActionID: actionID, slackSelectedOption: map[string]any{slackKeyValue: value},
		}},
		slackKeyTriggerID: "trigger-" + randomSuffix(),
	})
}

// interaction posts one interaction payload, form-encoded the way Slack does.
func (d *slackDriver) interaction(body map[string]any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return d.post(slackInteractionsPath, "application/x-www-form-urlencoded", []byte(url.Values{"payload": {string(payload)}}.Encode()))
}

// slashCommand is a person typing the gateway's slash command with text in
// the channel: Slack's form post to the commands endpoint, with a trigger to
// open a modal on and a response_url for private answers.
func (d *slackDriver) slashCommand(user, text string) error {
	form := url.Values{
		"command": {slackCommand}, slackKeyText: {text}, "user_id": {user}, "channel_id": {d.channel}, slackKeyTeamID: {slackFakeTeam},
		slackKeyTriggerID: {"trigger-" + randomSuffix()}, slackKeyResponseURL: {d.responseURL()},
	}
	return d.post(slackCommandsPath, "application/x-www-form-urlencoded", []byte(form.Encode()))
}

// shortcut is a person invoking the message shortcut with the callback id on
// the message msgTS, a reply in threadTS or, with threadTS empty, a lone
// top-level message: Slack's message_action payload, with a trigger to open
// a modal on and a response_url for private answers.
func (d *slackDriver) shortcut(user, callbackID, msgTS, threadTS string) error {
	msg := map[string]any{slackKeyTS: msgTS, slackKeyUser: user}
	if threadTS != "" {
		msg[slackKeyThreadTS] = threadTS
	}
	return d.interaction(map[string]any{
		fieldTypeKey: "message_action", slackKeyCallbackID: callbackID,
		slackKeyUser: map[string]any{"id": user}, slackKeyTeam: map[string]any{"id": slackFakeTeam},
		slackKeyChannel:     map[string]any{"id": d.channel},
		slackKeyMessage:     msg,
		slackKeyTriggerID:   "trigger-" + randomSuffix(),
		slackKeyResponseURL: d.responseURL(),
	})
}

// submitView is a person submitting a modal the gateway opened: a
// view_submission payload carrying the view's callback and private metadata
// and the inputs' values as Slack reports them (state.values[block][action]).
func (d *slackDriver) submitView(user string, view map[string]any, values map[string]any) error {
	return d.interaction(map[string]any{
		fieldTypeKey: "view_submission", slackKeyUser: map[string]any{"id": user}, slackKeyTeam: map[string]any{"id": slackFakeTeam},
		slackKeyView: map[string]any{
			"id": "V" + strings.ToUpper(randomSuffix()), slackKeyCallbackID: view[slackKeyCallbackID], "private_metadata": view["private_metadata"],
			slackKeyState: map[string]any{"values": values},
		},
	})
}

// responseURL is where the gateway answers a click ephemerally: the fake
// keeps it.
func (d *slackDriver) responseURL() string {
	return strings.TrimSuffix(d.fake.baseURL(), slackAPIPath) + slackResponsePath
}

// --- reading a thread ------------------------------------------------------

// hitlCard is an approval card the gateway posted: the message, and the task
// its buttons decide (the value carries the thread and the A2A task id).
type hitlCard struct {
	msg    slackMessage
	taskID string
}

// openCard is the thread's last approval card still carrying its buttons (a
// decision rewrites the card without them).
func openCard(msgs []slackMessage) (hitlCard, bool) {
	for i := len(msgs) - 1; i >= 0; i-- {
		button, ok := msgs[i].action(slackActionApprove)
		if !ok {
			continue
		}
		var value struct {
			Task string `json:"id"`
		}
		raw, _ := button[slackKeyValue].(string)
		_ = json.Unmarshal([]byte(raw), &value)
		return hitlCard{msg: msgs[i], taskID: value.Task}, true
	}
	return hitlCard{}, false
}

// shown is what a person reads of a message, as Slack renders it: the text
// of its blocks, and its fallback text only when no block shows any (with
// blocks, Slack keeps the text for notifications).
func (m slackMessage) shown() string {
	var parts []string
	for _, block := range m.Blocks {
		if s := blockText(block); s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		return m.Text
	}
	return strings.Join(parts, "\n")
}

// blockText is the text a block shows: a header's, a section's or a
// markdown block's text, a context block's text elements, a rich text
// block's runs; nothing for actions, dividers and images.
func blockText(block map[string]any) string {
	switch block[fieldTypeKey] {
	case slackBlockMarkdown:
		s, _ := block[slackKeyText].(string)
		return s
	case slackBlockHeader, slackBlockSection:
		t, _ := block[slackKeyText].(map[string]any)
		s, _ := t[slackKeyText].(string)
		return s
	case slackBlockContext:
		var parts []string
		elements, _ := block[slackKeyElements].([]any)
		for _, e := range elements {
			if el, ok := e.(map[string]any); ok && (el[fieldTypeKey] == slackMrkdwn || el[fieldTypeKey] == slackPlainText) {
				s, _ := el[slackKeyText].(string)
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, " ")
	case slackBlockRichText:
		elements, _ := block[slackKeyElements].([]any)
		return richText(elements)
	}
	return ""
}

// richText is the text of rich text elements: a section's runs joined, its
// nested sections and lists on lines of their own.
func richText(elements []any) string {
	var b strings.Builder
	for _, e := range elements {
		el, _ := e.(map[string]any)
		if inner, ok := el[slackKeyElements].([]any); ok {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(richText(inner))
			continue
		}
		s, _ := el[slackKeyText].(string)
		b.WriteString(s)
	}
	return b.String()
}

// findMessage is the first message whose text carries every needle.
func findMessage(msgs []slackMessage, needles ...string) (slackMessage, bool) {
	for _, m := range msgs {
		text := m.shown()
		if !slices.ContainsFunc(needles, func(n string) bool { return !strings.Contains(text, n) }) {
			return m, true
		}
	}
	return slackMessage{}, false
}

// streamedSince is the text of the streamed answers the thread gained after
// its first `after` messages, joined: one turn's answer, which a resumed or
// continued turn may split over several streams.
func streamedSince(msgs []slackMessage, after int) (slackMessage, string) {
	var last slackMessage
	var texts []string
	for _, m := range msgs[min(after, len(msgs)):] {
		if m.streamed() {
			last = m
			texts = append(texts, m.Text)
		}
	}
	return last, strings.Join(texts, "\n")
}

// isRoster is whether a message is the roster `@bot agents` posts: its
// first block the header slackRosterTitle.
func (m slackMessage) isRoster() bool {
	return len(m.Blocks) > 0 && m.Blocks[0][fieldTypeKey] == slackBlockHeader && blockText(m.Blocks[0]) == slackRosterTitle
}

// rosterNames reads the display names of a roster post: each row is a
// section whose text opens with the agent's name in bold.
func rosterNames(m slackMessage) []string {
	var names []string
	for _, block := range m.Blocks {
		if block[fieldTypeKey] != slackBlockSection {
			continue
		}
		rest, ok := strings.CutPrefix(blockText(block), "*")
		if !ok {
			continue
		}
		if name, _, ok := strings.Cut(rest, "*"); ok {
			names = append(names, name)
		}
	}
	return names
}

// threadLine words a thread for an error: each message's method and the
// start of its text.
func threadLine(msgs []slackMessage) string {
	if len(msgs) == 0 {
		return "(the gateway posted nothing in the thread)"
	}
	lines := make([]string, 0, len(msgs))
	for _, m := range msgs {
		lines = append(lines, m.Method+" "+strconv.Quote(excerpt(strings.ReplaceAll(m.shown(), "\n", " "), 100)))
	}
	return strings.Join(lines, " | ")
}

// errNoCard reports a paused turn without an approval card in its thread.
var errNoCard = errors.New("no approval card with an Approve button in the thread")
