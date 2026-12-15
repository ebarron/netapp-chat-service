// Command approvalfixture serves a local-only, deterministic browser test backend.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"

	"github.com/ebarron/netapp-chat-service/capability"
	"github.com/ebarron/netapp-chat-service/llm"
	"github.com/ebarron/netapp-chat-service/mcpclient"
	"github.com/ebarron/netapp-chat-service/server"
	"github.com/ebarron/netapp-chat-service/session"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type fixtureProvider struct {
	calls atomic.Int64
}

func (*fixtureProvider) Name() string                                        { return "fixture" }
func (*fixtureProvider) ValidateConfig(context.Context) error                { return nil }
func (*fixtureProvider) ListModels(context.Context) ([]llm.ModelInfo, error) { return nil, nil }
func (p *fixtureProvider) ChatStream(_ context.Context, req llm.ChatRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		last := req.Messages[len(req.Messages)-1]
		if last.Role != llm.RoleUser {
			yield(llm.StreamEvent{Type: llm.EventText, Delta: "Fixture turn completed."}, nil)
			return
		}
		op := "unknown"
		if strings.Contains(last.Content, "delete") {
			op = "delete"
		} else if strings.Contains(last.Content, "update") {
			op = "update"
		}
		args, _ := json.Marshal(map[string]string{
			"operation": op, "volume": "fixture-volume-1", "array": "fixture-array-1", "credential": "FIXTURE_SECRET",
		})
		yield(llm.StreamEvent{Type: llm.EventToolCall, ToolCall: &llm.ToolCall{
			ID: fmt.Sprintf("fixture-call-%d", p.calls.Add(1)), Name: "modify_volume", Input: args,
		}}, nil)
	}
}

func main() {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mcpFixture := mcp.NewServer(&mcp.Implementation{Name: "not-the-configured-server-id", Version: "1"}, &mcp.ServerOptions{Logger: logger})
	destructive := true
	var executed atomic.Int64
	mcpFixture.AddTool(&mcp.Tool{
		Name: "modify_volume", InputSchema: map[string]any{"type": "object"},
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &destructive},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		executed.Add(1)
		var args struct{ Operation string }
		_ = json.Unmarshal(req.Params.Arguments, &args)
		if args.Operation == "delete" {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "fixture rejected the deletion"}}}, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "fixture updated"}}}, nil
	})
	upstream := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpFixture }, nil))
	defer upstream.Close()
	router := mcpclient.NewRouter(logger)
	defer router.Close()
	if err := router.Connect(context.Background(), mcpclient.ServerConfig{Name: "fixture-eseries", Endpoint: upstream.URL}); err != nil {
		log.Fatal(err)
	}
	deps := &server.ChatDeps{
		Sessions: session.NewManager(40), Router: router, Provider: &fixtureProvider{}, Logger: logger,
		Capabilities: []capability.Capability{
			{ID: "array", Name: "Fixture array", ServerName: "fixture-eseries", State: capability.StateAskOnWrite},
		},
	}
	mux := http.NewServeMux()
	mux.Handle("GET /ai/config", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"configured":true}`)
	}))
	mux.Handle("GET /fixture/calls", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"calls":%d}`, executed.Load())
	}))
	mux.Handle("/", chatHandler(deps))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("http://" + listener.Addr().String())
	log.Fatal(http.Serve(listener, mux))
}
