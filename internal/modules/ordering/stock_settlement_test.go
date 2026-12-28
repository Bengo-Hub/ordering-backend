package ordering

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sharedevents "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/config"
	"github.com/bengobox/ordering-backend/internal/platform/inventory"
)

// stockRepo is orderRepo with a tenant and saved lines.
type stockRepo struct {
	orderRepo
	items []OrderItem
}

func (r *stockRepo) GetTenantByID(_ context.Context, id uuid.UUID) (*Tenant, error) {
	return &Tenant{ID: id, Slug: "shop"}, nil
}

func (r *stockRepo) ListOrderItems(context.Context, uuid.UUID) ([]OrderItem, error) {
	return r.items, nil
}

// stockCall is one request inventory-api received.
type stockCall struct {
	path string
	body map[string]any
}

// stockService records what reaches inventory-api, which answers consumption with consumeStatus.
func stockService(t *testing.T, repo Repository, consumeStatus int) (*OrderService, *[]stockCall) {
	t.Helper()
	calls := []stockCall{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := stockCall{path: r.URL.Path}
		_ = json.NewDecoder(r.Body).Decode(&c.body)
		calls = append(calls, c)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/consumption") {
			w.WriteHeader(consumeStatus)
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return &OrderService{repo: repo, logger: zap.NewNop(),
		inventoryClient: inventory.NewClient(config.InventoryConfig{ServiceURL: srv.URL, RequestTimeout: 5 * time.Second}, zap.NewNop()),
	}, &calls
}

func finishedOrder() (*Order, *stockRepo) {
	hold := uuid.New()
	order := &Order{ID: uuid.New(), TenantID: uuid.New(), OutletID: uuid.New(), OrderNumber: "000031", ReservationID: &hold}
	option := uuid.New()
	repo := &stockRepo{orderRepo: orderRepo{order: order}, items: []OrderItem{
		{InventorySKU: "SHIRT-RED", Quantity: 2}, // goods without a recipe
		{InventorySKU: "PIZZA", Quantity: 1, Metadata: map[string]interface{}{
			"modifiers": []CartItemModifier{{OptionID: option}},
		}},
		{InventorySKU: "TICKET", Quantity: 1, Metadata: map[string]interface{}{"is_ticket": true}},
	}}
	return order, repo
}

func TestSettleStock_TheTillsSaleTakesTheGoods(t *testing.T) {
	order, repo := finishedOrder()
	order.Metadata = map[string]interface{}{metaTillOrderID: uuid.NewString()}
	svc, calls := stockService(t, repo, http.StatusCreated)

	svc.settleStock(context.Background(), order)

	if len(*calls) != 1 || !strings.HasSuffix((*calls)[0].path, order.ReservationID.String()+"/release") {
		t.Fatalf("calls = %+v, want only the release of the hold", *calls)
	}
}

func TestSettleStock_WithoutATillTheOrderTakesThemItself(t *testing.T) {
	order, repo := finishedOrder()
	svc, calls := stockService(t, repo, http.StatusCreated)

	svc.settleStock(context.Background(), order)

	if len(*calls) != 2 || !strings.HasSuffix((*calls)[0].path, "/shop/inventory/consumption") ||
		!strings.HasSuffix((*calls)[1].path, order.ReservationID.String()+"/release") {
		t.Fatalf("calls = %+v, want the consumption and then the release", *calls)
	}
	body := (*calls)[0].body
	if body["outlet_id"] != order.OutletID.String() || body["order_number"] != "000031" ||
		body["idempotency_key"] != "ordering-consume-"+order.ID.String() {
		t.Errorf("consumption = %v", body)
	}
	lines, _ := body["items"].([]any)
	if len(lines) != 2 {
		t.Fatalf("lines = %v, want the shirt and the pizza, not the ticket", lines)
	}
	shirt, pizza := lines[0].(map[string]any), lines[1].(map[string]any)
	if shirt["sku"] != "SHIRT-RED" || shirt["quantity"] != 2.0 {
		t.Errorf("goods without a recipe: %v", shirt)
	}
	if mods, _ := pizza["modifiers"].([]any); pizza["sku"] != "PIZZA" || len(mods) != 1 {
		t.Errorf("modifiers go along: %v", pizza)
	}
}

func TestSettleStock_AFailedDeductionKeepsTheHold(t *testing.T) {
	order, repo := finishedOrder()
	svc, calls := stockService(t, repo, http.StatusBadRequest)

	svc.settleStock(context.Background(), order)

	for _, c := range *calls {
		if strings.HasSuffix(c.path, "/release") {
			t.Fatal("the hold was released although the goods were not taken out of stock")
		}
	}
}

func TestOnlineOrderReceived_NotesTheTillCopy(t *testing.T) {
	order, repo := finishedOrder()
	svc, _ := stockService(t, repo, http.StatusCreated)
	consumer := NewPOSEventConsumer(zap.NewNop(), svc, repo)
	till := uuid.NewString()

	evt := &sharedevents.Event{TenantID: order.TenantID, Payload: map[string]any{"external_order_id": order.ID.String(), "order_id": till}}
	if err := consumer.handleOnlineOrderReceived(context.Background(), evt); err != nil {
		t.Fatal(err)
	}
	if got := stringMeta(repo.order.Metadata, metaTillOrderID); got != till {
		t.Fatalf("till copy = %q, want %q", got, till)
	}
}
