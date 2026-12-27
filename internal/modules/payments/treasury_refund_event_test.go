package payments

import (
	"testing"

	"github.com/google/uuid"
)

// Treasury announces every refund on one subject; only an order's refund that names the order, the
// refund and where it stands is taken over.
func TestRefundProgress(t *testing.T) {
	tenant, order := uuid.New(), uuid.New()
	event := func(change func(p map[string]any)) sharedEventEnvelope {
		p := map[string]any{"reference_type": "order", "entity_id": order.String(), "transaction_id": "t1", "status": "succeeded"}
		if change != nil {
			change(p)
		}
		return sharedEventEnvelope{TenantID: tenant.String(), Payload: p}
	}
	gotTenant, gotOrder, txn, status, ok := refundProgress(event(nil))
	if !ok || gotTenant != tenant || gotOrder != order || txn != "t1" || status != "succeeded" {
		t.Fatalf("refundProgress = %s %s %q %q %v", gotTenant, gotOrder, txn, status, ok)
	}
	for name, change := range map[string]func(map[string]any){
		"an invoice refund":  func(p map[string]any) { p["reference_type"] = "invoice" },
		"no order named":     func(p map[string]any) { p["entity_id"] = "" },
		"no refund named":    func(p map[string]any) { delete(p, "transaction_id") },
		"no status reported": func(p map[string]any) { delete(p, "status") },
	} {
		if _, _, _, _, ok := refundProgress(event(change)); ok {
			t.Errorf("%s was taken over", name)
		}
	}
}
