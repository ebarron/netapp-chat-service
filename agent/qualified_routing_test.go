package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ebarron/netapp-chat-service/capability"
	"github.com/ebarron/netapp-chat-service/llm"
	"github.com/ebarron/netapp-chat-service/mcpclient"
)

// This host implements only the original ToolRouter interface.
type legacyCustomRouter struct {
	calls []llm.ToolCall
}

var _ mcpclient.ToolRouter = (*legacyCustomRouter)(nil)

func (r *legacyCustomRouter) Tools() []llm.ToolDef {
	return []llm.ToolDef{mcpclient.MockReadOnlyTool("lookup", "Read a record")}
}
func (r *legacyCustomRouter) CallTool(_ context.Context, tc llm.ToolCall) (string, error) {
	r.calls = append(r.calls, tc)
	return "record from legacy router", nil
}
func (*legacyCustomRouter) ToolMap() map[string]string                              { return map[string]string{"lookup": "legacy"} }
func (*legacyCustomRouter) ConnectedServers() []string                              { return []string{"legacy"} }
func (*legacyCustomRouter) CollectForwardableHeaders(http.Header) map[string]string { return nil }

func TestLegacyCustomRouterAndHistoricalCalls(t *testing.T) {
	router := &legacyCustomRouter{}
	provider := &llm.MockProvider{Responses: [][]llm.StreamEvent{
		append(llm.MockToolCallResponse("forged", "old_name", nil), llm.MockToolCallResponse("new", "lookup", map[string]string{"name": "new"})...),
		llm.MockTextResponse("done"),
	}}
	history := []llm.Message{
		{Role: llm.RoleUser, Content: "previous request"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "previous", Name: "old_name", Input: json.RawMessage(`{}`)}}},
		{Role: llm.RoleTool, ToolCallID: "previous", Content: "old result"},
		{Role: llm.RoleAssistant, Content: "previous answer"},
		{Role: llm.RoleUser, Content: "new request"},
	}
	a := New(provider, router,
		WithToolServerMap(map[string]string{"lookup": "legacy-cap"}),
		WithCapabilityFilter(capability.CapabilityMap{"legacy-cap": capability.StateAsk}, "read-only"),
		WithApprovalFunc(func(capID, name string, tc llm.ToolCall) bool {
			if capID != "legacy-cap" || name != "lookup" || tc.ID != "new" {
				t.Errorf("legacy approval changed: %q, %q, %v", capID, name, tc)
			}
			// Even a callback that mutates its copy cannot change the call.
			copy(tc.Input, `{"name":"old"}`)
			return true
		}),
	)
	collectEvents(t, a, history)
	if len(provider.Calls[0].Tools) != 1 || provider.Calls[0].Tools[0].Name != "lookup" ||
		provider.Calls[0].Messages[1].ToolCalls[0].Name != "old_name" {
		t.Fatal("legacy tool or previous history was changed")
	}
	if len(router.calls) != 1 || router.calls[0].Name != "lookup" || router.calls[0].ID != "new" ||
		string(router.calls[0].Input) != `{"name":"new"}` {
		t.Fatalf("legacy invocation = %+v", router.calls)
	}
	results := provider.Calls[1].Messages
	if results[len(results)-2].ToolCallID != "forged" || !strings.Contains(results[len(results)-2].Content, "not offered") ||
		results[len(results)-1].ToolCallID != "new" {
		t.Fatalf("unexpected correlated history: %+v", results)
	}
}

func TestServerAwareApprovalCompatibility(t *testing.T) {
	router := &legacyCustomRouter{}
	provider := &llm.MockProvider{Responses: llm.MockToolThenText("server-call", "lookup",
		map[string]string{"name": "original"}, "done")}
	var usedServerCallback bool
	a := New(provider, router,
		WithToolServerMap(map[string]string{"lookup": "legacy-cap"}),
		WithCapabilityFilter(capability.CapabilityMap{"legacy-cap": capability.StateAsk}, "read-only"),
		WithApprovalFunc(func(string, string, llm.ToolCall) bool {
			t.Error("legacy callback ran instead of server-aware callback")
			return false
		}),
		WithServerApprovalFunc(func(capID, serverID string, tc llm.ToolCall) bool {
			usedServerCallback = true
			if capID != "legacy-cap" || serverID != "legacy" || tc.Name != "lookup" || tc.ID != "server-call" ||
				string(tc.Input) != `{"name":"original"}` {
				t.Errorf("server-aware contract changed: %q, %q, %+v", capID, serverID, tc)
			}
			copy(tc.Input, `{}`)
			return true
		}),
	)
	collectEvents(t, a, []llm.Message{{Role: llm.RoleUser, Content: "test"}})
	if !usedServerCallback || len(router.calls) != 1 || string(router.calls[0].Input) != `{"name":"original"}` {
		t.Fatal("server-aware approval failed to preserve the bound call")
	}
}
