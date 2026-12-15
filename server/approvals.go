package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ebarron/netapp-chat-service/agent"
	"github.com/ebarron/netapp-chat-service/session"
)

// ApprovalReceiptProtocol is the opt-in HTTP and SSE protocol for receipts.
const ApprovalReceiptProtocol = "receipts-v1"

const approvalTimeout = 5 * time.Minute

// ApprovalDescriber returns safe, plain-text labels for an exact proposed
// call. The action is an imperative phrase (e.g. "Delete volume"); the target
// identifies the resource (e.g. "vol1 on array1"). Return empty labels for
// unknown operations. Do not copy raw input or secrets into either label.
// Describers can be called concurrently. Their return value never gates a call.
type ApprovalDescriber func(context.Context, agent.ApprovalRequest) (action, target string)

// WithApprovalDescriber provides optional structured approval labels to
// clients that negotiate receipts-v1. No describer is required.
func WithApprovalDescriber(describe ApprovalDescriber) Option {
	return func(s *Server) { s.approvalDescriber = describe }
}

// WithApprovalActor resolves the authenticated actor at decision time from
// trusted host middleware. Return empty when there is no verified identity.
// The hook should read verified request context; never trust a client-supplied
// header or JSON field. It does not replace host endpoint authorization.
func WithApprovalActor(actor func(*http.Request) string) Option {
	return func(s *Server) { s.approvalActor = actor }
}

// ApprovalProposal identifies the pending decision an embedding host must
// present and resolve. BoundCall includes a copy of the exact call arguments.
type ApprovalProposal struct {
	ApprovalID string
	SessionID  string
	BoundCall  agent.ApprovalRequest
	Details    session.ApprovalDetails
}

// ApprovalResolution is a decision supplied by a trusted embedding host.
// Zero Decision means no explicit decision (no execution or receipt).
type ApprovalResolution struct {
	Decision session.ApprovalDecision
	Actor    string
}

// ApprovalIntegration opts a custom transport into receipt semantics.
// Decide must honor context cancellation and can be called concurrently.
type ApprovalIntegration struct {
	Describe ApprovalDescriber
	Decide   func(context.Context, ApprovalProposal) ApprovalResolution
}

// RunChatWithApproval runs a turn with approval proposals and authoritative
// receipts on the supplied emitter. The host resolves proposals through
// integration.Decide; HTTP approve/deny handlers are not used by this runner.
// Existing RunChat and RunChatWithOptions callers remain on the old contract.
func RunChatWithApproval(ctx context.Context, deps *ChatDeps, req ChatMessageRequest, emit ChatEmitter, integration ApprovalIntegration, opts RunChatOptions) {
	runChatWithOptions(ctx, deps, req, emit, func(sess *session.Session, ctx context.Context, call agent.ApprovalRequest) bool {
		ctx, cancel := context.WithTimeout(ctx, approvalTimeout)
		defer cancel()
		p := makeProposal(ctx, sess.ID, call, integration.Describe)
		p.emit(emit, true)
		if integration.Decide == nil || ctx.Err() != nil {
			return false
		}
		result := integration.Decide(ctx, p)
		if ctx.Err() != nil {
			return false
		}
		receipt, ok := p.record(sess, result)
		if ok {
			emitApprovalReceipt(emit, receipt)
		}
		return ok && receipt.Decision == session.ApprovalApproved
	}, opts, nil, false)
}

func makeProposal(ctx context.Context, sessionID string, call agent.ApprovalRequest, describe ApprovalDescriber) ApprovalProposal {
	details := session.ApprovalDetails{DestructiveHint: call.DestructiveHint}
	if describe != nil {
		copyOfCall := call
		copyOfCall.Call.Input = bytes.Clone(call.Call.Input)
		action, target := describe(ctx, copyOfCall)
		details.Action = safeApprovalText(action, 80)
		details.Target = safeApprovalText(target, 240)
	}
	return ApprovalProposal{ApprovalID: randomID(), SessionID: sessionID, BoundCall: call, Details: details}
}

func safeApprovalText(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit*utf8.UTFMax || !utf8.ValidString(value) || utf8.RuneCountInString(value) > limit ||
		strings.ContainsFunc(value, func(r rune) bool {
			return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
		}) {
		return ""
	}
	return value
}

func (p ApprovalProposal) emit(emit ChatEmitter, rich bool) {
	call := p.BoundCall
	target := call.Capability
	if call.ServerID != "" && call.ServerID != target {
		target = fmt.Sprintf("%s (%s)", target, call.ServerID)
	}
	event := map[string]any{
		"type": "tool_approval_required", "approval_id": p.ApprovalID, "capability": call.Capability,
		"tool": call.Call.Name, "params": call.Call.Input, "description": fmt.Sprintf("%s → %s", target, call.Call.Name),
	}
	addToolCorrelation(event, call.ServerID, call.Call.ID)
	if rich {
		event["approval_protocol"] = ApprovalReceiptProtocol
		event["session_id"] = p.SessionID
		event["tool_call_id"] = call.Call.ID
		event["original_tool"] = call.OriginalName
		if p.Details != (session.ApprovalDetails{}) {
			event["details"] = p.Details
		}
	}
	emit("tool_approval_required", event)
}

func (p ApprovalProposal) record(sess *session.Session, result ApprovalResolution) (session.ApprovalReceipt, bool) {
	call := p.BoundCall
	return sess.RecordApproval(session.ApprovalReceipt{
		ApprovalID: p.ApprovalID, ToolCallID: call.Call.ID, ServerID: call.ServerID, Tool: call.OriginalName,
		Capability: call.Capability, Details: p.Details, Decision: result.Decision, Actor: safeApprovalText(result.Actor, 160),
	})
}

func emitApprovalReceipt(emit ChatEmitter, receipt session.ApprovalReceipt) {
	emit("approval_decision", map[string]any{
		"type": "approval_decision", "approval_protocol": ApprovalReceiptProtocol, "receipt": receipt,
	})
}

type pendingHTTPApproval struct {
	proposal ApprovalProposal
	sess     *session.Session
	rich     bool
	ctx      context.Context
	deadline time.Time

	mu       sync.Mutex
	selected bool
	receipt  session.ApprovalReceipt
	result   chan bool
}

func (s *Server) waitForApproval(ctx context.Context, sess *session.Session, call agent.ApprovalRequest, emit ChatEmitter, rich bool) bool {
	deadline := time.Now().Add(approvalTimeout)
	var describe ApprovalDescriber
	if rich {
		describe = s.approvalDescriber
	}
	p := &pendingHTTPApproval{
		proposal: makeProposal(ctx, sess.ID, call, describe),
		sess:     sess, rich: rich, ctx: ctx, deadline: deadline, result: make(chan bool, 1),
	}
	key := s.scope(p.proposal.ApprovalID)
	pendingApprovals.Store(key, p)
	defer pendingApprovals.Delete(key)
	p.proposal.emit(emit, rich)

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case approved := <-p.result:
		if rich {
			emitApprovalReceipt(emit, p.receipt)
		}
		return approved
	case <-ctx.Done():
		return false
	case <-timer.C:
		// If a decision committed just before the deadline, use it even
		// when the timer and the buffered signal became runnable together.
		p.mu.Lock()
		selected := p.selected
		p.mu.Unlock()
		if !selected {
			return false
		}
		approved := <-p.result
		if rich {
			emitApprovalReceipt(emit, p.receipt)
		}
		return approved
	}
}

// PostChatApprove approves a pending tool call.
func (s *Server) PostChatApprove(w http.ResponseWriter, r *http.Request) {
	s.postApprovalDecision(w, r, session.ApprovalApproved)
}

// PostChatDeny denies a pending tool call.
func (s *Server) PostChatDeny(w http.ResponseWriter, r *http.Request) {
	s.postApprovalDecision(w, r, session.ApprovalDenied)
}

func (s *Server) postApprovalDecision(w http.ResponseWriter, r *http.Request, decision session.ApprovalDecision) {
	if !requireJSON(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	limitBody(w, r, maxControlBodyBytes)
	var body struct {
		ApprovalID string  `json:"approval_id"`
		Protocol   string  `json:"approval_protocol"`
		SessionID  string  `json:"session_id"`
		ToolCallID *string `json:"tool_call_id"`
	}
	err := json.NewDecoder(r.Body).Decode(&body)
	if bodyTooLarge(err) {
		writeTooLarge(w, maxControlBodyBytes)
		return
	}
	if err != nil || body.ApprovalID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "approval_id is required"})
		return
	}
	rich := body.Protocol == ApprovalReceiptProtocol
	if rich && (body.SessionID == "" || body.ToolCallID == nil) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "session_id and tool_call_id are required"})
		return
	}

	var receipt session.ApprovalReceipt
	if v, ok := pendingApprovals.Load(s.scope(body.ApprovalID)); ok {
		p := v.(*pendingHTTPApproval)
		if p.rich == rich && (!rich || (p.sess.ID == body.SessionID && p.proposal.BoundCall.Call.ID == *body.ToolCallID)) {
			var accepted bool
			receipt, accepted = s.resolvePending(p, r, decision)
			if accepted && !rich {
				writeJSON(w, http.StatusOK, map[string]string{"message": string(decision)})
				return
			}
		}
	}

	if rich && receipt.ApprovalID == "" {
		if sess := s.deps.Sessions.Get(body.SessionID); sess != nil {
			receipt, _ = sess.ApprovalReceipt(body.ApprovalID)
		}
	}
	if rich && receipt.ApprovalID != "" && receipt.SessionID == body.SessionID && receipt.ToolCallID == *body.ToolCallID {
		status, message := http.StatusOK, string(decision)
		if receipt.Decision != decision {
			status, message = http.StatusConflict, "a different decision was already recorded"
		}
		writeJSON(w, status, map[string]any{"message": message, "receipt": receipt})
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"message": "approval not found or expired"})
}

func (s *Server) resolvePending(p *pendingHTTPApproval, r *http.Request, decision session.ApprovalDecision) (session.ApprovalReceipt, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.selected || p.ctx.Err() != nil || r.Context().Err() != nil || !time.Now().Before(p.deadline) {
		return p.receipt, false
	}
	if p.rich {
		result := ApprovalResolution{Decision: decision}
		if s.approvalActor != nil {
			result.Actor = s.approvalActor(r)
		}
		if p.ctx.Err() != nil || r.Context().Err() != nil || !time.Now().Before(p.deadline) {
			return session.ApprovalReceipt{}, false
		}
		var ok bool
		p.receipt, ok = p.proposal.record(p.sess, result)
		if !ok {
			return p.receipt, false
		}
	}
	p.selected = true
	p.result <- decision == session.ApprovalApproved
	return p.receipt, true
}

// GetChatApprovalReceipts returns retained decisions for the given session,
// for recovery after a lost response or when a host restores its transcript.
// Embedders should authorize session access as for other chat endpoints.
func (s *Server) GetChatApprovalReceipts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := r.URL.Query().Get("session_id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "session_id is required"})
		return
	}
	receipts := []session.ApprovalReceipt{}
	if sess := s.deps.Sessions.Get(id); sess != nil {
		receipts = append(receipts, sess.ApprovalReceipts()...)
	}
	writeJSON(w, http.StatusOK, map[string]any{"approval_protocol": ApprovalReceiptProtocol, "receipts": receipts})
}
