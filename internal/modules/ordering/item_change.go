package ordering

import (
	"errors"

	"github.com/Bengo-Hub/httpware/money"
	"github.com/google/uuid"
)

// Changing the items of a placed order. A customer calls after paying: an item has run out or they
// want something else. The outlet swaps the lines and the money follows: an equal swap moves
// nothing, a cheaper order gives the difference back (money or store credit), a dearer one leaves
// a balance to collect before hand-over. The delivery, packaging and small-order fees stay as the
// customer accepted them; a discount keeps its rate on the new items.
//
// Allowed from acceptance until the order leaves the outlet. After that a retail sale is returned
// and a hospitality sale is edited, both in the POS.

const (
	// metaItemChanges holds the order's item changes, oldest first ([]ItemChange).
	metaItemChanges = "item_changes"
	maxItemChanges  = 10

	// eventItemsChanged is the order's own history entry for a change.
	eventItemsChanged = "items_changed"
)

// How the money of a change is settled.
const (
	SettleNone        = "none"
	SettleRefund      = "refund"
	SettleStoreCredit = "store_credit"
	SettleCollect     = "collect"
)

// Status of a SettleCollect settlement.
const (
	CollectStatusAwaiting = "awaiting_payment"
	CollectStatusPaid     = "paid"
)

var (
	ErrOrderItemsLocked         = errors.New("items can only be changed between accepting the order and handing it over")
	ErrItemChangeUnpaid         = errors.New("confirm the customer's payment before changing the items")
	ErrItemChangeBooking        = errors.New("bookings and tickets cannot be changed here; reschedule or cancel them")
	ErrItemChangeNothing        = errors.New("choose what to take off or add")
	ErrItemChangeEmpty          = errors.New("at least one item must stay on the order; reject the order to cancel it")
	ErrItemChangeLine           = errors.New("that item is not on the order in this quantity")
	ErrItemChangeLimit          = errors.New("this order was already changed too many times")
	ErrItemChangeKey            = errors.New("an Idempotency-Key is required to change an order")
	ErrItemChangeSettle         = errors.New("choose how the customer gets the difference: refund or store_credit")
	ErrItemChangePrice          = errors.New("the price changed while you were editing; check the new total and confirm again")
	ErrItemChangeConflict       = errors.New("the order was updated by someone else; reload it and try again")
	ErrItemChangeCreditCustomer = errors.New("store credit needs a customer phone or contact on the order")
)

// ChangedLine is one line taken off or put on an order.
type ChangedLine struct {
	LineID     string  `json:"line_id"`
	SKU        string  `json:"sku"`
	Name       string  `json:"name"`
	Quantity   int     `json:"quantity"`
	TotalPrice float64 `json:"total_price"`
}

// ChangeSettlement is what the change means for the money.
type ChangeSettlement struct {
	Kind    string       `json:"kind"`
	Amount  float64      `json:"amount,omitempty"`
	Status  string       `json:"status,omitempty"`
	Refunds []RefundPart `json:"refunds,omitempty"`
	Error   string       `json:"error,omitempty"`
}

// open reports whether treasury still has to be asked for this settlement (never sent, or refused).
func (st ChangeSettlement) open() bool {
	return st.Status == RefundStatusRequested || st.Status == RefundStatusFailed
}

// ItemChange is one change of an order's items, kept on the order as its history.
type ItemChange struct {
	Revision   int              `json:"revision"`
	Key        string           `json:"key,omitempty"`
	At         string           `json:"at"`
	Reason     string           `json:"reason,omitempty"`
	ActorName  string           `json:"actor_name,omitempty"`
	Removed    []ChangedLine    `json:"removed,omitempty"`
	Added      []ChangedLine    `json:"added,omitempty"`
	OldTotal   float64          `json:"old_total"`
	NewTotal   float64          `json:"new_total"`
	Settlement ChangeSettlement `json:"settlement"`
}

// LineRemoval takes units off a line. LineID names the line; SKU is for orders the outlet received
// before lines carried their id.
type LineRemoval struct {
	LineID   uuid.UUID
	SKU      string
	Quantity int
}

func itemChangesOf(meta map[string]interface{}) []ItemChange {
	var changes []ItemChange
	decodeMeta(meta, metaItemChanges, &changes)
	return changes
}

func itemChangeByKey(changes []ItemChange, key string) *ItemChange {
	for i := range changes {
		if key != "" && changes[i].Key == key {
			return &changes[i]
		}
	}
	return nil
}

// itemsChangeable says why an order's items cannot be changed now, nil when they can.
func itemsChangeable(order *Order) error {
	switch order.Status {
	case OrderStatusConfirmed, OrderStatusPreparing, OrderStatusReady:
	default:
		return ErrOrderItemsLocked
	}
	// Cash on delivery is unpaid until hand-over. Anything else unpaid here is a manual M-Pesa code
	// the outlet has not checked yet, so nobody knows how much money there is.
	if order.PaymentStatus != PaymentStatusPaid && order.PaymentMethod != PaymentMethodCOD {
		return ErrItemChangeUnpaid
	}
	if floatMeta(order.Metadata, "deposit_amount") > 0 {
		return ErrItemChangeBooking
	}
	for _, it := range order.Items {
		if isBookingLine(it.Metadata) {
			return ErrItemChangeBooking
		}
	}
	if len(itemChangesOf(order.Metadata)) >= maxItemChanges {
		return ErrItemChangeLimit
	}
	return nil
}

func isBookingLine(meta map[string]interface{}) bool {
	service, _ := meta["is_service"].(bool)
	return service || isTicketItem(meta)
}

// takeOff removes units from the order's lines. It returns the lines that stay and what was taken
// off, each priced at the line's own charged price per unit (modifiers included).
func takeOff(items []OrderItem, removals []LineRemoval) (kept, removed []OrderItem, err error) {
	kept = append([]OrderItem(nil), items...)
	for _, r := range removals {
		if r.Quantity <= 0 {
			return nil, nil, ErrInvalidQuantity
		}
		left := r.Quantity
		for i := range kept {
			it := &kept[i]
			if left == 0 {
				break
			}
			if it.Quantity == 0 || (r.LineID != uuid.Nil && it.ID != r.LineID) || (r.LineID == uuid.Nil && it.InventorySKU != r.SKU) {
				continue
			}
			n := min(left, it.Quantity)
			out := *it
			out.Quantity = n
			out.TotalPrice = money.Round2(it.TotalPrice / float64(it.Quantity) * float64(n))
			removed = append(removed, out)
			it.TotalPrice = money.Round2(it.TotalPrice - out.TotalPrice)
			it.Quantity -= n
			left -= n
		}
		if left > 0 {
			return nil, nil, ErrItemChangeLine
		}
	}
	staying := kept[:0]
	for _, it := range kept {
		if it.Quantity > 0 {
			staying = append(staying, it)
		}
	}
	return staying, removed, nil
}

func linesTotal(items []OrderItem) float64 {
	sum := 0.0
	for _, it := range items {
		sum += it.TotalPrice
	}
	return money.Round2(sum)
}

// reprice moves the order's totals from lines worth before to lines worth after. Subtotal, tax,
// service fee and discount keep their share of the items; every other charge stays as accepted. A
// discount paid with loyalty points is worth the points, so it keeps its amount.
func reprice(order Order, before, after float64) Order {
	scale := func(v float64) float64 {
		if before <= 0 {
			return v
		}
		return money.Round2(v / before * after)
	}
	next := order
	next.Subtotal = scale(order.Subtotal)
	if before <= 0 {
		next.Subtotal = money.Round2(order.Subtotal + after - before)
	}
	next.TaxTotal = scale(order.TaxTotal)
	next.ServiceFee = scale(order.ServiceFee)
	next.DiscountTotal = scale(order.DiscountTotal)
	if order.LoyaltyPointsRedeemed > 0 {
		next.DiscountTotal = min(order.DiscountTotal, next.Subtotal)
	}
	next.GrandTotal = max(0, money.Round2(order.GrandTotal+
		(next.Subtotal-order.Subtotal)+(next.TaxTotal-order.TaxTotal)+
		(next.ServiceFee-order.ServiceFee)-(next.DiscountTotal-order.DiscountTotal)))
	return next
}

// planSettlement works out what the new total means for the money. next is the order with its new
// totals, funds and dueBefore the money held and still to collect before the change. The funds
// returned already have the refund taken off, so they always match the new total.
func planSettlement(next *Order, funds []PaidFund, dueBefore float64, settle string) (ChangeSettlement, []PaidFund, error) {
	if next.PaymentStatus != PaymentStatusPaid {
		if next.GrandTotal == dueBefore {
			return ChangeSettlement{Kind: SettleNone}, nil, nil
		}
		return ChangeSettlement{Kind: SettleCollect, Amount: next.GrandTotal, Status: CollectStatusAwaiting}, nil, nil
	}
	balance := money.Round2(next.GrandTotal - heldAmount(funds))
	switch {
	case balance == 0:
		return ChangeSettlement{Kind: SettleNone}, funds, nil
	case balance > 0:
		return ChangeSettlement{Kind: SettleCollect, Amount: balance, Status: CollectStatusAwaiting}, funds, nil
	}
	if settle != SettleRefund && settle != SettleStoreCredit {
		return ChangeSettlement{}, nil, ErrItemChangeSettle
	}
	parts, after := allocateRefund(funds, -balance)
	st := ChangeSettlement{Kind: settle, Amount: -balance, Status: RefundStatusRequested}
	if settle == SettleRefund {
		st.Refunds = parts
	}
	return st, after, nil
}

func changedLines(items []OrderItem) []ChangedLine {
	out := make([]ChangedLine, 0, len(items))
	for _, it := range items {
		out = append(out, ChangedLine{LineID: it.ID.String(), SKU: it.InventorySKU, Name: it.NameSnapshot,
			Quantity: it.Quantity, TotalPrice: it.TotalPrice})
	}
	return out
}
