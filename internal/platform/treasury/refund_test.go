package treasury

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/config"
)

// treasuryRefundBody is what treasury-api decodes on
// POST /api/v1/s2s/{tenant}/payments/intents/{intentID}/refund (payments.RefundRequest). The fake
// server decodes it strictly, so a field treasury would silently drop fails the test.
type treasuryRefundBody struct {
	IntentID    string `json:"intent_id"`
	Amount      string `json:"amount"`
	Reason      string `json:"reason"`
	Method      string `json:"method"`
	FromDeposit *bool  `json:"from_deposit"`
	TaxAmount   string `json:"tax_amount"`
}

func newRefundTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewClient(config.TreasuryConfig{ServiceURL: srv.URL, APIKey: "test-key", RequestTimeout: 5 * time.Second}, zap.NewNop()) // secret-scan:allow (fake key, local test server)
}

func TestCreateRefundCallsTheIntentRefundRoute(t *testing.T) {
	tenantID, intentID, txnID := uuid.New(), uuid.New(), uuid.New()
	var gotPath, gotKey, gotIdem string
	var got treasuryRefundBody
	c := newRefundTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotKey, gotIdem = r.Method+" "+r.URL.Path, r.Header.Get("X-API-Key"), r.Header.Get("Idempotency-Key")
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&got); err != nil {
			t.Errorf("treasury would not understand the body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"transaction_id": txnID, "intent_id": intentID, "amount": "350.5", "status": "pending", "reason": "item changed",
		})
	})

	resp, err := c.CreateRefund(context.Background(), RefundRequest{
		TenantID: tenantID, PaymentID: intentID, Amount: 350.5, Reason: "item changed", FromDeposit: true, IdempotencyKey: "refund-1",
	})
	if err != nil {
		t.Fatalf("CreateRefund: %v", err)
	}
	if want := "POST /api/v1/s2s/" + tenantID.String() + "/payments/intents/" + intentID.String() + "/refund"; gotPath != want {
		t.Errorf("called %q, want %q", gotPath, want)
	}
	if gotKey != "test-key" || gotIdem != "refund-1" {
		t.Errorf("headers: api key %q, idempotency key %q", gotKey, gotIdem)
	}
	if got.Amount != "350.50" || got.Reason != "item changed" || got.FromDeposit == nil || !*got.FromDeposit || got.TaxAmount != "0.00" {
		t.Errorf("body = %+v", got)
	}
	if resp.ID != txnID || resp.PaymentID != intentID || float64(resp.Amount) != 350.5 || resp.Status != "pending" {
		t.Errorf("response = %+v", resp)
	}
}

func TestCreateRefundKeepsTreasurysReason(t *testing.T) {
	c := newRefundTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"this payment has already been fully refunded"}`))
	})
	_, err := c.CreateRefund(context.Background(), RefundRequest{TenantID: uuid.New(), PaymentID: uuid.New(), Amount: 10})
	if err == nil || !strings.Contains(err.Error(), "already been fully refunded") {
		t.Fatalf("err = %v, want treasury's own reason", err)
	}
}
