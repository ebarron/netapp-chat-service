// Package mcptest provides local Streamable HTTP MCP fixtures for integration tests.
package mcptest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Call struct {
	Name string
	Args json.RawMessage
}

type Server struct {
	URL    string
	MCP    *mcp.Server
	result string
	hook   func(context.Context)
	http   atomic.Pointer[mcp.StreamableHTTPHandler]
	mu     sync.Mutex
	calls  []Call
}

func New(t testing.TB, result string, hook func(context.Context), tools ...*mcp.Tool) *Server {
	t.Helper()
	s := &Server{result: result, hook: hook}
	// All fixtures intentionally advertise the same implementation name.
	s.MCP = mcp.NewServer(&mcp.Implementation{Name: "storage-fixture", Version: "1"},
		&mcp.ServerOptions{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	for _, tool := range tools {
		s.AddTool(tool)
	}
	s.ResetSessions()
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.http.Load().ServeHTTP(w, r)
	}))
	s.URL = httpServer.URL
	t.Cleanup(func() {
		httpServer.CloseClientConnections()
		httpServer.Close()
	})
	return s
}

func (s *Server) AddTool(tool *mcp.Tool) {
	s.MCP.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		s.mu.Lock()
		s.calls = append(s.calls, Call{Name: req.Params.Name, Args: bytes.Clone(req.Params.Arguments)})
		s.mu.Unlock()
		if s.hook != nil {
			s.hook(ctx)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s.result}}}, nil
	})
}

// ResetSessions makes old session IDs unknown without changing the URL.
func (s *Server) ResetSessions() {
	s.http.Store(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.MCP }, nil))
}

func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func Tool(name, property string, readOnly bool) *mcp.Tool {
	return &mcp.Tool{
		Name: name, Description: "Tool with " + property,
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{property: map[string]any{"type": "string"}},
		},
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly},
	}
}
