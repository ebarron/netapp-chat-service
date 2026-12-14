package mcpclient

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ebarron/netapp-chat-service/internal/mcptest"
	"github.com/ebarron/netapp-chat-service/llm"
)

func testRouter(t *testing.T, configs ...ServerConfig) (*Router, context.Context) {
	t.Helper()
	r := NewRouter(discardLogger())
	t.Cleanup(func() { _ = r.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	for _, cfg := range configs {
		connectTestServer(t, r, ctx, cfg)
	}
	return r, ctx
}

func connectTestServer(t *testing.T, r *Router, ctx context.Context, cfg ServerConfig) {
	t.Helper()
	if err := r.Connect(ctx, cfg); err != nil {
		t.Fatal(err)
	}
}

func TestQualifiedRoutingRealServers(t *testing.T) {
	ontap := mcptest.New(t, "ontap result", nil, mcptest.Tool("create_volume", "svm", false))
	eseries := mcptest.New(t, "eseries result", nil, mcptest.Tool("create_volume", "pool", false))
	o := ServerConfig{Name: "ontap", Endpoint: ontap.URL, ReadOnlyTools: []string{"create_volume"}}
	e := ServerConfig{Name: "eseries", Endpoint: eseries.URL}
	r, ctx := testRouter(t, o)
	if len(r.Tools()) != 1 || r.Tools()[0].Name != "create_volume" || r.ToolMap()["create_volume"] != o.Name {
		t.Fatalf("single server bare compatibility: %+v, %v", r.Tools(), r.ToolMap())
	}
	call := func(router *Router, name, args, want string) {
		t.Helper()
		if got, err := router.CallTool(ctx, llm.ToolCall{Name: name, Input: json.RawMessage(args)}); err != nil || got != want {
			t.Fatalf("call %q = %q, %v, want %q", name, got, err, want)
		}
	}
	call(r, "create_volume", `{"svm":"bare"}`, "ontap result")
	connectTestServer(t, r, ctx, e)
	names := make(map[string]string)
	for _, route := range r.ToolRoutes() {
		names[route.ServerID] = route.Definition.Name
		def := route.Definition
		property := "pool"
		if route.ServerID == o.Name {
			property = "svm"
		}
		if route.OriginalName != "create_volume" || def.Name == "create_volume" ||
			!strings.Contains(string(def.Schema), `"`+property+`"`) ||
			def.Description != "Tool with "+property || def.ReadOnlyHint != (route.ServerID == o.Name) {
			t.Fatalf("unexpected definition for %q: %+v", route.ServerID, def)
		}
	}
	if names[o.Name] == "" || names[e.Name] == "" || names[o.Name] == names[e.Name] || len(r.ToolMap()) != 2 {
		t.Fatalf("collision was not qualified: %v, %v", names, r.ToolMap())
	}
	_, err := r.CallTool(ctx, llm.ToolCall{Name: "create_volume"})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") ||
		!strings.Contains(err.Error(), names[o.Name]) || !strings.Contains(err.Error(), names[e.Name]) {
		t.Fatalf("expected actionable ambiguity: %v", err)
	}
	if len(ontap.Calls()) != 1 || len(eseries.Calls()) != 0 {
		t.Fatal("ambiguous name reached an upstream")
	}
	call(r, names[o.Name], `{"svm":"svm1","large":9007199254740993}`, "ontap result")
	call(r, names[e.Name], `{"pool":"pool1"}`, "eseries result")
	if got := ontap.Calls(); len(got) != 2 || got[1].Name != "create_volume" ||
		string(got[1].Args) != `{"large":9007199254740993,"svm":"svm1"}` {
		t.Fatalf("ONTAP calls = %+v", got)
	}
	if got := eseries.Calls(); len(got) != 1 || got[0].Name != "create_volume" || string(got[0].Args) != `{"pool":"pool1"}` {
		t.Fatalf("E-Series calls = %+v", got)
	}
	// A provisioning caller inspects the exact schema and uses its bound route.
	scoped, ok := r.LookupTool(o.Name, "create_volume")
	if !ok || !strings.Contains(string(scoped.Definition.Schema), `"svm"`) || scoped.Definition.Name != "create_volume" {
		t.Fatalf("scoped lookup = %+v, %v", scoped, ok)
	}
	if _, ok := r.LookupTool(e.Name, names[e.Name]); ok {
		t.Fatal("scoped lookup accepted a provider alias in place of the MCP name")
	}
	if got, err := scoped.CallTool(ctx, llm.ToolCall{Name: names[e.Name], Input: json.RawMessage(`{"svm":"scoped"}`)}); err != nil || got != "ontap result" {
		t.Fatalf("scoped call = %q, %v", got, err)
	}

	reversed, _ := testRouter(t, e, o)
	if !reflect.DeepEqual(reversed.ToolMap(), r.ToolMap()) {
		t.Fatalf("connect order changed names: %v vs %v", reversed.ToolMap(), r.ToolMap())
	}
	call(reversed, names[e.Name], `{"pool":"reversed"}`, "eseries result")
	call(reversed, names[o.Name], `{"svm":"reversed"}`, "ontap result")
	if err := r.Disconnect(o.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CallTool(ctx, llm.ToolCall{Name: names[o.Name]}); err == nil {
		t.Fatal("stale qualified ID was accepted")
	}
	call(r, names[e.Name], `{"pool":"still active"}`, "eseries result")
	connectTestServer(t, r, ctx, o)
	if !reflect.DeepEqual(reversed.ToolMap(), r.ToolMap()) {
		t.Fatalf("reconnect changed qualified names: %v vs %v", reversed.ToolMap(), r.ToolMap())
	}
	if _, err := scoped.CallTool(ctx, llm.ToolCall{}); err == nil || !strings.Contains(err.Error(), "changed or disappeared") {
		t.Fatalf("old bound route after reconnect = %v", err)
	}
	call(r, names[o.Name], `{"svm":"reconnected"}`, "ontap result")
}

func TestStableIDsDoNotShadowRawNames(t *testing.T) {
	longTool := strings.Repeat("x", 64)
	serverA, serverB := strings.Repeat("z", 40)+"/a", strings.Repeat("z", 40)+":a"
	staleID := qualifiedName(toolKey{serverA, longTool})
	a := mcptest.New(t, "a", nil, mcptest.Tool(longTool, "a", true))
	b := mcptest.New(t, "b", nil, mcptest.Tool(longTool, "b", true))
	c := mcptest.New(t, "raw", nil, mcptest.Tool(staleID, "raw", true), mcptest.Tool("noncolliding", "raw", true))
	cfgA := ServerConfig{Name: serverA, Endpoint: a.URL}
	cfgB := ServerConfig{Name: serverB, Endpoint: b.URL}
	cfgC := ServerConfig{Name: "raw", Endpoint: c.URL}
	r, ctx := testRouter(t, cfgC, cfgA)
	if got := r.ToolMap(); len(got) != 3 || got[longTool] != serverA || got["noncolliding"] != "raw" {
		t.Fatalf("noncolliding bare names were changed: %v", got)
	}
	connectTestServer(t, r, ctx, cfgB)
	reversed, _ := testRouter(t, cfgB, cfgA, cfgC)
	if !reflect.DeepEqual(r.ToolMap(), reversed.ToolMap()) || len(r.Tools()) != 4 {
		t.Fatalf("normalization/truncation collision: %v vs %v", r.ToolMap(), reversed.ToolMap())
	}
	for _, route := range r.ToolRoutes() {
		if !validToolNameRe.MatchString(route.Definition.Name) {
			t.Errorf("unsafe name %q", route.Definition.Name)
		}
		want := map[string]string{serverA: "a", serverB: "b", "raw": "raw"}[route.ServerID]
		if got, err := r.CallTool(ctx, llm.ToolCall{Name: route.Definition.Name}); err != nil || got != want {
			t.Fatalf("route %s went to %q, %v; want %q", route.Definition.Name, got, err, want)
		}
	}
	if err := r.Disconnect(serverA); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CallTool(ctx, llm.ToolCall{Name: staleID}); err == nil || len(c.Calls()) != 2 {
		t.Fatalf("stale ID was taken over by raw MCP name: %v, calls=%v", err, c.Calls())
	}
}

func TestPendingBareCallRemainsOnOriginalServer(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseCall := sync.OnceFunc(func() { close(release) })
	defer releaseCall()
	a := mcptest.New(t, "a", func(ctx context.Context) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
		case <-release:
		}
	}, mcptest.Tool("create_volume", "svm", false))
	b := mcptest.New(t, "b", nil, mcptest.Tool("create_volume", "pool", false))
	cfgA := ServerConfig{Name: "ontap", Endpoint: a.URL}
	cfgB := ServerConfig{Name: "eseries", Endpoint: b.URL}
	r, ctx := testRouter(t, cfgA)
	done := make(chan string, 1)
	go func() {
		got, err := r.CallTool(ctx, llm.ToolCall{Name: "create_volume"})
		if err != nil {
			done <- err.Error()
			return
		}
		done <- got
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("call never reached original server")
	}
	// Discovery adds a second owner while the original invocation is pending.
	r.reconcile(ctx, &StaticDiscoverer{Servers: []ServerConfig{cfgB, cfgA}})
	if _, err := r.CallTool(ctx, llm.ToolCall{Name: "create_volume"}); err == nil ||
		!strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("new bare call after topology change = %v", err)
	}
	releaseCall()
	select {
	case got := <-done:
		if got != "a" {
			t.Fatalf("pending call result = %q, want original server result", got)
		}
	case <-ctx.Done():
		t.Fatal("call did not settle after discovery")
	}
	if len(a.Calls()) != 1 || len(b.Calls()) != 0 {
		t.Fatalf("pending call was rerouted: %v / %v", a.Calls(), b.Calls())
	}
}

func TestStaleSessionRetriesOnlyUnchangedTarget(t *testing.T) {
	a := mcptest.New(t, "a", nil, mcptest.Tool("create_volume", "svm", false))
	b := mcptest.New(t, "b", nil, mcptest.Tool("create_volume", "pool", false))
	cfgA := ServerConfig{Name: "ontap", Endpoint: a.URL}
	cfgB := ServerConfig{Name: "eseries", Endpoint: b.URL}
	r, ctx := testRouter(t, cfgA, cfgB)
	route, _ := r.LookupTool(cfgA.Name, "create_volume")
	a.ResetSessions()
	if got, err := route.CallTool(ctx, llm.ToolCall{Input: json.RawMessage(`{"svm":"retry"}`)}); err != nil || got != "a" {
		t.Fatalf("unchanged target after stale session = %q, %v", got, err)
	}
	a.AddTool(mcptest.Tool("create_volume", "changed_schema", true))
	a.ResetSessions()
	if got, err := route.CallTool(ctx, llm.ToolCall{}); err == nil || !strings.Contains(err.Error(), "changed or disappeared") {
		t.Fatalf("changed target after stale session = %q, %v", got, err)
	}
	if len(a.Calls()) != 1 || len(b.Calls()) != 0 {
		t.Fatalf("unexpected retry invocations: %v / %v", a.Calls(), b.Calls())
	}
}
