package ordering

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/Bengo-Hub/httpware/money"
	"github.com/google/uuid"
)

// Money held for an order. An order is normally paid by one treasury intent for its full total and
// needs none of this. Once its items change after payment, the money and the total can differ: the
// customer pays a balance with a second intent, or gets part of the first one back. These keys keep
// that on the order's metadata:
//
//	paid_funds         what each intent brought in, and how much of it went back
//	collect_ref        treasury reference of the open intent for the amount still to collect
//	collect_intent_id  its intent id
//	collect_amount     its amount
//	collect_failed     intents for the same amount it replaced after a failed payment
const (
	metaPaidFunds       = "paid_funds"
	metaCollectRef      = "collect_ref"
	metaCollectIntentID = "collect_intent_id"
	metaCollectAmount   = "collect_amount"
	metaCollectFailed   = "collect_failed"
)

// PaidFund is money the customer paid for an order through one treasury intent. Refunded is the
// part given back, or promised back while the payout is still open.
type PaidFund struct {
	IntentID string  `json:"intent_id"`
	Amount   float64 `json:"amount"`
	Refunded float64 `json:"refunded,omitempty"`
}

func (f PaidFund) left() float64 { return money.Round2(f.Amount - f.Refunded) }

// RefundPart is the share of a refund drawn on one intent. Status is one of the RefundStatus values.
type RefundPart struct {
	IntentID      string  `json:"intent_id"`
	Amount        float64 `json:"amount"`
	Status        string  `json:"status"`
	TransactionID string  `json:"transaction_id,omitempty"`
}

// decodeMeta reads a structured metadata value into out. Once stored it comes back as plain JSON
// maps, before that it is still the Go value; both decode the same way.
func decodeMeta(meta map[string]interface{}, key string, out interface{}) bool {
	raw, ok := meta[key]
	if !ok || raw == nil {
		return false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return false
	}
	return json.Unmarshal(b, out) == nil
}

func floatMeta(meta map[string]interface{}, key string) float64 {
	var v float64
	decodeMeta(meta, key, &v)
	return v
}

// paidFundsOf lists the money taken for the order: the recorded funds, or for an order whose items
// never changed the one payment that paid it.
func paidFundsOf(order *Order) []PaidFund {
	var funds []PaidFund
	if decodeMeta(order.Metadata, metaPaidFunds, &funds) {
		return funds
	}
	if order.PaymentStatus != PaymentStatusPaid {
		return nil
	}
	fund := PaidFund{Amount: payableAmountOf(order)}
	if id := paidIntentOf(order); id != uuid.Nil {
		fund.IntentID = id.String()
	}
	return []PaidFund{fund}
}

// heldAmount is what the business still holds of the money paid.
func heldAmount(funds []PaidFund) float64 {
	sum := 0.0
	for _, f := range funds {
		sum += f.left()
	}
	return money.Round2(sum)
}

// allocateRefund draws amount from the funds, newest payment first, and returns the parts to ask
// treasury for with the funds as they stand afterwards. It never draws more than is held.
func allocateRefund(funds []PaidFund, amount float64) ([]RefundPart, []PaidFund) {
	after := append([]PaidFund(nil), funds...)
	var parts []RefundPart
	for i := len(after) - 1; i >= 0 && amount > 0; i-- {
		take := min(after[i].left(), amount)
		if take <= 0 {
			continue
		}
		after[i].Refunded = money.Round2(after[i].Refunded + take)
		amount = money.Round2(amount - take)
		parts = append(parts, RefundPart{IntentID: after[i].IntentID, Amount: take, Status: RefundStatusRequested})
	}
	return parts, after
}

// AmountToCollect is what the customer still pays before or at hand-over: the whole total of an
// unpaid order, or the balance left when a paid order became dearer.
func AmountToCollect(order *Order) float64 {
	if order.PaymentStatus != PaymentStatusPaid {
		return money.Round2(order.GrandTotal)
	}
	if atPOS, _ := order.Metadata[metaPaidAtPOS].(bool); atPOS {
		return 0 // the till took it and booked it as its own payment
	}
	var funds []PaidFund
	if !decodeMeta(order.Metadata, metaPaidFunds, &funds) {
		return 0
	}
	return max(0, money.Round2(order.GrandTotal-heldAmount(funds)))
}

// BalanceDue is what the customer can still pay online for an order they paid and that became
// dearer afterwards. Nothing once the order is closed: the counter or the rider took it by then.
func BalanceDue(order *Order) float64 {
	if order.PaymentStatus != PaymentStatusPaid {
		return 0
	}
	switch order.Status {
	case OrderStatusConfirmed, OrderStatusPreparing, OrderStatusReady, OrderStatusOutForDelivery:
		return AmountToCollect(order)
	}
	return 0
}

// CashAtHandover is what the rider or the counter collects: a cash on delivery order's total, or
// the open balance of a paid order.
func CashAtHandover(order *Order) float64 {
	if order.PaymentStatus != PaymentStatusPaid && order.PaymentMethod != PaymentMethodCOD {
		return 0
	}
	return AmountToCollect(order)
}

// balancePaidPatch records that the open balance of a paid order was paid. A payment confirmed late
// on an intent that had already failed counts too. It returns nil for any other intent.
func balancePaidPatch(cur OrderSnapshot, intentID string) map[string]interface{} {
	open := stringMeta(cur.Metadata, metaCollectIntentID)
	if intentID == "" || open == "" || cur.PaymentStatus != PaymentStatusPaid {
		return nil
	}
	if open != intentID && !slices.Contains(stringSliceMeta(cur.Metadata, metaCollectFailed), intentID) {
		return nil
	}
	var funds []PaidFund
	if !decodeMeta(cur.Metadata, metaPaidFunds, &funds) {
		return nil
	}
	patch := clearedCollect()
	patch[metaPaidFunds] = append(funds, PaidFund{IntentID: intentID, Amount: floatMeta(cur.Metadata, metaCollectAmount)})
	var changes []ItemChange
	if decodeMeta(cur.Metadata, metaItemChanges, &changes) && len(changes) > 0 {
		if last := &changes[len(changes)-1]; last.Settlement.Kind == SettleCollect {
			last.Settlement.Status = CollectStatusPaid
			patch[metaItemChanges] = changes
		}
	}
	return patch
}

// clearedCollect is the metadata patch for "nothing open to collect".
func clearedCollect() map[string]interface{} {
	return map[string]interface{}{metaCollectRef: "", metaCollectIntentID: "", metaCollectAmount: 0.0, metaCollectFailed: []string{}}
}

// ForCustomer returns the order as its customer may see it. The change history stays, without the
// staff member, the payment ids and treasury's own messages.
func (o *Order) ForCustomer() *Order {
	changes := itemChangesOf(o.Metadata)
	if len(changes) == 0 {
		return o
	}
	for i := range changes {
		c := &changes[i]
		c.Key, c.ActorName, c.Settlement.Refunds, c.Settlement.Error = "", "", nil, ""
	}
	view := *o
	view.Metadata = maps.Clone(o.Metadata)
	for _, key := range []string{metaPaidFunds, metaCollectRef, metaCollectIntentID, metaCollectAmount, metaCollectFailed} {
		delete(view.Metadata, key)
	}
	view.Metadata[metaItemChanges] = changes
	view.Events = slices.Clone(o.Events)
	for i := range view.Events {
		if view.Events[i].EventType == eventItemsChanged {
			view.Events[i].Payload = nil
		}
	}
	return &view
}
