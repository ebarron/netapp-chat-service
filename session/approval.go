package session

import (
	"slices"
	"time"
)

// MaxApprovalReceipts bounds the independent receipt window for each session.
const MaxApprovalReceipts = 128

type ApprovalDecision string

const (
	ApprovalApproved ApprovalDecision = "approved"
	ApprovalDenied   ApprovalDecision = "denied"
)

// ApprovalDetails is safe display data, not a copy of the tool arguments.
type ApprovalDetails struct {
	Action          string `json:"action,omitempty"`
	Target          string `json:"target,omitempty"`
	DestructiveHint bool   `json:"destructive_hint,omitempty"`
}

// ApprovalReceipt records a decision, not an assertion that the tool ran or
// succeeded. Tool and ServerID refer to the original, configured MCP route.
type ApprovalReceipt struct {
	ApprovalID string           `json:"approval_id"`
	SessionID  string           `json:"session_id"`
	ToolCallID string           `json:"tool_call_id"`
	ServerID   string           `json:"server_id,omitempty"`
	Capability string           `json:"capability"`
	Tool       string           `json:"tool"`
	Details    ApprovalDetails  `json:"details,omitzero"`
	Decision   ApprovalDecision `json:"decision"`
	DecidedAt  time.Time        `json:"decided_at"`
	Actor      string           `json:"actor,omitempty"`
}

// RecordApproval stamps and retains a decision for an open session. A second
// write cannot replace a retained receipt. Receipts never enter model history.
func (s *Session) RecordApproval(receipt ApprovalReceipt) (ApprovalReceipt, bool) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.turnClosed || receipt.ApprovalID == "" ||
		(receipt.Decision != ApprovalApproved && receipt.Decision != ApprovalDenied) {
		return ApprovalReceipt{}, false
	}
	for _, current := range s.receipts {
		if current.ApprovalID == receipt.ApprovalID {
			return current, false
		}
	}
	receipt.SessionID = s.ID
	receipt.DecidedAt = time.Now().UTC()
	if len(s.receipts) == MaxApprovalReceipts {
		copy(s.receipts, s.receipts[1:])
		s.receipts[len(s.receipts)-1] = receipt
	} else {
		s.receipts = append(s.receipts, receipt)
	}
	return receipt, true
}

// ApprovalReceipt looks up one retained decision.
func (s *Session) ApprovalReceipt(id string) (ApprovalReceipt, bool) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if !s.turnClosed {
		for _, receipt := range s.receipts {
			if receipt.ApprovalID == id {
				return receipt, true
			}
		}
	}
	return ApprovalReceipt{}, false
}

// ApprovalReceipts returns a chronological copy of the current receipt window.
func (s *Session) ApprovalReceipts() []ApprovalReceipt {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.turnClosed {
		return nil
	}
	return slices.Clone(s.receipts)
}
