package lab

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// ApprovalFixtureCommand is the hidden command that serves the fixture.
const ApprovalFixtureCommand = "approval-fixture"

const approvalFixtureCommand = ApprovalFixtureCommand

func ServeApprovalFixture(listen string) error {
	return (&http.Server{Addr: listen, Handler: approvalFixtureHandler(), ReadHeaderTimeout: kubeReadTimeout}).ListenAndServe()
}

func approvalFixtureHandler() http.Handler {
	var mutex sync.Mutex
	counts := map[string]int{}
	server := mcpserver.NewMCPServer("agentlab-approval-fixture", "1")
	server.AddTool(mcp.NewTool("read_marker", mcp.WithString("marker", mcp.Required()), mcp.WithReadOnlyHintAnnotation(true)), func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		marker, err := request.RequireString("marker")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		mutex.Lock()
		counts[marker]++
		mutex.Unlock()
		return mcp.NewToolResultText(marker), nil
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpserver.NewStreamableHTTPServer(server))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("GET /calls", func(w http.ResponseWriter, _ *http.Request) {
		mutex.Lock()
		defer mutex.Unlock()
		_ = json.NewEncoder(w).Encode(counts)
	})
	return mux
}
