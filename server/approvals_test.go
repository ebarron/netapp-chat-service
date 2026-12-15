package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ebarron/netapp-chat-service/agent"
	"github.com/ebarron/netapp-chat-service/capability"
	"github.com/ebarron/netapp-chat-service/internal/mcptest"
	"github.com/ebarron/netapp-chat-service/llm"
	"github.com/ebarron/netapp-chat-service/session"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func modifyTool() *mcp.Tool {
	tool := mcptest.Tool("modify_volume", "operation", false)
	tool.InputSchema = map[string]any{"type": "object"}
	destructive := true
	tool.Annotations.DestructiveHint = &destructive
	return tool
}

func describeFixtureCall(_ context.Context, call agent.ApprovalRequest) (string, string) {
	if call.ServerID != "eseries" || call.OriginalName != "modify_volume" {
		return "", ""
	}
	var args struct{ Operation, Volume, Array string }
	if json.Unmarshal(call.Call.Input, &args) != nil || args.Volume == "" || args.Array == "" {
		return "", ""
	}
	actions := map[string]string{"delete": "Delete volume", "update": "Update volume"}
	if action := actions[args.Operation]; action != "" {
		return action, args.Volume + " on " + args.Array
	}
	return "", ""
}

func TestApprovalReceiptHTTP(t *testing.T) {
	const secret = "SYNTHETIC_OMIT_FROM_LOG_AND_RECEIPT"
	f := qualifiedChat(t, []*mcp.Tool{modifyTool()}, []*mcp.Tool{modifyTool()})
	f.deps.Capabilities[0].State = capability.StateAsk
	var logs bytes.Buffer
	f.deps.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var calls []llm.StreamEvent
	for _, route := range f.router.ToolRoutes() {
		if route.OriginalName != "modify_volume" {
			continue
		}
		for _, operation := range []string{"delete", "update"} {
			calls = append(calls, llm.MockToolCallResponse(route.ServerID+"-"+operation, route.Definition.Name,
				map[string]string{"operation": operation, "volume": "fixture-volume-1", "array": "fixture-array-1", "credential": secret})...)
		}
	}
	f.deps.Provider = &llm.MockProvider{Responses: [][]llm.StreamEvent{calls, llm.MockTextResponse("finished")}}
	type actorKey struct{}
	srv := NewWithOptions(f.deps,
		WithApprovalDescriber(func(ctx context.Context, call agent.ApprovalRequest) (string, string) {
			action, target := describeFixtureCall(ctx, call)
			copy(call.Call.Input, "ignored mutation")
			return action, target
		}),
		WithApprovalActor(func(r *http.Request) string {
			value, _ := r.Context().Value(actorKey{}).(string)
			return value
		}),
	)
	handler := srv.Handler()
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	scan := startQualifiedChat(t, httpServer.URL, `{"message":"test","session_id":"receipt-session","mode":"read-write","approval_protocol":"receipts-v1"}`)

	prompts := make(map[string]capturedSSE)
	for len(prompts) < 4 {
		ev, ok := nextQualifiedEvent(t, scan)
		if !ok {
			t.Fatal("stream ended before all proposals")
		}
		if ev.event != "tool_approval_required" {
			continue
		}
		d := ev.data
		id := d["tool_call_id"].(string)
		details := d["details"].(map[string]any)
		if d["session_id"] != "receipt-session" || d["approval_protocol"] != ApprovalReceiptProtocol ||
			d["original_tool"] != "modify_volume" || !strings.HasPrefix(id, fmt.Sprint(d["server_id"])+"-") ||
			details["destructive_hint"] != true {
			t.Fatalf("bad proposal: %v", d)
		}
		switch id {
		case "eseries-delete", "eseries-update":
			want := "Update volume"
			if id == "eseries-delete" {
				want = "Delete volume"
			}
			if details["action"] != want || details["target"] != "fixture-volume-1 on fixture-array-1" {
				t.Fatalf("incorrect description: %v", details)
			}
		default:
			if details["action"] != nil || details["target"] != nil {
				t.Fatalf("inferred a description on wrong server: %v", details)
			}
		}
		prompts[id] = ev
	}
	if len(f.eseries.Calls())+len(f.ontap.Calls()) != 0 {
		t.Fatal("executed before a decision")
	}

	type decisionResponse struct {
		Message string                  `json:"message"`
		Receipt session.ApprovalReceipt `json:"receipt"`
	}
	decision := func(action, callID, sessionID, submittedCallID, actor string) (int, decisionResponse) {
		body := fmt.Sprintf(`{"approval_id":%q,"approval_protocol":"receipts-v1","session_id":%q,"tool_call_id":%q,"actor":"forged"}`,
			prompts[callID].data["approval_id"], sessionID, submittedCallID)
		r := httptest.NewRequest(http.MethodPost, "/chat/"+action, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-User", "untrusted")
		r = r.WithContext(context.WithValue(r.Context(), actorKey{}, actor))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var data decisionResponse
		if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || strings.Contains(w.Body.String(), secret) {
			t.Errorf("unsafe or malformed decision reply: %s (%v)", w.Body, err)
		}
		return w.Code, data
	}
	if status, _ := decision("approve", "eseries-delete", "other-session", "eseries-delete", ""); status != http.StatusNotFound {
		t.Fatalf("wrong session matched: %d", status)
	}
	if status, _ := decision("approve", "eseries-delete", "receipt-session", "eseries-update", ""); status != http.StatusNotFound {
		t.Fatalf("wrong call matched: %d", status)
	}
	decideQualifiedApproval(t, handler, "approve", prompts["eseries-delete"].data["approval_id"].(string), http.StatusNotFound)
	receipts := make(map[string]session.ApprovalReceipt)
	for id, prompt := range prompts {
		action, v, status, actor := "deny", session.ApprovalDenied, http.StatusOK, ""
		if id == "eseries-delete" {
			action, v, actor = "approve", session.ApprovalApproved, "authenticated-operator"
		}
		gotStatus, got := decision(action, id, "receipt-session", id, actor)
		if gotStatus != status || got.Receipt.Decision != v || got.Receipt.Actor != actor ||
			got.Receipt.ApprovalID != prompt.data["approval_id"] || got.Receipt.ToolCallID != id ||
			got.Receipt.ServerID != prompt.data["server_id"] || got.Receipt.Tool != "modify_volume" ||
			time.Since(got.Receipt.DecidedAt) > time.Minute {
			t.Fatalf("wrong decision: %d %+v", gotStatus, got)
		}
		receipts[id] = got.Receipt
	}
	var wg sync.WaitGroup
	for _, action := range []string{"approve", "deny", "approve", "deny"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gotStatus, retry := decision(action, "eseries-delete", "receipt-session", "eseries-delete", "different-actor")
			wantStatus := http.StatusOK
			if action == "deny" {
				wantStatus = http.StatusConflict
			}
			if gotStatus != wantStatus || retry.Receipt != receipts["eseries-delete"] {
				t.Errorf("decision changed on retry: %d %+v", gotStatus, retry)
			}
		}()
	}
	wg.Wait()
	streamReceipts := make(map[string]bool)
	for ev, ok := nextQualifiedEvent(t, scan); ok; ev, ok = nextQualifiedEvent(t, scan) {
		switch ev.event {
		case "approval_decision":
			var receipt session.ApprovalReceipt
			raw, _ := json.Marshal(ev.data["receipt"])
			if err := json.Unmarshal(raw, &receipt); err != nil || receipt != receipts[receipt.ToolCallID] ||
				strings.Contains(string(raw), secret) || streamReceipts[receipt.ToolCallID] {
				t.Fatalf("wrong receipt SSE: %v", ev.data)
			}
			streamReceipts[receipt.ToolCallID] = true
		case "tool_call", "tool_result":
			if !streamReceipts[fmt.Sprint(ev.data["tool_call_id"])] {
				t.Fatalf("execution event arrived before its decision: %v", ev)
			}
		}
	}
	gotCalls := f.eseries.Calls()
	if len(streamReceipts) != 4 || len(f.ontap.Calls()) != 0 || len(gotCalls) != 1 ||
		gotCalls[0].Name != "modify_volume" || !strings.Contains(string(gotCalls[0].Args), `"operation":"delete"`) ||
		!strings.Contains(string(gotCalls[0].Args), secret) || strings.Contains(logs.String(), secret) {
		t.Fatalf("wrong invocation or log redaction; receipts=%v calls=%d", streamReceipts, len(gotCalls))
	}

	getReceipts := func() []session.ApprovalReceipt {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/chat/approval-receipts?session_id=receipt-session", nil))
		var data struct{ Receipts []session.ApprovalReceipt }
		if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || w.Code != http.StatusOK ||
			w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), secret) {
			t.Fatalf("bad retrieval: %d %s", w.Code, w.Body)
		}
		return data.Receipts
	}
	if got := getReceipts(); len(got) != 4 {
		t.Fatalf("missing retained receipts: %v", got)
	}
	r := httptest.NewRequest(http.MethodDelete, "/chat/session", strings.NewReader(`{"session_id":"receipt-session"}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK || len(getReceipts()) != 0 {
		t.Fatal("removed session retained receipts")
	}
	if status, _ := decision("approve", "eseries-delete", "receipt-session", "eseries-delete", ""); status != http.StatusNotFound {
		t.Fatalf("deleted session accepted retry: %d", status)
	}
}

func TestApprovalReceiptEmbeddingAndAllowMode(t *testing.T) {
	for _, state := range []capability.State{capability.StateAsk, capability.StateAskOnWrite, capability.StateAllow, capability.StateOff} {
		t.Run(string(state), func(t *testing.T) {
			f := qualifiedChat(t, nil, []*mcp.Tool{modifyTool()})
			f.deps.Capabilities[1].State = state
			f.deps.Provider = &llm.MockProvider{Responses: llm.MockToolThenText("embed-call", "modify_volume",
				map[string]string{"operation": "update", "volume": "one", "array": "array"}, "finished")}
			var order []string
			RunChatWithApproval(t.Context(), f.deps, ChatMessageRequest{Message: "test", Mode: "read-write", SessionID: "embed"},
				func(event string, _ any) { order = append(order, event) },
				ApprovalIntegration{
					Describe: describeFixtureCall,
					Decide: func(_ context.Context, p ApprovalProposal) ApprovalResolution {
						if p.SessionID != "embed" || p.BoundCall.ServerID != "eseries" ||
							p.BoundCall.Call.ID != "embed-call" || p.Details.Action != "Update volume" {
							t.Errorf("bad embedding proposal: %+v", p)
						}
						copy(p.BoundCall.Call.Input, "ignored mutation")
						return ApprovalResolution{Decision: session.ApprovalApproved, Actor: "trusted host"}
					},
				}, RunChatOptions{})
			history := f.deps.Sessions.Get("embed").ApprovalReceipts()
			calls := f.eseries.Calls()
			if state == capability.StateAsk || state == capability.StateAskOnWrite {
				if len(history) != 1 || history[0].Actor != "trusted host" ||
					!strings.Contains(strings.Join(order, ","), "tool_approval_required,approval_decision,tool_call,tool_result") {
					t.Fatalf("unexpected embedded receipt/order: %v %v", history, order)
				}
			} else if len(history) != 0 || strings.Contains(strings.Join(order, ","), "approval") {
				t.Fatalf("hint changed capability policy: %v %v", history, order)
			}
			if state == capability.StateOff && len(calls) != 0 {
				t.Fatal("off tool was called")
			}
			if state != capability.StateOff && (len(calls) != 1 || !strings.Contains(string(calls[0].Args), `"operation":"update"`)) {
				t.Fatalf("wrong embedding calls: %v", calls)
			}
		})
	}
}

func TestApprovalDeadlineAndCanceledStreamRejectDecisions(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		f := qualifiedChat(t, nil, nil)
		s := New(f.deps)
		sess := f.deps.Sessions.GetOrCreate("expiring")
		ctx, cancel := context.WithCancel(t.Context())
		p := &pendingHTTPApproval{
			proposal: makeProposal(ctx, sess.ID, agent.ApprovalRequest{Call: llm.ToolCall{ID: "id"}}, nil),
			sess:     sess, rich: true, ctx: ctx, deadline: time.Now().Add(-time.Second), result: make(chan bool, 1),
		}
		if canceled {
			p.deadline = time.Now().Add(time.Hour)
			cancel()
		}
		pendingApprovals.Store(s.scope(p.proposal.ApprovalID), p)
		r := httptest.NewRequest(http.MethodPost, "/chat/approve", strings.NewReader(fmt.Sprintf(
			`{"approval_id":%q,"approval_protocol":"receipts-v1","session_id":"expiring","tool_call_id":"id"}`, p.proposal.ApprovalID)))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Errorf("unavailable approval accepted: %d %s", w.Code, w.Body)
		}
		if len(sess.ApprovalReceipts()) != 0 || len(p.result) != 0 {
			t.Error("recorded a decision for an unavailable call")
		}
		pendingApprovals.Delete(s.scope(p.proposal.ApprovalID))
		cancel()
	}
}

func TestConcurrentFirstApprovalDecisionWins(t *testing.T) {
	s := New(qualifiedChat(t, nil, nil).deps)
	sess := s.deps.Sessions.GetOrCreate("concurrent")
	p := &pendingHTTPApproval{
		proposal: makeProposal(t.Context(), sess.ID, agent.ApprovalRequest{Call: llm.ToolCall{ID: "call"}}, nil),
		sess:     sess, rich: true, ctx: t.Context(), deadline: time.Now().Add(time.Hour), result: make(chan bool, 1),
	}
	key := s.scope(p.proposal.ApprovalID)
	pendingApprovals.Store(key, p)
	defer pendingApprovals.Delete(key)
	start := make(chan struct{})
	statuses := make(chan int, 2)
	for i, action := range []string{"approve", "deny"} {
		go func() {
			<-start
			r := httptest.NewRequest(http.MethodPost, "/chat/"+action, strings.NewReader(fmt.Sprintf(
				`{"approval_id":%q,"approval_protocol":"receipts-v1","session_id":"concurrent","tool_call_id":"call"}`, p.proposal.ApprovalID)))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			// A second handler using the same session manager shares the
			// decision state, as in hosts mounting methods independently.
			handler := s
			if i == 1 {
				handler = New(s.deps)
			}
			handler.Handler().ServeHTTP(w, r)
			statuses <- w.Code
		}()
	}
	close(start)
	first, second := <-statuses, <-statuses
	if first+second != http.StatusOK+http.StatusConflict {
		t.Fatalf("expected one acceptance and one conflict, got %d and %d", first, second)
	}
	receipts := sess.ApprovalReceipts()
	if len(receipts) != 1 || len(p.result) != 1 || <-p.result != (receipts[0].Decision == session.ApprovalApproved) {
		t.Fatalf("decision signaled more than once or contradicted receipt: %v", receipts)
	}
}
