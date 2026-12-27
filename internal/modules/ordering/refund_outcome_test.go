package ordering

import "testing"

// A refund treasury recorded and the gateway then refused needs a new idempotency key: treasury
// answers the old one with the refused refund and no money would ever move.
func TestRefundPartKey(t *testing.T) {
	cases := []struct {
		part RefundPart
		want string
	}{
		{RefundPart{IntentID: "i1", Status: RefundStatusRequested}, "refund-o1-i1"},
		{RefundPart{IntentID: "i1", Status: RefundStatusFailed}, "refund-o1-i1"}, // treasury was not reached: same key
		{RefundPart{IntentID: "i1", Status: RefundStatusFailed, TransactionID: "t1"}, "refund-o1-i1-after-t1"},
	}
	for _, c := range cases {
		if got := refundPartKey("refund-o1", c.part); got != c.want {
			t.Errorf("refundPartKey(%+v) = %q, want %q", c.part, got, c.want)
		}
	}
}

// Treasury answers "succeeded" only when the money is back with the customer. A till, paybill or
// PayHero payment is recorded as "pending" for staff to send by hand, so the order must not read
// "refunded" until they have.
func TestRefundOutcomeOnlySaysRefundedWhenTheMoneyMoved(t *testing.T) {
	cases := []struct {
		treasury   string
		wantStatus string
		wantPaid   bool
	}{
		{"succeeded", RefundStatusCompleted, true},
		{"processing", RefundStatusProcessing, false},
		{"pending", RefundStatusAwaitingPayout, false},
		{"", RefundStatusAwaitingPayout, false},
		{"failed", RefundStatusFailed, false},
	}
	for _, c := range cases {
		status, done := refundOutcome(c.treasury)
		if status != c.wantStatus || done != c.wantPaid {
			t.Errorf("refundOutcome(%q) = %q, %v; want %q, %v", c.treasury, status, done, c.wantStatus, c.wantPaid)
		}
	}
}
