package lab

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/agentlab/internal/config"
)

// JSON keys the proofs pass to and read from the platform's tools, named once
// so the same word is not spelled in a dozen places (nameKey lives in
// kubeconfig.go).
const (
	modelConfigKey = "modelConfig"
	descriptionKey = "description"
	serverKey      = "server"
	// statusAuthRequired is muster's status of an answer that waits for a
	// sign-in (auth_required), in a tool result and in /auth/login's answer.
	statusAuthRequired = "auth_required"
	// statusConnected is /auth/login's answer for a server the person
	// already holds a grant for.
	statusConnected = "connected"
	// argumentsKey is the tool arguments of a tools/call and of call_tool.
	argumentsKey    = "arguments"
	resourceTypeKey = "resourceType"
	argsKey         = "args"
	// presetFullName is the built-in preset that resolves to the whole
	// catalogue; presetFull (toolsetstest.go) is its selector.
	presetFullName     = "full"
	presetNoneName     = "none"
	presetReadOnlyName = "read-only"
	// toolKey names a tool: a workflow step's, a ToolInfo kind.
	toolKey = "tool"
	// resourceNamespaces is the mcp-kubernetes resourceType the proofs list:
	// every user may, and the answer names the platform namespace.
	resourceNamespaces = "namespaces"
)

// musterSession is one MCP Streamable-HTTP session against the lab muster
// through the edge, authenticated with a Dex id_token as Bearer (muster lists
// the agent-platform client under trustedAudiences). The same path Claude
// Code takes after its browser login; PlatformTest carries an inline copy of
// this dance, the models proof reuses it through this helper.
type musterSession struct {
	client *http.Client
	url    string
	token  string
	// renew, when set, answers the token before every request: a session
	// that outlives one token (personToken) sends the current one.
	renew func() (string, error)
	id    string
	seq   int
	// headers are sent on every request of the session on top of the MCP
	// ones — the way an agent's kagent runtime sends the X-Muster-Toolset
	// header its Agent CR declares (headersFrom). Set per request through
	// setHeader; muster reads the header on each request, never binds it to
	// the session.
	headers map[string]string
}

// setHeader adds (or, with an empty value, removes) a header the session
// sends on every following request.
func (s *musterSession) setHeader(name, value string) {
	if s.headers == nil {
		s.headers = map[string]string{}
	}
	if value == "" {
		delete(s.headers, name)
		return
	}
	s.headers[name] = value
}

// openMusterSession initializes an MCP session and returns it ready for
// tools/call requests.
func openMusterSession(cfg *config.Config, token, clientName string) (*musterSession, error) {
	return openMusterSessionAt(cfg.MusterBaseURL(), token, clientName)
}

// openMusterSessionAt is openMusterSession on the muster at base, the lab's
// or another installation's.
func openMusterSessionAt(base, token, clientName string) (*musterSession, error) {
	client, err := labHTTPClient(60 * time.Second)
	if err != nil {
		return nil, err
	}
	s := &musterSession{client: client, url: strings.TrimSuffix(base, "/") + "/mcp", token: token}
	resp, err := s.post("", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":%q,"version":"1"}}}`, clientName))
	if err != nil {
		return nil, err
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	s.id = resp.Header.Get("Mcp-Session-Id")
	if s.id == "" {
		return nil, fmt.Errorf("no MCP session id — muster rejected the token:\n%.300s", strings.TrimSpace(string(body)))
	}
	if resp, err := s.post(s.id, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	s.seq = 1
	return s, nil
}

func (s *musterSession) post(sessionID, payload string) (*http.Response, error) {
	if s.renew != nil {
		token, err := s.renew()
		if err != nil {
			return nil, err
		}
		s.token = token
	}
	req, err := http.NewRequest(http.MethodPost, s.url, strings.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	for name, value := range s.headers {
		req.Header.Set(name, value)
	}
	return s.client.Do(req)
}

// callTool runs one MCP tools/call and returns the parsed JSON-RPC response.
func (s *musterSession) callTool(name string, args map[string]any) (map[string]any, error) {
	if args == nil {
		args = map[string]any{}
	}
	payload, err := s.toolsCall(name, args, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.post(s.id, string(payload))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	// A refusal at the HTTP layer (a 401 whose body is an OAuth error object)
	// is no JSON-RPC answer: decoding it as one hides the cause.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &musterHTTPError{tool: name, status: resp.StatusCode, body: strings.TrimSpace(string(raw))}
	}
	parsed, err := parseMCPResponse(raw)
	if err != nil {
		return nil, fmt.Errorf("parsing muster response to %s: %w\n%.300s", name, err, strings.TrimSpace(string(raw)))
	}
	if rpcErr, ok := parsed["error"].(map[string]any); ok {
		return nil, fmt.Errorf("muster %s: %v", name, rpcErr["message"])
	}
	return parsed, nil
}

// toolsCall is the session's next tools/call request of name with args, and
// meta as the request's _meta when given.
func (s *musterSession) toolsCall(name string, args, meta map[string]any) ([]byte, error) {
	s.seq++
	params := map[string]any{nameKey: name, argumentsKey: args}
	if meta != nil {
		params["_meta"] = meta
	}
	return json.Marshal(map[string]any{"jsonrpc": "2.0", "id": s.seq, "method": "tools/call", "params": params})
}

// musterHTTPError is muster's non-2xx answer to a tools/call: the status and
// its body (an OAuth error object on a 401), never parsed as JSON-RPC.
type musterHTTPError struct {
	tool   string
	status int
	body   string
}

func (e *musterHTTPError) Error() string {
	return fmt.Sprintf("muster answered %s with HTTP %d %s: %.300s", e.tool, e.status, http.StatusText(e.status), e.body)
}

// errEmptyToolAnswer is a call_tool answer without the target tool's result:
// muster can cut a long call and answer nothing. For a read it stays an
// error; a mutating call's caller re-checks the state instead.
var errEmptyToolAnswer = errors.New("call_tool answered without the tool's result")

// The paging arguments of muster's list_tools and filter_tools.
const (
	limitKey  = "limit"
	offsetKey = "offset"
)

// listToolsPage is the page size listTools asks for: muster pages list_tools
// (50 a page by default, `total` and `truncated` on every answer), so one
// answer is never the whole catalogue of a lab with every server on.
const listToolsPage = 200

// listTools returns the names of every tool muster aggregates for this
// session (its core list_tools tool, the way the Backstage muster plugin and
// Claude Code see it), across every page: a server whose tools sort late
// (x_vm-manager_*) is on a page a single call never reaches.
func (s *musterSession) listTools() ([]string, error) {
	var names []string
	for offset := 0; ; {
		res, err := s.callTool("list_tools", map[string]any{limitKey: listToolsPage, offsetKey: offset})
		if err != nil {
			return nil, err
		}
		var page struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
			Total     int  `json:"total"`
			Truncated bool `json:"truncated"`
		}
		if err := json.Unmarshal([]byte(innerText(res)), &page); err != nil {
			return nil, fmt.Errorf("parsing list_tools payload: %w", err)
		}
		for _, t := range page.Tools {
			names = append(names, t.Name)
		}
		offset += len(page.Tools)
		if len(page.Tools) == 0 || !page.Truncated && offset >= page.Total {
			return names, nil
		}
	}
}

// toolEnvelope is the target tool's full result as muster's call_tool
// meta-tool serialises it into result.content[0].text: the tool's own
// content, its isError verdict and, for tools that carry machine-readable
// output (core_auth_login's sign-in URL), structuredContent.
type toolEnvelope struct {
	IsError bool `json:"isError"`
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent map[string]any `json:"structuredContent"`
}

// callToolEnvelope runs one tool through muster's call_tool — the way every
// aggregated server tool (x_<server>_<tool>) and every core_* tool is reached
// — and returns the tool's full result envelope; the caller judges isError.
func (s *musterSession) callToolEnvelope(name string, args map[string]any) (*toolEnvelope, error) {
	if args == nil {
		args = map[string]any{}
	}
	res, err := s.callTool("call_tool", map[string]any{nameKey: name, argumentsKey: args})
	if err != nil {
		return nil, err
	}
	var env toolEnvelope
	inner := innerText(res)
	if err := json.Unmarshal([]byte(inner), &env); err != nil || len(env.Content) == 0 {
		// A refusal by muster itself — a tool outside the request's toolset,
		// an unknown tool — is call_tool's own error result: plain text, no
		// inner envelope. Hand it back as one so callers judge isError alike.
		result, _ := res["result"].(map[string]any)
		if isErr, _ := result["isError"].(bool); isErr && strings.TrimSpace(inner) != "" {
			env = toolEnvelope{IsError: true}
			env.Content = append(env.Content, struct {
				Text string `json:"text"`
			}{Text: inner})
			return &env, nil
		}
		if strings.TrimSpace(inner) == "" {
			return nil, fmt.Errorf("%s: %w", name, errEmptyToolAnswer)
		}
		return nil, fmt.Errorf("unexpected call_tool payload shape for %s: %.300s", name, inner)
	}
	return &env, nil
}

// callServerTool runs one aggregated server tool (x_<server>_<tool>) through
// muster's call_tool and returns the tool's text payload. Tool results are
// double-wrapped — result.content[0].text is JSON whose own content[0].text
// is the actual payload — and the inner isError flag is the tool's verdict.
func (s *musterSession) callServerTool(name string, args map[string]any) (string, error) {
	env, err := s.callToolEnvelope(name, args)
	if err != nil {
		return "", err
	}
	if env.IsError {
		return "", fmt.Errorf("%s failed: %.300s", name, env.Content[0].Text)
	}
	return env.Content[0].Text, nil
}

// progressNote is one notifications/progress the session received for a
// call: its progress, its message and when it arrived.
type progressNote struct {
	Progress float64
	Message  string
	At       time.Time
}

// callToolProgress runs one tool through muster's call_tool with a
// progressToken in the request's _meta, so muster relays the tool's
// notifications/progress to this session, and reads the answer's event stream
// until the result: the tool's envelope and every progress notification of
// the call, in order. The call is bounded by ctx alone — a wait kept alive by
// progress outlasts any client timeout the session's other calls use.
func (s *musterSession) callToolProgress(ctx context.Context, name string, args map[string]any, token string) (*toolEnvelope, []progressNote, error) {
	payload, err := s.toolsCall(musterCallTool, map[string]any{nameKey: name, argumentsKey: args}, map[string]any{"progressToken": token})
	if err != nil {
		return nil, nil, err
	}
	if s.renew != nil {
		if s.token, err = s.renew(); err != nil {
			return nil, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Session-Id", s.id)
	for header, value := range s.headers {
		req.Header.Set(header, value)
	}
	client := *s.client
	client.Timeout = 0
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(resp.Body)
		return nil, nil, &musterHTTPError{tool: name, status: resp.StatusCode, body: strings.TrimSpace(string(raw))}
	}
	var notes []progressNote
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		data, ok := strings.CutPrefix(strings.TrimSpace(scanner.Text()), "data:")
		if !ok {
			// A plain JSON answer is no event stream: one line, the result.
			data = scanner.Text()
		}
		var frame struct {
			Method string `json:"method"`
			Params struct {
				ProgressToken any     `json:"progressToken"`
				Progress      float64 `json:"progress"`
				Message       string  `json:"message"`
			} `json:"params"`
			Result *struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(data)), &frame) != nil {
			continue
		}
		switch {
		case frame.Method == "notifications/progress" && fmt.Sprint(frame.Params.ProgressToken) == token:
			notes = append(notes, progressNote{Progress: frame.Params.Progress, Message: frame.Params.Message, At: time.Now()})
		case frame.Error != nil:
			return nil, notes, fmt.Errorf("muster %s: %s", name, frame.Error.Message)
		case frame.Result != nil:
			if len(frame.Result.Content) == 0 {
				return nil, notes, fmt.Errorf("%s: %w", name, errEmptyToolAnswer)
			}
			var env toolEnvelope
			if err := json.Unmarshal([]byte(frame.Result.Content[0].Text), &env); err != nil || len(env.Content) == 0 {
				// muster's own refusal: plain text, no inner envelope.
				env = toolEnvelope{IsError: frame.Result.IsError}
				env.Content = append(env.Content, struct {
					Text string `json:"text"`
				}{Text: frame.Result.Content[0].Text})
			}
			return &env, notes, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, notes, fmt.Errorf("reading muster's answer to %s after %d progress notifications: %w", name, len(notes), err)
	}
	return nil, notes, fmt.Errorf("muster's answer to %s ended after %d progress notifications without a result", name, len(notes))
}

// toolAnnotations are the MCP tool annotations muster forwards from the
// serving MCPServer (or derives, for a workflow whose step tools are all
// read-only). Pointers: an absent hint is not a false one.
type toolAnnotations struct {
	ReadOnlyHint    *bool `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool `json:"openWorldHint,omitempty"`
}

// readOnly reports whether the tool is annotated read-only.
func (a *toolAnnotations) readOnly() bool {
	return a != nil && a.ReadOnlyHint != nil && *a.ReadOnlyHint
}

// toolInfo is one entry of list_tools / filter_tools (muster's ToolInfo):
// the exposed name, the owning server (empty for core tools and workflows),
// the kind (tool | workflow | core) and the annotations, when any.
type toolInfo struct {
	Name        string           `json:"name"`
	Server      string           `json:"server,omitempty"`
	Kind        string           `json:"kind,omitempty"`
	Annotations *toolAnnotations `json:"annotations,omitempty"`
}

// presetInfo is one entry of filter_tools' presets list.
type presetInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	BuiltIn     bool   `json:"built_in"`
}

// pendingServer is the part of muster's ServerAuthInfo the proofs read: a
// server awaiting the session's sign-in and the prefix its tools will carry.
type pendingServer struct {
	Name       string `json:"name"`
	ToolPrefix string `json:"tool_prefix"`
}

// filterToolsResponse is muster's FilterToolsResponse as the toolset feature
// extended it: the tools resolved for the caller, the selectors echoed back,
// the selectors that matched nothing for this caller, the presets when asked
// for, and the size of the catalogue the filter ran over (within the
// toolset, when one applies).
type filterToolsResponse struct {
	Tools            []toolInfo `json:"tools"`
	Toolset          []string   `json:"toolset"`
	ToolsetUnmatched []string   `json:"toolset_unmatched"`
	// ToolsetRequiringAuth names the servers awaiting the session's sign-in
	// whose tools the toolset could select once listed.
	ToolsetRequiringAuth []pendingServer `json:"toolset_requiring_auth"`
	Presets              []presetInfo    `json:"presets"`
	TotalTools           int             `json:"total_tools"`
	FilteredCount        int             `json:"filtered_count"`
	Truncated            bool            `json:"truncated"`
}

// names returns the tool names, sorted.
func (r *filterToolsResponse) names() []string {
	out := make([]string, 0, len(r.Tools))
	for _, t := range r.Tools {
		out = append(out, t.Name)
	}
	slices.Sort(out)
	return out
}

// filterTools runs muster's filter_tools meta-tool with the given arguments
// (plus a limit high enough to never truncate — the default is 5) and
// decodes the response. A toolset error (unknown preset, reserved selector,
// empty header) is an error result and comes back as err.
func (s *musterSession) filterTools(args map[string]any) (*filterToolsResponse, error) {
	if args == nil {
		args = map[string]any{}
	}
	if _, ok := args[limitKey]; !ok {
		args[limitKey] = 1000
	}
	res, err := s.callTool("filter_tools", args)
	if err != nil {
		return nil, err
	}
	result, _ := res["result"].(map[string]any)
	if isErr, _ := result["isError"].(bool); isErr {
		return nil, fmt.Errorf("filter_tools: %s", strings.TrimSpace(innerText(res)))
	}
	var out filterToolsResponse
	if err := json.Unmarshal([]byte(innerText(res)), &out); err != nil {
		return nil, fmt.Errorf("parsing filter_tools payload: %w\n%.300s", err, innerText(res))
	}
	return &out, nil
}

// describeToolResponse is the part of muster's DescribeToolResponse the
// proofs read: the name, the owning server, the kind, the annotations and
// the output schema.
type describeToolResponse struct {
	Name         string           `json:"name"`
	Server       string           `json:"server,omitempty"`
	Kind         string           `json:"kind,omitempty"`
	Annotations  *toolAnnotations `json:"annotations,omitempty"`
	OutputSchema map[string]any   `json:"outputSchema,omitempty"`
}

// describeTool runs muster's describe_tool meta-tool. A tool outside the
// request's toolset is an error result and comes back as err.
func (s *musterSession) describeTool(name string) (*describeToolResponse, error) {
	res, err := s.callTool("describe_tool", map[string]any{nameKey: name})
	if err != nil {
		return nil, err
	}
	result, _ := res["result"].(map[string]any)
	if isErr, _ := result["isError"].(bool); isErr {
		return nil, fmt.Errorf("describe_tool %s: %s", name, strings.TrimSpace(innerText(res)))
	}
	var out describeToolResponse
	if err := json.Unmarshal([]byte(innerText(res)), &out); err != nil {
		return nil, fmt.Errorf("parsing describe_tool payload: %w\n%.300s", err, innerText(res))
	}
	return &out, nil
}
