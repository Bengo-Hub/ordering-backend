package ordering

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
)

func changeLine(sku string, qty int, unit float64) OrderItem {
	return OrderItem{ID: uuid.New(), InventorySKU: sku, NameSnapshot: sku, Quantity: qty, UnitPrice: unit, TotalPrice: unit * float64(qty)}
}

// paidOrder is a prepaid delivery order: items 1,000 less 10%, delivery 150, so 1,050 paid.
func paidOrder() *Order {
	intent := uuid.New()
	return &Order{
		ID: uuid.New(), Status: OrderStatusPreparing, PaymentStatus: PaymentStatusPaid, PaymentMethod: PaymentMethodPaystack,
		PaymentIntentID: &intent, Subtotal: 1000, DiscountTotal: 100, DeliveryFee: 150, GrandTotal: 1050,
		Items: []OrderItem{changeLine("BURGER", 2, 400), changeLine("FRIES", 1, 200)},
	}
}

func TestTakeOff(t *testing.T) {
	items := []OrderItem{changeLine("A", 3, 100), changeLine("B", 1, 50), changeLine("A", 1, 120)}
	kept, removed, err := takeOff(items, []LineRemoval{{LineID: items[0].ID, Quantity: 2}, {SKU: "B", Quantity: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 2 || kept[0].Quantity != 1 || kept[0].TotalPrice != 100 || kept[1].InventorySKU != "A" {
		t.Errorf("kept = %+v", kept)
	}
	if linesTotal(removed) != 250 {
		t.Errorf("removed = %+v", removed)
	}
	if items[0].Quantity != 3 {
		t.Error("the order's own lines must not be touched before the change is saved")
	}
	// Without a line id the units come off every line of that SKU.
	if kept, _, err = takeOff(items, []LineRemoval{{SKU: "A", Quantity: 4}}); err != nil || len(kept) != 1 {
		t.Errorf("by sku: kept %+v, err %v", kept, err)
	}
	for name, r := range map[string]LineRemoval{
		"more than ordered": {LineID: items[1].ID, Quantity: 2},
		"unknown line":      {LineID: uuid.New(), Quantity: 1},
	} {
		if _, _, err := takeOff(items, []LineRemoval{r}); !errors.Is(err, ErrItemChangeLine) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, _, err := takeOff(items, []LineRemoval{{SKU: "A"}}); !errors.Is(err, ErrInvalidQuantity) {
		t.Errorf("zero quantity: err = %v", err)
	}
}

func TestReprice(t *testing.T) {
	base := *paidOrder()
	loyalty := base
	loyalty.LoyaltyPointsRedeemed = 100
	taxed := Order{Subtotal: 1000, TaxTotal: 160, ServiceFee: 50, PackagingFee: 20, GrandTotal: 1230}
	for name, tc := range map[string]struct {
		order         Order
		after         float64
		discount, tax float64
		grand         float64
	}{
		"equal swap keeps the total":            {base, 1000, 100, 0, 1050},
		"cheaper keeps the discount rate":       {base, 500, 50, 0, 600},
		"dearer keeps the discount rate":        {base, 1500, 150, 0, 1500},
		"points are worth the same":             {loyalty, 500, 100, 0, 550},
		"tax and service fee follow, not packs": {taxed, 500, 0, 80, 625},
	} {
		got := reprice(tc.order, 1000, tc.after)
		if got.DiscountTotal != tc.discount || got.TaxTotal != tc.tax || got.GrandTotal != tc.grand {
			t.Errorf("%s: discount %v tax %v grand %v, want %v / %v / %v", name, got.DiscountTotal, got.TaxTotal, got.GrandTotal, tc.discount, tc.tax, tc.grand)
		}
		if got.DeliveryFee != tc.order.DeliveryFee || got.PackagingFee != tc.order.PackagingFee {
			t.Errorf("%s: the accepted fees moved", name)
		}
	}
}

func TestPlanSettlement(t *testing.T) {
	paid := func(total float64) *Order { o := paidOrder(); o.GrandTotal = total; return o }
	funds := paidFundsOf(paidOrder())
	for name, tc := range map[string]struct {
		order  *Order
		settle string
		kind   string
		amount float64
		held   float64
	}{
		"equal":                    {paid(1050), "", SettleNone, 0, 1050},
		"cheaper, money back":      {paid(700), SettleRefund, SettleRefund, 350, 700},
		"cheaper, as store credit": {paid(700), SettleStoreCredit, SettleStoreCredit, 350, 700},
		"dearer":                   {paid(1500), "", SettleCollect, 450, 1050},
	} {
		st, after, err := planSettlement(tc.order, funds, 0, tc.settle)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if st.Kind != tc.kind || st.Amount != tc.amount || heldAmount(after) != tc.held {
			t.Errorf("%s: %+v, held %v", name, st, heldAmount(after))
		}
		if (tc.kind == SettleRefund) != (len(st.Refunds) > 0) {
			t.Errorf("%s: refunds = %+v", name, st.Refunds)
		}
	}
	if _, _, err := planSettlement(paid(700), funds, 0, ""); !errors.Is(err, ErrItemChangeSettle) {
		t.Errorf("a cheaper order needs a choice, err = %v", err)
	}
	cod := paid(900)
	cod.PaymentStatus, cod.PaymentMethod = PaymentStatusPending, PaymentMethodCOD
	if st, _, err := planSettlement(cod, nil, 1050, ""); err != nil || st.Kind != SettleCollect || st.Amount != 900 {
		t.Errorf("cash on delivery: %+v, %v", st, err)
	}
	if st, _, _ := planSettlement(cod, nil, 900, ""); st.Kind != SettleNone {
		t.Errorf("cash on delivery, same total: %+v", st)
	}
}

func TestAllocateRefundNewestPaymentFirst(t *testing.T) {
	funds := []PaidFund{{IntentID: "first", Amount: 1000}, {IntentID: "balance", Amount: 200, Refunded: 50}}
	parts, after := allocateRefund(funds, 400)
	if len(parts) != 2 || parts[0].IntentID != "balance" || parts[0].Amount != 150 || parts[1].Amount != 250 {
		t.Errorf("parts = %+v", parts)
	}
	if heldAmount(after) != 750 || heldAmount(funds) != 1150 {
		t.Errorf("held after = %v, before = %v", heldAmount(after), heldAmount(funds))
	}
	if parts, after = allocateRefund(funds, 5000); heldAmount(after) != 0 || len(parts) != 2 {
		t.Errorf("a refund never exceeds what is held: %+v", parts)
	}
}

func TestItemsChangeable(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*Order)
		want error
	}{
		"being prepared":       {func(*Order) {}, nil},
		"cash on delivery":     {func(o *Order) { o.PaymentStatus, o.PaymentMethod = PaymentStatusPending, PaymentMethodCOD }, nil},
		"not accepted yet":     {func(o *Order) { o.Status = OrderStatusPending }, ErrOrderItemsLocked},
		"with the rider":       {func(o *Order) { o.Status = OrderStatusOutForDelivery }, ErrOrderItemsLocked},
		"handed over":          {func(o *Order) { o.Status = OrderStatusCompleted }, ErrOrderItemsLocked},
		"code not checked yet": {func(o *Order) { o.PaymentStatus, o.PaymentMethod = PaymentStatusPending, PaymentMethodMpesa }, ErrItemChangeUnpaid},
		"service booking":      {func(o *Order) { o.Items[0].Metadata = map[string]interface{}{"is_service": true} }, ErrItemChangeBooking},
		"booking deposit":      {func(o *Order) { o.Metadata = map[string]interface{}{"deposit_amount": 300.0} }, ErrItemChangeBooking},
		"changed too many times": {func(o *Order) {
			o.Metadata = map[string]interface{}{metaItemChanges: make([]ItemChange, maxItemChanges)}
		}, ErrItemChangeLimit},
		"changed once is fine":     {func(o *Order) { o.Metadata = map[string]interface{}{metaItemChanges: make([]ItemChange, 1)} }, nil},
		"payment already refunded": {func(o *Order) { o.PaymentStatus = PaymentStatusRefunded }, ErrItemChangeUnpaid},
	} {
		o := paidOrder()
		tc.edit(o)
		if err := itemsChangeable(o); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

// The balance of a changed order is settled once, by its own intent, after a round trip through
// the database (metadata comes back as plain JSON).
func TestBalancePaidPatch(t *testing.T) {
	order := paidOrder()
	order.GrandTotal = 1500
	order.Metadata = map[string]interface{}{
		metaPaidFunds: []PaidFund{{IntentID: "first", Amount: 1050}}, metaCollectIntentID: "balance", metaCollectRef: "ORD-X-R101", metaCollectAmount: 450.0,
		metaItemChanges: []ItemChange{{Revision: 1, Settlement: ChangeSettlement{Kind: SettleCollect, Amount: 450, Status: CollectStatusAwaiting}}},
	}
	raw, _ := json.Marshal(order.Metadata)
	order.Metadata = nil
	if err := json.Unmarshal(raw, &order.Metadata); err != nil {
		t.Fatal(err)
	}
	if due := AmountToCollect(order); due != 450 {
		t.Fatalf("due = %v, want 450", due)
	}
	snap := OrderSnapshot{Status: order.Status, PaymentStatus: order.PaymentStatus, Metadata: order.Metadata}
	if balancePaidPatch(snap, "another") != nil {
		t.Error("another intent must not settle the balance")
	}
	for k, v := range balancePaidPatch(snap, "balance") {
		order.Metadata[k] = v
	}
	if due := AmountToCollect(order); due != 0 {
		t.Errorf("due after payment = %v", due)
	}
	if got := itemChangesOf(order.Metadata)[0].Settlement.Status; got != CollectStatusPaid {
		t.Errorf("change status = %s", got)
	}
	snap.Metadata = order.Metadata
	if balancePaidPatch(snap, "balance") != nil {
		t.Error("a repeated payment event must change nothing")
	}
}

// The outlet catches up from any one event, so each carries the whole order, not only the change.
func TestItemsChangedPayloadCarriesTheWholeOrder(t *testing.T) {
	order := paidOrder()
	order.GrandTotal = 1500
	first := ItemChange{Revision: 1, Added: changedLines(order.Items[1:])}
	order.Metadata = map[string]interface{}{
		metaPaidFunds:   []PaidFund{{IntentID: "first", Amount: 1050}},
		metaItemChanges: []ItemChange{first, {Revision: 2}},
	}
	p := itemsChangedPayload(order, first)
	items, _ := p["items"].([]map[string]interface{})
	added, _ := p["added"].([]map[string]interface{})
	if len(items) != 2 || len(added) != 1 || added[0]["line_id"] != order.Items[1].ID.String() {
		t.Errorf("items = %v, added = %v", items, added)
	}
	if p["revision"] != 1 || p["items_revision"] != 2 {
		t.Errorf("revision = %v, items_revision = %v", p["revision"], p["items_revision"])
	}
	if p["amount_paid"] != 1050.0 || p["amount_due"] != 450.0 {
		t.Errorf("paid = %v, due = %v", p["amount_paid"], p["amount_due"])
	}
	if p["cash_on_delivery"] != 450.0 {
		t.Errorf("rider collects %v, want the balance", p["cash_on_delivery"])
	}
}

func TestAmountToCollectOfUnchangedOrders(t *testing.T) {
	if due := AmountToCollect(paidOrder()); due != 0 {
		t.Errorf("prepaid: %v", due)
	}
	atTill := paidOrder()
	atTill.GrandTotal = 1500
	atTill.Metadata = map[string]interface{}{metaPaidFunds: []PaidFund{{IntentID: "first", Amount: 1050}}, metaPaidAtPOS: true}
	if due := AmountToCollect(atTill); due != 0 {
		t.Errorf("balance taken at the till: %v", due)
	}
	cod := paidOrder()
	cod.PaymentStatus = PaymentStatusPending
	if due := AmountToCollect(cod); due != 1050 {
		t.Errorf("cash on delivery: %v", due)
	}
}
