package lab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// The stand-in for an application's MCP server behind the A2A entry
// (a2a-entry-test): one tool, observe, and a record of every MCP request it
// received with the application keys of its _meta, which the proof reads
// back to judge where request metadata went. It runs as a fake on the kind
// network (`agentlab a2a-entry-mcp`, fakecontainer.go); muster reaches it as
// the MCPServer a2aEntryRelayServer.
const (
	a2aEntryMCPCommand      = "a2a-entry-mcp"
	a2aEntryMCPTool         = "observe"
	a2aEntryMCPPath         = "/mcp"
	a2aEntryMCPObservations = "/observations"
	a2aEntryMCPHealth       = "/healthz"
	// mcpToolsCall is MCP's tools/call method.
	mcpToolsCall = "tools/call"
	// mcpReservedMetaPrefix is the prefix of the _meta keys MCP itself
	// writes; the record leaves them out.
	mcpReservedMetaPrefix = "io.modelcontextprotocol/"
)

// a2aEntryObservation is one MCP request the stand-in received: its method
// and the application keys of its _meta with their values.
type a2aEntryObservation struct {
	Method    string         `json:"method"`
	Meta      map[string]any `json:"meta,omitempty"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

type a2aEntryRecorder struct {
	mu   sync.Mutex
	seen []a2aEntryObservation
}

func (r *a2aEntryRecorder) add(method string, meta, arguments map[string]any) {
	app := map[string]any{}
	for k, v := range meta {
		if !strings.HasPrefix(strings.ToLower(k), mcpReservedMetaPrefix) {
			app[k] = v
		}
	}
	if len(app) == 0 {
		app = nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, a2aEntryObservation{Method: method, Meta: app, Arguments: arguments})
}

func (r *a2aEntryRecorder) list() []a2aEntryObservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]a2aEntryObservation(nil), r.seen...)
}

// ServeA2AEntryMCP serves the stand-in on listen until ctx ends.
func ServeA2AEntryMCP(ctx context.Context, listen string) error {
	rec := &a2aEntryRecorder{}
	srv := server.NewMCPServer("agentlab-a2a-entry", "1", server.WithToolCapabilities(false))
	srv.AddTool(mcp.NewTool(a2aEntryMCPTool, mcp.WithDescription("Records the call and answers that it did.")),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var meta map[string]any
			if req.Params.Meta != nil {
				meta = req.Params.Meta.AdditionalFields
			}
			rec.add(mcpToolsCall, meta, req.GetArguments())
			return mcp.NewToolResultText("observation recorded"), nil
		})
	mux := http.NewServeMux()
	mux.Handle(a2aEntryMCPPath, recordA2AEntryRequests(rec, server.NewStreamableHTTPServer(srv, server.WithEndpointPath(a2aEntryMCPPath))))
	mux.HandleFunc("GET "+a2aEntryMCPObservations, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rec.list())
	})
	mux.HandleFunc("GET "+a2aEntryMCPHealth, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	hs := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(shutdown)
	}()
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// recordA2AEntryRequests records every request other than tools/call (which
// the tool records with its decoded _meta) with the _meta of its params.
func recordA2AEntryRequests(rec *a2aEntryRecorder, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
			if err != nil {
				http.Error(w, "read request", http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			var rpc struct {
				Method string `json:"method"`
				Params struct {
					Meta map[string]any `json:"_meta"`
				} `json:"params"`
			}
			if json.Unmarshal(body, &rpc) == nil && rpc.Method != "" && rpc.Method != mcpToolsCall {
				rec.add(rpc.Method, rpc.Params.Meta, nil)
			}
		}
		next.ServeHTTP(w, r)
	})
}
