package ordering

import (
	"context"

	"github.com/Bengo-Hub/httpware/money"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/platform/events"
	"github.com/bengobox/ordering-backend/internal/platform/treasury"
)

const (
	// metaRefundStatus is the order metadata key holding where the order's full refund stands.
	metaRefundStatus = "refund_status"
	// metaRefundParts lists what that refund drew on each payment ([]RefundPart).
	metaRefundParts = "refund_parts"
)

// Refund progress of an order. Only RefundStatusCompleted means the customer has the money.
const (
	RefundStatusCompleted = "refunded"
	// RefundStatusRequested: decided on our side, treasury has not been asked yet.
	RefundStatusRequested = "requested"
	// RefundStatusProcessing: the payment gateway is sending the money back.
	RefundStatusProcessing = "processing"
	// RefundStatusAwaitingPayout: treasury recorded the refund, staff must send the money from the
	// till or paybill that received it and mark it paid.
	RefundStatusAwaitingPayout = "awaiting_payout"
	// RefundStatusFailed: treasury refused the refund or could not be reached.
	RefundStatusFailed = "failed"
	// RefundStatusManual: the order has no payment on record to refund.
	RefundStatusManual = "manual_required"
)

// refundOutcome maps treasury's refund status to the order's, and reports whether the money is
// already back with the customer. An unknown status is treated as not paid out yet.
func refundOutcome(treasuryStatus string) (status string, moneyReturned bool) {
	switch treasuryStatus {
	case "succeeded":
		return RefundStatusCompleted, true
	case "processing":
		return RefundStatusProcessing, false
	case "failed":
		return RefundStatusFailed, false
	default:
		return RefundStatusAwaitingPayout, false
	}
}

// refundPartsStatus is the status of a refund drawn on several payments: the part that needs the
// most attention decides.
func refundPartsStatus(parts []RefundPart) string {
	if len(parts) == 0 {
		return RefundStatusManual
	}
	for _, worst := range []string{RefundStatusFailed, RefundStatusRequested, RefundStatusManual, RefundStatusAwaitingPayout, RefundStatusProcessing} {
		for _, p := range parts {
			if p.Status == worst {
				return worst
			}
		}
	}
	return RefundStatusCompleted
}

// paidIntentOf is the treasury intent that took the order's money (uuid.Nil when none is known).
func paidIntentOf(order *Order) uuid.UUID {
	for _, key := range []string{metaPaymentPaidIntentID, metaPaymentIntentID} {
		if id, err := uuid.Parse(stringMeta(order.Metadata, key)); err == nil && id != uuid.Nil {
			return id
		}
	}
	if order.PaymentIntentID != nil {
		return *order.PaymentIntentID
	}
	return uuid.Nil
}

// handedOver reports whether the customer already has the order, so its sale is on the books.
func handedOver(order *Order) bool { return order.DeliveredAt != nil || order.CompletedAt != nil }

// sendRefundParts asks treasury for every part it has not taken on yet and records its answer on
// the part. key makes a repeat safe: treasury answers it with the first refund. The error is the
// last refusal, for the staff member waiting on the answer.
func (s *OrderService) sendRefundParts(ctx context.Context, order *Order, parts []RefundPart, reason, key string) error {
	var failed error
	delivered := handedOver(order)
	for i := range parts {
		p := &parts[i]
		if p.Status != RefundStatusRequested && p.Status != RefundStatusFailed {
			continue
		}
		intentID, err := uuid.Parse(p.IntentID)
		if s.treasuryClient == nil || err != nil {
			p.Status = RefundStatusManual
			s.logger.Warn("money to refund has no payment on record; the refund must be done by hand",
				zap.String("order_id", order.ID.String()))
			continue
		}
		req := treasury.RefundRequest{
			TenantID:       order.TenantID,
			PaymentID:      intentID,
			Amount:         p.Amount,
			Reason:         reason,
			FromDeposit:    !delivered,
			IdempotencyKey: refundPartKey(key, *p),
		}
		if delivered && order.GrandTotal > 0 {
			req.TaxAmount = money.Round2(p.Amount * order.TaxTotal / order.GrandTotal)
		}
		resp, err := s.treasuryClient.CreateRefund(ctx, req)
		if err != nil {
			p.Status, failed = RefundStatusFailed, err
			s.logger.Error("order refund failed", zap.String("order_id", order.ID.String()), zap.Error(err))
			continue
		}
		p.Status, _ = refundOutcome(resp.Status)
		p.TransactionID = resp.ID.String()
	}
	return failed
}

// refundPartKey is the idempotency key of one part. A part whose refund treasury recorded and the
// gateway then refused gets a new key, because the old one would only return the refused refund.
func refundPartKey(key string, p RefundPart) string {
	key += "-" + p.IntentID
	if p.Status == RefundStatusFailed && p.TransactionID != "" {
		key += "-after-" + p.TransactionID
	}
	return key
}

// requestFullRefund asks treasury to give back everything still held for the order. It stamps the
// refund on the in-memory order and flips payment_status to refunded only when all the money has
// moved. The caller persists both (recordRefundOutcome).
func (s *OrderService) requestFullRefund(ctx context.Context, order *Order, reason string) error {
	if order.Metadata == nil {
		order.Metadata = map[string]interface{}{}
	}
	// A second request goes on with the parts of the first, so only what failed is asked again.
	var parts []RefundPart
	if !decodeMeta(order.Metadata, metaRefundParts, &parts) || len(parts) == 0 {
		funds := paidFundsOf(order)
		parts, _ = allocateRefund(funds, heldAmount(funds))
	}
	err := s.sendRefundParts(ctx, order, parts, reason, "refund-"+order.ID.String())
	order.Metadata[metaRefundParts] = parts
	status := refundPartsStatus(parts)
	order.Metadata[metaRefundStatus] = status
	if status == RefundStatusCompleted {
		order.PaymentStatus = PaymentStatusRefunded
	}
	return err
}

// markRefundPart moves the part with transactionID to status and reports whether that changed it.
func markRefundPart(parts []RefundPart, transactionID, status string) bool {
	for i := range parts {
		if transactionID != "" && parts[i].TransactionID == transactionID && parts[i].Status != status {
			parts[i].Status = status
			return true
		}
	}
	return false
}

// refundProgressPatch is the metadata patch for treasury's news about one refund: the gateway
// finished it, or staff sent the money by hand and marked it paid. nil when the order does not
// know the refund or already has this status.
func refundProgressPatch(meta map[string]interface{}, transactionID, status string) map[string]interface{} {
	var parts []RefundPart
	if decodeMeta(meta, metaRefundParts, &parts) && markRefundPart(parts, transactionID, status) {
		return map[string]interface{}{metaRefundParts: parts, metaRefundStatus: refundPartsStatus(parts)}
	}
	changes := itemChangesOf(meta)
	for i := range changes {
		st := &changes[i].Settlement
		if st.Kind == SettleRefund && markRefundPart(st.Refunds, transactionID, status) {
			st.Status = refundPartsStatus(st.Refunds)
			return map[string]interface{}{metaItemChanges: changes}
		}
	}
	return nil
}

// RecordRefundProgress applies treasury's news about a refund to the order, and tells the customer
// once the money has gone out. Idempotent.
func (s *OrderService) RecordRefundProgress(ctx context.Context, tenantID, orderID uuid.UUID, news treasury.RefundNews) error {
	status, moneyReturned := refundOutcome(news.Status)
	wrote, err := s.repo.MergeOrderMetadataIf(ctx, tenantID, orderID, func(cur OrderSnapshot) map[string]interface{} {
		return refundProgressPatch(cur.Metadata, news.TransactionID, status)
	})
	// Nothing written can still be news for the customer: the gateway paid while we asked, or staff
	// made the refund in treasury and the order does not know it.
	if err != nil || (!wrote && !moneyReturned) {
		return err
	}
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return err
	}
	if moneyReturned {
		s.publishRefundPaid(ctx, order, news)
	}
	if !wrote {
		return nil
	}
	s.createOrderEvent(ctx, orderID, "refund_"+status, "", "", map[string]interface{}{"transaction_id": news.TransactionID}, nil, "system", "")
	if stringMeta(order.Metadata, metaRefundStatus) != RefundStatusCompleted || order.PaymentStatus != PaymentStatusPaid {
		return nil
	}
	order.PaymentStatus = PaymentStatusRefunded
	_, err = s.repo.UpdatePaymentStatusAtomic(ctx, tenantID, orderID, PaymentStatusPaid, order)
	return err
}

// publishRefundPaid emits ordering.order.refund_paid, the customer's message that their money is on
// its way back. An order can have several refunds, and treasury's news can arrive twice, so the
// refund's own id tells them apart.
func (s *OrderService) publishRefundPaid(ctx context.Context, order *Order, news treasury.RefundNews) {
	if s.eventPublisher == nil {
		return
	}
	payload := refundPaidPayload(order, s.orderContactInfo(ctx, order), news)
	if err := s.eventPublisher.PublishOrderRefundPaid(events.WithCRMContact(ctx, order.CrmContactID), order.TenantID, order.ID, payload); err != nil {
		s.logger.Warn("publish order.refund_paid failed; the customer was not told",
			zap.String("order_id", order.ID.String()), zap.String("transaction_id", news.TransactionID), zap.Error(err))
	}
}

func refundPaidPayload(order *Order, ci contactInfo, news treasury.RefundNews) map[string]interface{} {
	currency := news.Currency
	if currency == "" {
		currency = order.Currency
	}
	return map[string]interface{}{
		"order_id":       order.ID.String(),
		"order_number":   order.OrderNumber,
		"tenant_id":      order.TenantID.String(),
		"outlet_id":      order.OutletID.String(),
		"transaction_id": news.TransactionID,
		"amount":         news.Amount,
		"currency":       currency,
		"reason":         news.Reason,
		"customer_name":  ci.Name,
		"customer_email": ci.Email,
		"customer_phone": ci.Phone,
	}
}
