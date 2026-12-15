package session

import (
	"fmt"
	"testing"
)

func TestApprovalReceiptWindowIsIndependentAndImmutable(t *testing.T) {
	s := NewManager(2).GetOrCreate("receipts")
	for i := range MaxApprovalReceipts + 5 {
		id := fmt.Sprint(i)
		created, ok := s.RecordApproval(ApprovalReceipt{ApprovalID: id, Decision: ApprovalApproved})
		if !ok || created.SessionID != s.ID || created.DecidedAt.IsZero() {
			t.Fatalf("receipt not stamped: %+v", created)
		}
		if duplicate, ok := s.RecordApproval(ApprovalReceipt{ApprovalID: id, Decision: ApprovalDenied}); ok || duplicate != created {
			t.Fatalf("immutable receipt was replaced: %+v", duplicate)
		}
	}
	list := s.ApprovalReceipts()
	if len(s.Messages) != 0 || len(list) != MaxApprovalReceipts || list[0].ApprovalID != "5" {
		t.Fatal("retained receipt window is not independent from model history")
	}
	list[0].Decision = ApprovalDenied
	if got, _ := s.ApprovalReceipt("5"); got.Decision != ApprovalApproved {
		t.Fatal("snapshot mutation affected session state")
	}
	if !s.Close(t.Context()) || len(s.ApprovalReceipts()) != 0 {
		t.Fatal("closed session exposed receipts")
	}
	if _, ok := s.RecordApproval(ApprovalReceipt{ApprovalID: "late", Decision: ApprovalApproved}); ok {
		t.Fatal("closed session accepted a decision")
	}
}
