package ordering

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/config"
	"github.com/bengobox/ordering-backend/internal/platform/treasury"
)

// payRepo is orderRepo with the paid transition and the order history.
type payRepo struct {
	orderRepo
	events []string
}

func (r *payRepo) GetConfigValue(context.Context, uuid.UUID, string) (string, bool) { return "", false }

func (r *payRepo) UpdatePaymentStatusAtomic(_ context.Context, _, _ uuid.UUID, from PaymentStatus, order *Order) (bool, error) {
	if r.order.PaymentStatus != from {
		return false, nil
	}
	r.order.PaymentStatus = order.PaymentStatus
	return true, nil
}

func (r *payRepo) CreateOrderEvent(_ context.Context, e *OrderEvent) error {
	r.events = append(r.events, e.EventType)
	return nil
}

// payService answers every intent lookup with the given amount and currency, or with httpStatus.
func payService(t *testing.T, repo Repository, amount, currency string, httpStatus int) (*OrderService, *int) {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(httpStatus)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "succeeded", "amount": amount, "currency": currency})
	}))
	t.Cleanup(srv.Close)
	return &OrderService{
		repo: repo, logger: zap.NewNop(),
		treasuryClient: treasury.NewClient(config.TreasuryConfig{ServiceURL: srv.URL, APIKey: "test-key", RequestTimeout: 5 * time.Second}, zap.NewNop()), // secret-scan:allow (fake key, local test server)
	}, &calls
}

func unpaidOrder() *Order {
	order := paidOrder()
	order.TenantID, order.Currency = uuid.New(), "KES"
	order.PaymentStatus = PaymentStatusPending
	return order
}

// A customer can open an intent for their own order with any amount, so the order is paid only by
// one that covers what it asked for.
func TestConfirmPaidIntentChecksTheAmount(t *testing.T) {
	for name, tc := range map[string]struct {
		amount, currency string
		deposit          float64
		paid             bool
	}{
		"full amount":       {amount: "1050", currency: "KES", paid: true},
		"more than asked":   {amount: "1060.00", currency: "kes", paid: true},
		"one shilling":      {amount: "1", currency: "KES"},
		"another currency":  {amount: "1050", currency: "UGX"},
		"booking deposit":   {amount: "300", currency: "KES", deposit: 300, paid: true},
		"below the deposit": {amount: "299", currency: "KES", deposit: 300},
	} {
		t.Run(name, func(t *testing.T) {
			order := unpaidOrder()
			if tc.deposit > 0 {
				order.Metadata = map[string]interface{}{"deposit_amount": tc.deposit}
			}
			repo := &payRepo{orderRepo: orderRepo{order: order}}
			svc, _ := payService(t, repo, tc.amount, tc.currency, http.StatusOK)
			intent := uuid.New()

			// Twice: treasury delivers its events again.
			for range 2 {
				paid, err := svc.ConfirmPaidIntent(context.Background(), order.TenantID, order.ID, intent)
				if err != nil || paid != tc.paid {
					t.Fatalf("paid = %v, err = %v, want paid %v", paid, err, tc.paid)
				}
			}
			if got := repo.order.PaymentStatus == PaymentStatusPaid; got != tc.paid {
				t.Fatalf("payment status = %s", repo.order.PaymentStatus)
			}
			if len(repo.events) != 1 {
				t.Errorf("order history = %v, want one entry", repo.events)
			}
			if tc.paid {
				if got := stringMeta(repo.order.Metadata, metaPaymentPaidIntentID); got != intent.String() {
					t.Errorf("paying intent = %q", got)
				}
				return
			}
			if LastPaymentFailure(repo.order.Metadata) == "" || intMeta(repo.order.Metadata, metaPaymentAttempts) != 1 {
				t.Errorf("the short payment is not shown as a failed attempt: %v", repo.order.Metadata)
			}
			if ids := PaymentIntentIDs(&intent, repo.order.Metadata); len(ids) != 0 {
				t.Errorf("the poller still follows the short intent: %v", ids)
			}
		})
	}
}

// Treasury cannot be asked, or does not say the amount: nothing is decided, the event comes back
// later.
func TestConfirmPaidIntentWaitsForTreasury(t *testing.T) {
	for name, tc := range map[string]struct {
		amount string
		status int
	}{
		"refused":   {amount: "1050", status: http.StatusBadRequest},
		"no amount": {status: http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			order := unpaidOrder()
			repo := &payRepo{orderRepo: orderRepo{order: order}}
			svc, _ := payService(t, repo, tc.amount, "KES", tc.status)
			if paid, err := svc.ConfirmPaidIntent(context.Background(), order.TenantID, order.ID, uuid.New()); err == nil || paid {
				t.Fatalf("paid = %v, err = %v", paid, err)
			}
			if repo.order.PaymentStatus != PaymentStatusPending || len(repo.events) != 0 {
				t.Errorf("order changed: %s %v", repo.order.PaymentStatus, repo.events)
			}
			if _, err := svc.ConfirmPaidIntent(context.Background(), order.TenantID, order.ID, uuid.Nil); err == nil {
				t.Error("a payment without an intent id was accepted")
			}
		})
	}
}

// A second payment on a paid order is listed for a refund without asking treasury again.
func TestConfirmPaidIntentOnAPaidOrder(t *testing.T) {
	order := unpaidOrder()
	order.PaymentStatus = PaymentStatusPaid
	order.Metadata = map[string]interface{}{metaPaymentPaidIntentID: "first"}
	repo := &payRepo{orderRepo: orderRepo{order: order}}
	svc, calls := payService(t, repo, "1", "KES", http.StatusOK)
	extra := uuid.New()
	if _, err := svc.ConfirmPaidIntent(context.Background(), order.TenantID, order.ID, extra); err != nil {
		t.Fatal(err)
	}
	if got := stringSliceMeta(repo.order.Metadata, metaPaymentExtraPaidIntents); len(got) != 1 || got[0] != extra.String() || *calls != 0 {
		t.Errorf("extra payments = %v, treasury calls = %d", got, *calls)
	}
}

// The balance of a changed order is paid only by its full amount.
func TestConfirmPaidIntentForABalance(t *testing.T) {
	for amount, left := range map[string]float64{"450": 0, "1": 450} {
		open := uuid.New()
		order := dearerOrder(open)
		repo := &payRepo{orderRepo: orderRepo{order: order}}
		svc, _ := payService(t, repo, amount, "", http.StatusOK)
		if _, err := svc.ConfirmPaidIntent(context.Background(), order.TenantID, order.ID, open); err != nil {
			t.Fatal(err)
		}
		if due := AmountToCollect(repo.order); due != left {
			t.Errorf("paid %s: due = %v, want %v", amount, due, left)
		}
	}
}
