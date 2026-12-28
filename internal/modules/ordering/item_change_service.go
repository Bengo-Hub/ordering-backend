package ordering

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/money"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/payref"
	"github.com/bengobox/ordering-backend/internal/platform/events"
	"github.com/bengobox/ordering-backend/internal/platform/treasury"
)

// balanceAttemptBase keeps the treasury references of a changed order's balance (attempt 101 for
// revision 1) clear of the customer's own payment retries, which count up from 1.
const balanceAttemptBase = 100

// ItemChangeInput is a request to change a placed order's items.
type ItemChangeInput struct {
	TenantID, OrderID uuid.UUID
	Key               string // Idempotency-Key; a repeat returns the first change
	Remove            []LineRemoval
	Add               []CreateOrderItemInput // prices are taken from the catalog, never from the caller
	Settle            string                 // SettleRefund or SettleStoreCredit, for a paid order that gets cheaper
	Reason            string
	ActorName         string
	ActorID           *uuid.UUID
	// ExpectedTotal is the total staff saw in the preview; a different one stops the change.
	ExpectedTotal *float64
	Preview       bool
}

// ItemChangeResult is a change as made, or with Preview as it would be made.
type ItemChangeResult struct {
	Preview    bool       `json:"preview"`
	Change     ItemChange `json:"change"`
	GrandTotal float64    `json:"grand_total"`
	AmountDue  float64    `json:"amount_due"`
	// Outlet is what ordering.order.items_changed carries, so the POS that asked can update its own
	// copy at once.
	Outlet map[string]interface{} `json:"outlet,omitempty"`
}

// ChangeOrderItems takes items off a placed order and puts others on, then settles the difference.
// The lines, totals and the settlement decided are saved together; asking treasury comes after, so
// a refused refund never undoes the change. Repeating the request with the same key finishes what
// was left open.
func (s *OrderService) ChangeOrderItems(ctx context.Context, in ItemChangeInput) (*ItemChangeResult, error) {
	order, err := s.repo.GetOrder(ctx, in.TenantID, in.OrderID)
	if err != nil {
		return nil, err
	}
	if order.Items, err = s.repo.ListOrderItems(ctx, order.ID); err != nil {
		return nil, err
	}
	if !in.Preview {
		if in.Key == "" {
			return nil, ErrItemChangeKey
		}
		if prior := itemChangeByKey(itemChangesOf(order.Metadata), in.Key); prior != nil {
			return s.settleItemChange(ctx, order, *prior)
		}
	}
	if err := itemsChangeable(order); err != nil {
		return nil, err
	}
	plan, err := s.planItemChange(ctx, order, in)
	if err != nil {
		return nil, err
	}
	next, change := plan.order, plan.change
	if in.Preview {
		return &ItemChangeResult{Preview: true, Change: change, GrandTotal: next.GrandTotal, AmountDue: AmountToCollect(next)}, nil
	}
	if in.ExpectedTotal != nil && money.Round2(*in.ExpectedTotal) != next.GrandTotal {
		return nil, fmt.Errorf("%w (new total %.2f)", ErrItemChangePrice, next.GrandTotal)
	}

	// Hold the added items first: when they are sold out nothing has changed yet.
	extraHold, err := s.reserveStockForOrderItems(ctx, order.TenantID, order.OutletID, order.ID, stockLines(plan.added), in.Key+"-added")
	if err != nil {
		return nil, err
	}
	applied, err := s.repo.ApplyItemChange(ctx, next, order.UpdatedAt, plan.kept, plan.added)
	if err != nil || !applied {
		s.releaseReservationOnError(ctx, order.TenantID, extraHold)
		if err == nil {
			err = ErrItemChangeConflict
		}
		return nil, err
	}
	go s.moveReservation(context.WithoutCancel(ctx), next, []*uuid.UUID{order.ReservationID, extraHold}, in.Key)

	s.createOrderEvent(ctx, order.ID, eventItemsChanged, "", "", map[string]interface{}{"change": change}, in.ActorID, "outlet", "")
	s.logger.Info("order items changed", zap.String("order_id", order.ID.String()), zap.Int("revision", change.Revision),
		zap.Float64("old_total", change.OldTotal), zap.Float64("new_total", change.NewTotal), zap.String("settlement", change.Settlement.Kind))
	return s.settleItemChange(ctx, next, change)
}

// itemChangePlan is a priced change, not saved yet.
type itemChangePlan struct {
	order       *Order // the order as it will be: lines, totals, metadata
	kept, added []OrderItem
	change      ItemChange
}

func (s *OrderService) planItemChange(ctx context.Context, order *Order, in ItemChangeInput) (*itemChangePlan, error) {
	if len(in.Remove) == 0 && len(in.Add) == 0 {
		return nil, ErrItemChangeNothing
	}
	kept, removed, err := takeOff(order.Items, in.Remove)
	if err != nil {
		return nil, err
	}
	added, err := s.priceAddedLines(ctx, order, in)
	if err != nil {
		return nil, err
	}
	items := append(append([]OrderItem(nil), kept...), added...)
	if len(items) == 0 {
		return nil, ErrItemChangeEmpty
	}

	priced := reprice(*order, linesTotal(order.Items), linesTotal(items))
	next := &priced
	next.Items = items
	if order.LoyaltyPointsEarned > 0 {
		next.LoyaltyPointsEarned = s.loyaltySvc.CalculatePointsForAmount(next.GrandTotal)
	}

	settle := in.Settle
	if in.Preview && settle == "" {
		settle = SettleRefund // staff choose after seeing the amount
	}
	settlement, funds, err := planSettlement(next, paidFundsOf(order), AmountToCollect(order), settle)
	if err != nil {
		return nil, err
	}
	if settlement.Kind == SettleStoreCredit && order.CrmContactID == nil && s.orderContactInfo(ctx, order).Phone == "" {
		return nil, ErrItemChangeCreditCustomer
	}

	changes := itemChangesOf(order.Metadata)
	change := ItemChange{
		Revision: len(changes) + 1, Key: in.Key, At: time.Now().UTC().Format(time.RFC3339),
		Reason: strings.TrimSpace(in.Reason), ActorName: in.ActorName,
		Removed: changedLines(removed), Added: changedLines(added),
		OldTotal: order.GrandTotal, NewTotal: next.GrandTotal, Settlement: settlement,
	}
	next.Metadata = mergeMetadata(map[string]interface{}{}, order.Metadata)
	next.Metadata = mergeMetadata(next.Metadata, map[string]interface{}{metaItemChanges: append(changes, change)})
	if funds != nil {
		next.Metadata[metaPaidFunds] = funds
	}
	next.ReservationID = nil
	return &itemChangePlan{order: next, kept: kept, added: added, change: change}, nil
}

// priceAddedLines prices the added items from the catalog, exactly as checkout does.
func (s *OrderService) priceAddedLines(ctx context.Context, order *Order, in ItemChangeInput) ([]OrderItem, error) {
	if len(in.Add) == 0 {
		return nil, nil
	}
	for _, it := range in.Add {
		if it.Quantity <= 0 {
			return nil, ErrInvalidQuantity
		}
		if it.InventorySKU == "" {
			return nil, ErrCatalogItemUnavailable
		}
	}
	tenant, err := s.repo.GetTenantByID(ctx, order.TenantID)
	if err != nil {
		return nil, err
	}
	customerKey := s.orderContactInfo(ctx, order).Phone
	if order.CustomerID != nil {
		customerKey = order.CustomerID.String()
	}
	priced, err := s.priceItems(ctx, tenant.Slug, order.TenantID, in.Add, customerKey, !in.Preview)
	if err != nil {
		return nil, err
	}
	lines := make([]OrderItem, 0, len(priced))
	for _, it := range priced {
		if itemType, _ := it.Metadata["item_type"].(string); isBookingLine(it.Metadata) || strings.EqualFold(itemType, "SERVICE") {
			return nil, ErrItemChangeBooking
		}
		line := orderLineFromInput(order.ID, it)
		line.ID = uuid.New()
		lines = append(lines, line)
	}
	return lines, nil
}

// settleItemChange moves the money of a saved change, tells the outlet and returns the result. It
// only does what is still open, so it is safe to run again.
func (s *OrderService) settleItemChange(ctx context.Context, order *Order, change ItemChange) (*ItemChangeResult, error) {
	ctx = context.WithoutCancel(ctx) // the items are saved; a till that stopped waiting must not stop the refund
	st := &change.Settlement
	reason := "Order " + order.OrderNumber + " changed"
	var err error
	if st.open() {
		switch st.Kind {
		case SettleRefund:
			err = s.sendRefundParts(ctx, order, st.Refunds, reason, fmt.Sprintf("change-%s-%d", order.ID, change.Revision))
			st.Status = refundPartsStatus(st.Refunds)
		case SettleStoreCredit:
			st.Status = RefundStatusCompleted
			if err = s.grantStoreCredit(ctx, order, change, reason); err != nil {
				st.Status = RefundStatusFailed
			}
		}
	}
	if cErr := s.syncBalanceIntent(ctx, order); cErr != nil {
		err = cErr
	}
	st.Error = ""
	if err != nil {
		st.Error = err.Error()
		s.logger.Error("order changed, but its money is not settled yet", zap.String("order_id", order.ID.String()),
			zap.Int("revision", change.Revision), zap.String("settlement", st.Kind), zap.Error(err))
	}
	if _, wErr := s.repo.MergeOrderMetadataIf(ctx, order.TenantID, order.ID, func(cur OrderSnapshot) map[string]interface{} {
		changes := itemChangesOf(cur.Metadata)
		saved := itemChangeByKey(changes, change.Key)
		if saved == nil || (saved.Settlement.Kind == SettleCollect && saved.Settlement.Status == CollectStatusPaid) {
			return nil
		}
		saved.Settlement = *st
		return map[string]interface{}{metaItemChanges: changes}
	}); wErr != nil {
		return nil, wErr
	}
	return &ItemChangeResult{Change: change, GrandTotal: order.GrandTotal, AmountDue: AmountToCollect(order),
		Outlet: s.publishItemsChanged(ctx, order, change)}, nil
}

func (s *OrderService) grantStoreCredit(ctx context.Context, order *Order, change ItemChange, reason string) error {
	if s.treasuryClient == nil {
		return ErrTreasuryNotConfigured
	}
	ci := s.orderContactInfo(ctx, order)
	return s.treasuryClient.GrantStoreCredit(ctx, treasury.StoreCreditRequest{
		TenantID:     order.TenantID,
		RefundID:     uuid.NewSHA1(order.ID, []byte(fmt.Sprintf("store-credit-%d", change.Revision))),
		Reference:    order.OrderNumber,
		Amount:       change.Settlement.Amount,
		Currency:     order.Currency,
		Reason:       reason,
		OutletID:     order.OutletID,
		CrmContactID: order.CrmContactID,
		Phone:        ci.Phone,
		Name:         ci.Name,
	})
}

// syncBalanceIntent keeps one open treasury intent for what a changed order still has to collect,
// whoever collects it: the customer online, the counter or the rider. It replaces the intent when
// the amount moved and closes it when nothing is due. An order that never changed keeps its
// checkout intent.
func (s *OrderService) syncBalanceIntent(ctx context.Context, order *Order) error {
	changes := itemChangesOf(order.Metadata)
	if s.treasuryClient == nil || len(changes) == 0 {
		return nil
	}
	unpaid := order.PaymentStatus != PaymentStatusPaid
	due, open := AmountToCollect(order), stringMeta(order.Metadata, metaCollectIntentID)
	if open != "" && floatMeta(order.Metadata, metaCollectAmount) == due {
		return nil
	}
	if open == "" {
		if due == 0 || (unpaid && due == changes[0].OldTotal) {
			return nil // nothing to collect, or the checkout intent still has the right amount
		}
		if unpaid && order.PaymentIntentID != nil {
			open = order.PaymentIntentID.String()
		}
	}
	var err error
	if due > 0 {
		_, err = s.openBalanceIntent(ctx, order, due, nil)
	} else {
		err = s.stampOrderMetadata(ctx, order, clearedCollect())
	}
	if err != nil {
		return err
	}
	s.cancelIntent(ctx, order, open)
	return nil
}

// openBalanceIntent opens a treasury intent for due and makes it the one the order is collected on.
// failed lists the intents it replaces because their payment failed.
func (s *OrderService) openBalanceIntent(ctx context.Context, order *Order, due float64, failed []string) (uuid.UUID, error) {
	// The reference names the change and the try, so a repeat gets the same intent back from treasury.
	attempt := balanceAttemptBase*(1+len(failed)) + len(itemChangesOf(order.Metadata))
	ci := s.orderContactInfo(ctx, order)
	intentID, err := s.openOrderIntent(ctx, order, due, ci.Email, ci.Phone, attempt)
	if err != nil {
		return uuid.Nil, err
	}
	if order.PaymentStatus != PaymentStatusPaid {
		s.recordOrderIntent(ctx, order, intentID)
	}
	return intentID, s.stampOrderMetadata(ctx, order, map[string]interface{}{
		metaCollectRef:      payref.BuildAttempt("ORD", "", order.TenantID, order.ID, attempt),
		metaCollectIntentID: intentID.String(),
		metaCollectAmount:   due,
		metaCollectFailed:   failed,
	})
}

// balanceIntent returns the open intent for the balance of a paid, changed order and where treasury
// says it stands. A payment whose event was missed is recorded on the way.
func (s *OrderService) balanceIntent(ctx context.Context, order *Order) (id uuid.UUID, status string, err error) {
	if err := s.syncBalanceIntent(ctx, order); err != nil {
		return uuid.Nil, "", err
	}
	if id, err = uuid.Parse(stringMeta(order.Metadata, metaCollectIntentID)); err != nil {
		return uuid.Nil, "", nil // nothing to collect
	}
	st, err := s.treasuryClient.GetPaymentStatus(ctx, order.TenantID, id)
	if err != nil {
		return uuid.Nil, "", err
	}
	if st.Status == "succeeded" && !s.takePaidIntent(ctx, order, id, st) {
		return id, intentPaidShort, nil
	}
	return id, st.Status, nil
}

// balancePayment is RetryOrderPayment for a paid order that became dearer: the customer pays the
// balance online. It has no deadline, because the counter or the rider collects what is still open
// at hand-over.
func (s *OrderService) balancePayment(ctx context.Context, order *Order) (*PaymentRetryResult, error) {
	due := BalanceDue(order)
	if due == 0 {
		return nil, ErrPaymentAlreadyCompleted
	}
	id, status, err := s.balanceIntent(ctx, order)
	reused := true
	switch {
	case err != nil:
	case status == "succeeded":
		return nil, ErrPaymentAlreadyCompleted
	case status == "processing":
		return nil, ErrPaymentInFlight
	case status != "pending": // failed, cancelled or paid short: it cannot take another payment
		reused = false
		id, err = s.openBalanceIntent(ctx, order, due, append(stringSliceMeta(order.Metadata, metaCollectFailed), id.String()))
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPaymentInitiateFailed, err)
	}
	return &PaymentRetryResult{
		OrderID: order.ID, OrderNumber: order.OrderNumber, PaymentIntentID: id.String(),
		InitiateURL: s.initiateURL(order.TenantID, id), Amount: due, Currency: order.Currency, Reused: reused,
	}, nil
}

// cancelIntent closes an intent nobody should pay any more. Best effort: a payment that still
// lands on it is listed as an extra payment to refund (paidIntentPatch).
func (s *OrderService) cancelIntent(ctx context.Context, order *Order, intentID string) {
	id, err := uuid.Parse(intentID)
	if err != nil || s.treasuryClient == nil {
		return
	}
	if err := s.treasuryClient.CancelPaymentIntent(ctx, order.TenantID, id); err != nil {
		s.logger.Warn("could not cancel a replaced payment intent", zap.String("order_id", order.ID.String()),
			zap.String("intent_id", intentID), zap.Error(err))
	}
}

// OrderBalance is what the counter checks before handing an order over. Status lets the till skip an
// order that was cancelled before its confirmation got through.
type OrderBalance struct {
	OrderID       uuid.UUID     `json:"order_id"`
	Status        OrderStatus   `json:"status"`
	PaymentStatus PaymentStatus `json:"payment_status"`
	GrandTotal    float64       `json:"grand_total"`
	AmountDue     float64       `json:"amount_due"`
}

// CheckOrderBalance returns what the customer still has to pay for an order. When a changed order
// has a balance open, treasury is asked whether it was paid, so a missed payment event never makes
// the counter collect the same money twice.
func (s *OrderService) CheckOrderBalance(ctx context.Context, tenantID, orderID uuid.UUID) (*OrderBalance, error) {
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return nil, err
	}
	if len(itemChangesOf(order.Metadata)) > 0 && order.PaymentStatus == PaymentStatusPaid && s.treasuryClient != nil {
		_, status, err := s.balanceIntent(ctx, order)
		if err != nil {
			return nil, err
		}
		if status == "succeeded" {
			if order, err = s.repo.GetOrder(ctx, tenantID, orderID); err != nil {
				return nil, err
			}
		}
	}
	return &OrderBalance{OrderID: order.ID, Status: order.Status, PaymentStatus: order.PaymentStatus, GrandTotal: order.GrandTotal, AmountDue: AmountToCollect(order)}, nil
}

// balancePaid tells the outlet that the balance of a changed order came in.
func (s *OrderService) balancePaid(ctx context.Context, tenantID, orderID uuid.UUID) {
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		s.logger.Warn("balance paid, but the outlet was not told", zap.String("order_id", orderID.String()), zap.Error(err))
		return
	}
	s.createOrderEvent(ctx, orderID, "balance_paid", "", "", nil, nil, "system", "")
	if changes := itemChangesOf(order.Metadata); len(changes) > 0 {
		s.publishItemsChanged(ctx, order, changes[len(changes)-1])
	}
}

// publishItemsChanged emits ordering.order.items_changed and returns its payload. removed and added
// say what this change did, for messages. items and the money are the whole order as it is now, so
// the outlet can catch up from any one event; items_revision and as_of let it drop older ones.
func (s *OrderService) publishItemsChanged(ctx context.Context, order *Order, change ItemChange) map[string]interface{} {
	if len(order.Items) == 0 {
		if items, err := s.repo.ListOrderItems(ctx, order.ID); err == nil {
			order.Items = items
		}
	}
	ci := s.orderContactInfo(ctx, order)
	payload := itemsChangedPayload(order, change)
	payload["customer_name"], payload["customer_email"], payload["customer_phone"] = ci.Name, ci.Email, ci.Phone
	payload["notification"] = map[string]interface{}{"target": "customer", "recipient_email": ci.Email, "recipient_phone": ci.Phone}
	if s.eventPublisher != nil {
		if err := s.eventPublisher.PublishOrderItemsChanged(events.WithCRMContact(ctx, order.CrmContactID), order.TenantID, order.ID, payload); err != nil {
			s.logger.Warn("publish order.items_changed failed", zap.String("order_id", order.ID.String()), zap.Error(err))
		}
	}
	return payload
}

func itemsChangedPayload(order *Order, change ItemChange) map[string]interface{} {
	isNew := make(map[string]bool, len(change.Added))
	for _, line := range change.Added {
		isNew[line.LineID] = true
	}
	added := make([]map[string]interface{}, 0, len(change.Added))
	items := make([]map[string]interface{}, 0, len(order.Items))
	for _, it := range order.Items {
		line := outletLinePayload(it)
		items = append(items, line)
		if isNew[it.ID.String()] {
			added = append(added, line)
		}
	}
	return map[string]interface{}{
		"order_id":          order.ID.String(),
		"order_number":      order.OrderNumber,
		"tenant_id":         order.TenantID.String(),
		"outlet_id":         order.OutletID.String(),
		"fulfillment_type":  string(order.FulfillmentType),
		"revision":          change.Revision,
		"reason":            change.Reason,
		"actor_name":        change.ActorName,
		"removed":           change.Removed,
		"added":             added,
		"items":             items,
		"items_revision":    len(itemChangesOf(order.Metadata)),
		"old_total":         change.OldTotal,
		"settlement":        change.Settlement,
		"payment_status":    string(order.PaymentStatus),
		"payment_method":    string(order.PaymentMethod),
		"cash_on_delivery":  CashAtHandover(order), // what the rider collects now
		"currency":          order.Currency,
		"grand_total":       order.GrandTotal,
		"discount_total":    order.DiscountTotal,
		"amount_paid":       heldAmount(paidFundsOf(order)),
		"amount_due":        AmountToCollect(order),
		"balance_intent_id": stringMeta(order.Metadata, metaCollectIntentID),
		"as_of":             time.Now().UTC().Format(time.RFC3339Nano),
	}
}

// moveReservation swaps the order's stock hold for one that matches its new lines. The old holds go
// first, so the last unit of an item that stays is not counted against itself. Without a new hold
// the goods can still be sold elsewhere until the hand-over takes them out of stock (settleStock).
func (s *OrderService) moveReservation(ctx context.Context, order *Order, holds []*uuid.UUID, key string) {
	if s.inventoryClient == nil {
		return
	}
	hold := func(id *uuid.UUID) *Order { return &Order{ID: order.ID, TenantID: order.TenantID, ReservationID: id} }
	for _, id := range holds {
		s.releaseOrderReservation(ctx, hold(id), "order_items_changed")
	}
	id, err := s.reserveStockForOrderItems(ctx, order.TenantID, order.OutletID, order.ID, stockLines(order.Items), key)
	if err != nil || id == nil {
		s.logger.Warn("changed order has no stock hold; its stock is deducted at hand-over",
			zap.String("order_id", order.ID.String()), zap.Error(err))
		return
	}
	if ok, err := s.repo.SetOrderReservation(ctx, order.TenantID, order.ID, *id); err != nil || !ok {
		s.logger.Warn("changed order moved on before its stock hold was saved", zap.String("order_id", order.ID.String()), zap.Error(err))
		s.releaseOrderReservation(ctx, hold(id), "order_items_changed")
	}
}

// stockLines turns saved order lines back into what the stock reservation takes, modifiers included.
func stockLines(items []OrderItem) []CreateOrderItemInput {
	out := make([]CreateOrderItemInput, 0, len(items))
	for _, it := range items {
		in := CreateOrderItemInput{InventorySKU: it.InventorySKU, Quantity: it.Quantity, Metadata: it.Metadata}
		decodeMeta(it.Metadata, "modifiers", &in.Modifiers)
		out = append(out, in)
	}
	return out
}
