package ordering

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/config"
	"github.com/bengobox/ordering-backend/internal/platform/treasury"
)

// dearerOrder is a paid order of 1,050 that became 1,500, with the balance open on intent.
func dearerOrder(intent uuid.UUID) *Order {
	order := paidOrder()
	order.TenantID = uuid.New()
	order.GrandTotal = 1500
	order.Metadata = map[string]interface{}{
		"contactEmail": "guest@example.com", "contactPhone": "0700000000",
		metaPaidFunds: []PaidFund{{IntentID: "first", Amount: 1050}}, metaCollectIntentID: intent.String(), metaCollectAmount: 450.0,
		metaItemChanges: []ItemChange{{
			Key: "key-1", Revision: 1, ActorName: "Staff Member",
			Settlement: ChangeSettlement{Kind: SettleCollect, Amount: 450, Status: CollectStatusAwaiting, Error: "treasury: 500"},
		}},
	}
	return order
}

// orderRepo holds one order; every method not written here is unused.
type orderRepo struct {
	Repository
	order *Order
}

func (r *orderRepo) MergeOrderMetadata(_ context.Context, _, _ uuid.UUID, patch map[string]interface{}) error {
	merged := map[string]interface{}{}
	maps.Copy(merged, r.order.Metadata)
	maps.Copy(merged, patch)
	r.order.Metadata = merged
	return nil
}

func (r *orderRepo) MergeOrderMetadataIf(ctx context.Context, tenantID, orderID uuid.UUID, decide MetadataPatchFunc) (bool, error) {
	patch := decide(OrderSnapshot{Status: r.order.Status, PaymentStatus: r.order.PaymentStatus, Metadata: r.order.Metadata})
	if patch == nil {
		return false, nil
	}
	return true, r.MergeOrderMetadata(ctx, tenantID, orderID, patch)
}

func (r *orderRepo) GetOrder(context.Context, uuid.UUID, uuid.UUID) (*Order, error) {
	view := *r.order
	return &view, nil
}

func (r *orderRepo) CreateOrderEvent(context.Context, *OrderEvent) error { return nil }

func TestBalanceDueOnlyWhileTheOrderIsOpen(t *testing.T) {
	for status, want := range map[OrderStatus]float64{
		OrderStatusConfirmed: 450, OrderStatusPreparing: 450, OrderStatusReady: 450, OrderStatusOutForDelivery: 450,
		OrderStatusDelivered: 0, OrderStatusCompleted: 0, OrderStatusCancelled: 0,
	} {
		order := dearerOrder(uuid.New())
		order.Status = status
		if got := BalanceDue(order); got != want {
			t.Errorf("%s: balance %v, want %v", status, got, want)
		}
	}
	unpaid := dearerOrder(uuid.New())
	unpaid.PaymentStatus = PaymentStatusPending
	if got := BalanceDue(unpaid); got != 0 {
		t.Errorf("an unpaid order has no balance, it has a total: %v", got)
	}
}

// A phone prompt can be confirmed after it was reported failed and a new one was opened.
func TestBalancePaidPatchTakesALateFailedIntent(t *testing.T) {
	order := dearerOrder(uuid.New())
	order.Metadata[metaCollectFailed] = []string{"late"}
	patch := balancePaidPatch(OrderSnapshot{Status: order.Status, PaymentStatus: order.PaymentStatus, Metadata: order.Metadata}, "late")
	if patch == nil {
		t.Fatal("the late payment was not counted")
	}
	maps.Copy(order.Metadata, patch)
	if due := AmountToCollect(order); due != 0 {
		t.Errorf("due = %v", due)
	}
	if left := stringSliceMeta(order.Metadata, metaCollectFailed); len(left) != 0 {
		t.Errorf("failed intents left: %v", left)
	}
}

func TestForCustomerHidesStaffAndPaymentDetails(t *testing.T) {
	intent := uuid.New()
	order := dearerOrder(intent)
	order.Events = []OrderEvent{{EventType: eventItemsChanged, Payload: map[string]interface{}{"actor_name": "Staff Member"}}}
	raw, err := json.Marshal(order.ForCustomer())
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"Staff Member", "key-1", "treasury: 500", intent.String(), `"first"`} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("customer sees %q", secret)
		}
	}
	if !strings.Contains(string(raw), `"item_changes"`) {
		t.Error("customer no longer sees that the order changed")
	}
	if itemChangesOf(order.Metadata)[0].ActorName != "Staff Member" || order.Events[0].Payload == nil {
		t.Error("the stored order was changed")
	}
}

// The customer pays the balance on the open intent, and on a fresh one after a failed prompt.
func TestBalancePayment(t *testing.T) {
	for _, tc := range []struct {
		status, amount string
		fresh          bool
		want           error
	}{
		{status: "pending", amount: "450"},
		{status: "failed", amount: "450", fresh: true},
		{status: "processing", amount: "450", want: ErrPaymentInFlight},
		{status: "succeeded", amount: "450", want: ErrPaymentAlreadyCompleted},
		{status: "succeeded", amount: "1", fresh: true}, // paid, but not the balance
	} {
		t.Run(tc.status+" "+tc.amount, func(t *testing.T) {
			open, next := uuid.New(), uuid.New()
			var created []treasury.PaymentIntentRequest
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					_ = json.NewEncoder(w).Encode(map[string]string{"intent_id": open.String(), "status": tc.status, "amount": tc.amount})
					return
				}
				var req treasury.PaymentIntentRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				created = append(created, req)
				_ = json.NewEncoder(w).Encode(map[string]string{"intent_id": next.String(), "status": "pending"})
			}))
			defer srv.Close()

			order := dearerOrder(open)
			stored := *order
			svc := &OrderService{
				repo: &orderRepo{order: &stored}, logger: zap.NewNop(),
				treasuryClient: treasury.NewClient(config.TreasuryConfig{ServiceURL: srv.URL, APIKey: "test-key", RequestTimeout: 5 * time.Second}, zap.NewNop()), // secret-scan:allow (fake key, local test server)
			}
			res, err := svc.balancePayment(context.Background(), order)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.want == ErrPaymentAlreadyCompleted && AmountToCollect(&stored) != 0 {
				t.Error("a payment whose event was missed was not recorded")
			}
			if tc.want != nil {
				return
			}
			if !tc.fresh {
				if res.PaymentIntentID != open.String() || !res.Reused || res.Amount != 450 || len(created) != 0 {
					t.Errorf("result = %+v, created %d", res, len(created))
				}
				return
			}
			if res.PaymentIntentID != next.String() || res.Reused || len(created) != 1 || created[0].Amount != 450 {
				t.Fatalf("result = %+v, created %+v", res, created)
			}
			if !strings.HasSuffix(created[0].ReferenceID, "-R201") {
				t.Errorf("reference %s must differ from the failed one (-R101)", created[0].ReferenceID)
			}
			if failed := stringSliceMeta(stored.Metadata, metaCollectFailed); len(failed) != 1 || failed[0] != open.String() {
				t.Errorf("failed intents = %v", failed)
			}
		})
	}
}
