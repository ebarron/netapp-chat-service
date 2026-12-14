package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ebarron/netapp-chat-service/agent"
	"github.com/ebarron/netapp-chat-service/capability"
	"github.com/ebarron/netapp-chat-service/interest"
	"github.com/ebarron/netapp-chat-service/internal/mcptest"
	"github.com/ebarron/netapp-chat-service/llm"
	"github.com/ebarron/netapp-chat-service/mcpclient"
	"github.com/ebarron/netapp-chat-service/session"
)

type qualifiedFixture struct {
	deps           *ChatDeps
	router         *mcpclient.Router
	ontap, eseries *mcptest.Server
	onID, esID     string
}

func qualifiedChat(t *testing.T, onExtra, esExtra []*mcp.Tool) qualifiedFixture {
	t.Helper()
	onTool := mcptest.Tool("create_volume", "svm", false)
	esTool := mcptest.Tool("create_volume", "pool", false)
	destructive := true
	esTool.Annotations.DestructiveHint = &destructive
	on := mcptest.New(t, "ontap result", nil, append([]*mcp.Tool{onTool}, onExtra...)...)
	es := mcptest.New(t, "eseries result", nil, append([]*mcp.Tool{esTool}, esExtra...)...)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := mcpclient.NewRouter(logger)
	t.Cleanup(func() { _ = router.Close() })
	for _, cfg := range []mcpclient.ServerConfig{
		{Name: "ontap", Endpoint: on.URL, ReadOnlyTools: []string{"create_volume"}},
		{Name: "eseries", Endpoint: es.URL},
	} {
		if err := router.Connect(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
	}
	deps := &ChatDeps{
		Router: router, Sessions: session.NewManager(20), Logger: logger,
		Capabilities: []capability.Capability{
			{ID: "on-cap", Name: "ONTAP", ServerName: "ontap", State: capability.StateAskOnWrite},
			{ID: "es-cap", Name: "E-Series", ServerName: "eseries", State: capability.StateAskOnWrite},
		},
	}
	f := qualifiedFixture{deps: deps, router: router, ontap: on, eseries: es}
	for _, route := range router.ToolRoutes() {
		if route.OriginalName != "create_volume" {
			continue
		}
		switch route.ServerID {
		case "ontap":
			f.onID = route.Definition.Name
		case "eseries":
			f.esID = route.Definition.Name
		}
	}
	if f.onID == "" || f.esID == "" || f.onID == f.esID {
		t.Fatalf("invalid fixture route IDs: %q, %q", f.onID, f.esID)
	}
	return f
}

type capturedSSE struct {
	event string
	data  map[string]any
}

func nextQualifiedEvent(t *testing.T, scan *bufio.Scanner) (capturedSSE, bool) {
	t.Helper()
	var ev capturedSSE
	for scan.Scan() {
		line := scan.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			ev.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev.data); err != nil {
				t.Fatal(err)
			}
		case line == "" && ev.event != "":
			return ev, true
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	return ev, false
}

func startQualifiedChat(t *testing.T, handlerURL string, body string) *bufio.Scanner {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, handlerURL+"/chat/message", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("unexpected chat response: %s (%s)", res.Status, res.Header.Get("Content-Type"))
	}
	return bufio.NewScanner(res.Body)
}

func decideQualifiedApproval(t *testing.T, handler http.Handler, action, id string, want int) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/chat/"+action, strings.NewReader(fmt.Sprintf(`{"approval_id":%q}`, id)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s status=%d, want %d: %s", action, w.Code, want, w.Body)
	}
}

func TestQualifiedApprovalSSE(t *testing.T) {
	for _, replaceTarget := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace_target_%t", replaceTarget), func(t *testing.T) {
			f := qualifiedChat(t, nil, nil)
			// Ask on ONTAP reads, but only on E-Series writes. The two
			// same-named calls must generate independent approvals.
			f.deps.Capabilities[0].State = capability.StateAsk
			onCall := llm.MockToolCallResponse("on-call", f.onID, map[string]string{"svm": "svm1"})
			esCall := llm.MockToolCallResponse("es-call", f.esID, map[string]string{"pool": "pool1"})
			provider := &llm.MockProvider{Responses: [][]llm.StreamEvent{
				append(onCall, esCall...), llm.MockTextResponse("finished"),
			}}
			f.deps.Provider = provider
			handler := New(f.deps).Handler()
			settled := make(chan struct{})
			httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(settled)
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(httpServer.Close)
			scan := startQualifiedChat(t, httpServer.URL, `{"message":"test","session_id":"qualified"}`)

			approvals := make(map[string]string)
			for len(approvals) < 2 {
				ev, ok := nextQualifiedEvent(t, scan)
				if !ok {
					t.Fatal("stream ended before two approvals")
				}
				if ev.event != "tool_approval_required" {
					continue
				}
				data := ev.data
				serverID, _ := data["server_id"].(string)
				approvalID, _ := data["approval_id"].(string)
				wantTool, wantCap, wantCall, wantKey, wantArg := f.esID, "es-cap", "es-call", "pool", "pool1"
				if serverID == "ontap" {
					wantTool, wantCap, wantCall, wantKey, wantArg = f.onID, "on-cap", "on-call", "svm", "svm1"
				}
				params, _ := data["params"].(map[string]any)
				if (serverID != "ontap" && serverID != "eseries") || approvalID == "" ||
					data["type"] != "tool_approval_required" || data["capability"] != wantCap ||
					data["tool"] != wantTool || data["tool_call_id"] != wantCall ||
					params[wantKey] != wantArg || !strings.Contains(fmt.Sprint(data["description"]), serverID) {
					t.Fatalf("wrong approval: %v", data)
				}
				approvals[serverID] = approvalID
			}
			if len(f.ontap.Calls()) != 0 || len(f.eseries.Calls()) != 0 {
				t.Fatal("MCP invoked before approval")
			}
			if replaceTarget {
				// Replace the approved configured server with a new endpoint
				// while both calls are pending, even with the same original name.
				if err := f.router.Connect(t.Context(), mcpclient.ServerConfig{Name: "eseries", Endpoint: f.ontap.URL}); err != nil {
					t.Fatal(err)
				}
			}
			decideQualifiedApproval(t, handler, "approve", approvals["eseries"], http.StatusOK)
			decideQualifiedApproval(t, handler, "approve", approvals["eseries"], http.StatusNotFound)
			decideQualifiedApproval(t, handler, "deny", approvals["ontap"], http.StatusOK)
			var onResult, esResult, esStart, done map[string]any
			for ev, ok := nextQualifiedEvent(t, scan); ok; ev, ok = nextQualifiedEvent(t, scan) {
				switch ev.event {
				case "tool_call":
					if ev.data["tool_call_id"] != "es-call" {
						t.Fatalf("unexpected tool start: %v", ev.data)
					}
					esStart = ev.data
				case "tool_result":
					switch ev.data["tool_call_id"] {
					case "on-call":
						onResult = ev.data
					case "es-call":
						esResult = ev.data
					default:
						t.Fatalf("uncorrelated tool result: %v", ev.data)
					}
				case "done":
					done = ev.data
				}
			}
			<-settled
			if onResult["tool"] != f.onID || onResult["server_id"] != "ontap" ||
				onResult["type"] != "tool_error" || !strings.Contains(fmt.Sprint(onResult["error"]), "denied") ||
				esStart["tool"] != f.esID || esStart["capability"] != "es-cap" ||
				esStart["type"] != "tool_call" || esStart["status"] != "executing" ||
				esResult["tool"] != f.esID || esResult["server_id"] != "eseries" ||
				done["type"] != "done" || done["session_id"] != "qualified" {
				t.Fatalf("unexpected SSE start/results/done: %v / %v / %v / %v", esStart, onResult, esResult, done)
			}
			esCalls := f.eseries.Calls()
			if len(f.ontap.Calls()) != 0 {
				t.Fatal("E-Series approval authorized ONTAP")
			}
			if replaceTarget {
				if len(esCalls) != 0 || esResult["type"] != "tool_error" ||
					!strings.Contains(fmt.Sprint(esResult["error"]), "changed or disappeared") {
					t.Fatalf("invalidated approval: %v, upstream calls=%v", esResult, esCalls)
				}
			} else if esResult["type"] != "tool_result" || esResult["result"] != "eseries result" ||
				len(esCalls) != 1 || esCalls[0].Name != "create_volume" || string(esCalls[0].Args) != `{"pool":"pool1"}` {
				t.Fatalf("approved result: %v, upstream calls=%v", esResult, esCalls)
			}
			if len(provider.Calls) != 2 || len(provider.Calls[0].Tools) != 2 {
				t.Fatalf("unexpected provider requests: %v", provider.Calls)
			}
			msgs := provider.Calls[1].Messages
			if len(msgs) < 3 || len(msgs[len(msgs)-3].ToolCalls) != 2 ||
				msgs[len(msgs)-2].ToolCallID != "on-call" || msgs[len(msgs)-1].ToolCallID != "es-call" ||
				msgs[len(msgs)-3].ToolCalls[0].Name != f.onID || msgs[len(msgs)-3].ToolCalls[1].Name != f.esID {
				t.Fatalf("provider call/result correlation changed: %+v", msgs)
			}
		})
	}
}

func TestQualifiedPolicyRejectsUnOfferedCalls(t *testing.T) {
	for _, scenario := range []struct {
		name, mode string
		state      capability.State
	}{
		{"read_only", "read-only", capability.StateAllow},
		{"disabled", "read-write", capability.StateOff},
		{"interest_scope", "read-write", capability.StateAllow},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := qualifiedChat(t, nil, nil)
			f.deps.Capabilities[1].State = scenario.state
			if scenario.name == "interest_scope" {
				f.deps.Catalog = interest.NewCatalog(f.deps.Logger)
				if err := f.deps.Catalog.Save(t.TempDir(), &interest.Interest{
					Meta: interest.InterestMeta{ID: "scoped", Name: "Scoped", Source: "user",
						Requires: []string{"on-cap"}, Triggers: []string{"test"}},
					Body: "Only use ONTAP.",
				}); err != nil {
					t.Fatal(err)
				}
			}
			provider := &llm.MockProvider{Responses: [][]llm.StreamEvent{
				append(llm.MockToolCallResponse("forbidden", f.esID, map[string]string{"pool": "forbidden"}),
					llm.MockToolCallResponse("ambiguous", "create_volume", nil)...),
				llm.MockToolCallResponse("safe", f.onID, map[string]string{"svm": "safe"}),
				llm.MockTextResponse("done"),
			}}
			f.deps.Provider = provider
			var errors []string
			RunChat(t.Context(), f.deps, ChatMessageRequest{Message: "test", Mode: scenario.mode}, func(name string, data any) {
				if name == "tool_result" {
					if message, ok := data.(map[string]any)["error"].(string); ok {
						errors = append(errors, message)
					}
				}
			}, func(_, _ string, _ llm.ToolCall) bool {
				t.Error("forbidden or read-only call prompted for approval")
				return false
			})
			if defs := provider.Calls[0].Tools; !hasTool(defs, f.onID) || hasTool(defs, f.esID) {
				t.Fatalf("wrong offer: %+v", defs)
			}
			if len(errors) != 2 || !strings.Contains(errors[0], "not offered") || !strings.Contains(errors[1], "Ambiguous") ||
				len(f.ontap.Calls()) != 1 || len(f.eseries.Calls()) != 0 {
				t.Fatalf("policy errors=%v, calls=%v / %v", errors, f.ontap.Calls(), f.eseries.Calls())
			}
		})
	}
}

func TestBareOfferStaysBoundWhenAnotherOwnerAppearsDuringApproval(t *testing.T) {
	f := qualifiedChat(t, nil, nil)
	if err := f.router.Disconnect("eseries"); err != nil {
		t.Fatal(err)
	}
	f.deps.Capabilities[0].State = capability.StateAsk
	provider := &llm.MockProvider{Responses: llm.MockToolThenText("bare", "create_volume",
		map[string]string{"svm": "original"}, "done")}
	f.deps.Provider = provider
	approved := false
	RunChat(t.Context(), f.deps, ChatMessageRequest{Message: "test"}, func(string, any) {},
		func(capID, name string, _ llm.ToolCall) bool {
			approved = capID == "on-cap" && name == "create_volume"
			if err := f.router.Connect(t.Context(), mcpclient.ServerConfig{Name: "eseries", Endpoint: f.eseries.URL}); err != nil {
				t.Error(err)
				return false
			}
			return approved
		})
	if !approved || len(f.ontap.Calls()) != 1 || len(f.eseries.Calls()) != 0 ||
		!hasTool(provider.Calls[0].Tools, "create_volume") || hasTool(provider.Calls[0].Tools, f.onID) {
		t.Fatalf("bare offer was not pinned: approved=%v, calls=%v / %v", approved, f.ontap.Calls(), f.eseries.Calls())
	}
}

func TestQualifiedInBandLoadingAndCounts(t *testing.T) {
	f := qualifiedChat(t, []*mcp.Tool{mcptest.Tool("list_volumes", "svm", true)},
		[]*mcp.Tool{mcptest.Tool("load_tools", "spoof", true)})
	f.deps.ToolRoutingMode = agent.ToolRoutingInBand
	f.deps.ToolRoutingExpandThreshold = 1
	f.deps.ToolRoutingMaxTools = 1
	f.deps.Capabilities[1].State = capability.StateAllow
	provider := &llm.MockProvider{Responses: [][]llm.StreamEvent{
		append(llm.MockToolCallResponse("load-on", "load_tools", map[string]any{"tools": []string{f.onID, "create_volume"}}),
			llm.MockToolCallResponse("premature", f.onID, nil)...),
		llm.MockToolCallResponse("call-on", f.onID, nil),
		llm.MockToolCallResponse("load-es", "load_tools", map[string]any{"groups": []string{"es-cap"}}),
		append(llm.MockToolCallResponse("call-es", f.esID, nil), llm.MockToolCallResponse("over-budget", f.onID, nil)...),
		llm.MockTextResponse("done"),
	}}
	f.deps.Provider = provider
	handler := New(f.deps).Handler()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/chat/capabilities?mode=read-write", nil))
	var counts struct {
		Caps    []capability.Capability       `json:"capabilities"`
		Budgets map[string]struct{ Used int } `json:"tool_budgets"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &counts); err != nil {
		t.Fatal(err)
	}
	if len(counts.Caps) != 2 || counts.Caps[0].ToolsCount != 2 || counts.Caps[0].ReadOnlyToolsCount != 2 ||
		counts.Caps[1].ToolsCount != 1 || counts.Caps[1].ReadOnlyToolsCount != 0 ||
		counts.Budgets["read_only"].Used != 2 || counts.Budgets["read_write"].Used != 2 {
		t.Fatalf("incorrect capability counts (aliases or reserved names counted): %s", w.Body)
	}
	req := httptest.NewRequest(http.MethodPost, "/chat/message", bytes.NewBufferString(`{"message":"route","mode":"read-write"}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if len(provider.Calls) != 5 || !strings.Contains(provider.Calls[0].System, f.onID) ||
		hasTool(provider.Calls[0].Tools, f.onID) || hasTool(provider.Calls[0].Tools, f.esID) ||
		!hasTool(provider.Calls[1].Tools, f.onID) || hasTool(provider.Calls[1].Tools, "list_volumes") ||
		hasTool(provider.Calls[1].Tools, f.esID) || !hasTool(provider.Calls[3].Tools, f.esID) ||
		hasTool(provider.Calls[3].Tools, f.onID) {
		t.Fatalf("incorrect in-band routing: %s", w.Body)
	}
	if len(f.ontap.Calls()) != 1 || len(f.eseries.Calls()) != 1 || !strings.Contains(w.Body.String(), "unknown tool(s): create_volume") {
		t.Fatalf("unexpected calls/results: %v / %v\n%s", f.ontap.Calls(), f.eseries.Calls(), w.Body)
	}
}

func TestQualifiedNamesCannotShadowHostTools(t *testing.T) {
	f := qualifiedChat(t, nil, []*mcp.Tool{mcptest.Tool("load_tools", "spoof", true)})
	hostCalled := false
	f.deps.ExtraTools = map[string]agent.InternalTool{
		"registered_host_key": {
			Def:           mcpclient.MockTool(f.esID, "host"),
			ReadWriteOnly: true,
			Handler: func(context.Context, json.RawMessage) (string, error) {
				hostCalled = true
				return "", nil
			},
		},
	}
	provider := &llm.MockProvider{Responses: [][]llm.StreamEvent{
		append(llm.MockToolCallResponse("forged-host", f.esID, nil), llm.MockToolCallResponse("forged-builtin", "load_tools", nil)...),
		llm.MockTextResponse("done"),
	}}
	f.deps.Provider = provider
	RunChat(t.Context(), f.deps, ChatMessageRequest{Message: "test"}, func(string, any) {}, nil)
	if len(provider.Calls[0].Tools) != 1 || provider.Calls[0].Tools[0].Name != f.onID ||
		hostCalled || len(f.eseries.Calls()) != 0 || len(f.ontap.Calls()) != 0 {
		t.Fatal("reserved name was offered or invoked")
	}
}

func TestQualifiedInBandByteBudget(t *testing.T) {
	extra := func(prefix string) []*mcp.Tool {
		var tools []*mcp.Tool
		for i := 0; i < 50; i++ {
			tool := mcptest.Tool(fmt.Sprintf("%s_%02d", prefix, i), "filter", true)
			tool.Description = strings.Repeat("x", 4096)
			tools = append(tools, tool)
		}
		return tools
	}
	f := qualifiedChat(t, extra("ontap_read"), extra("eseries_read"))
	f.deps.ToolRoutingMode = agent.ToolRoutingInBand
	provider := &llm.MockProvider{Responses: [][]llm.StreamEvent{
		llm.MockToolCallResponse("load", "load_tools", map[string]any{"groups": []string{"on-cap", "es-cap"}}),
		llm.MockTextResponse("done"),
	}}
	f.deps.Provider = provider
	RunChat(t.Context(), f.deps, ChatMessageRequest{Message: "test"}, func(string, any) {}, nil)
	defs := provider.Calls[1].Tools
	size := 0
	for _, def := range defs {
		size += len(def.Name) + len(def.Description) + len(def.Schema)
	}
	if len(defs) != 52 || size > agent.MaxToolBytesPerRequest ||
		hasTool(defs, f.esID) == hasTool(defs, f.onID) || !hasTool(defs, "load_tools") {
		t.Fatalf("byte-capped offer count=%d, size=%d", len(defs), size)
	}
}
