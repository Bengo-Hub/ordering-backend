package ordering

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/platform/treasury"
)

const (
	// metaPaymentShortIntents lists intents that were paid but brought in less than the order asked
	// for. They never pay the order; staff refund them or collect the rest.
	metaPaymentShortIntents = "payment_short_intents"
	eventPaymentShort       = "payment_short"
	// intentPaidShort is balanceIntent's status for a paid intent that does not cover the balance.
	intentPaidShort = "paid_short"
	amountTolerance = 0.01
)

// ConfirmPaidIntent applies a payment treasury reported as succeeded to its order. It is the only
// way a treasury payment marks an order paid: the payment event, the poller and the retry check all
// come through here. The amount of the intent is read from treasury and must cover what the order
// asked for, because a customer can open an intent for their own order with any amount. paid is
// false when it did not cover it; that is recorded on the order and is not an error.
func (s *OrderService) ConfirmPaidIntent(ctx context.Context, tenantID, orderID, intentID uuid.UUID) (paid bool, err error) {
	if intentID == uuid.Nil {
		return false, errors.New("the payment names no intent, its amount cannot be checked")
	}
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return false, err
	}
	var intent *treasury.PaymentStatusResponse
	if s.treasuryClient != nil && amountAsked(order, intentID.String()) > 0 {
		if intent, err = s.treasuryClient.GetPaymentStatus(ctx, tenantID, intentID); err != nil {
			return false, fmt.Errorf("check the amount paid: %w", err)
		}
	}
	if !s.takePaidIntent(ctx, order, intentID, intent) {
		return false, nil
	}
	_, err = s.UpdatePaymentStatus(ctx, tenantID, orderID, PaymentStatusPaid, nil)
	return err == nil, err
}

// takePaidIntent records a paid intent on the order when it covers the amount asked, else notes the
// shortfall and returns false. intent is treasury's answer; nil skips the check.
func (s *OrderService) takePaidIntent(ctx context.Context, order *Order, intentID uuid.UUID, intent *treasury.PaymentStatusResponse) bool {
	if intent != nil {
		if reason := shortfall(order, intentID.String(), intent); reason != "" {
			s.recordShortPayment(ctx, order, intentID.String(), reason)
			return false
		}
	}
	s.recordPaidIntent(ctx, order.TenantID, order.ID, intentID)
	return true
}

// amountAsked is what a payment on the intent has to bring in: the open balance when the intent
// collects one, else what the order asked for at checkout. It is 0 for an order that is already
// paid, where any other payment is one too many and is listed for a refund.
func amountAsked(order *Order, intentID string) float64 {
	open := stringMeta(order.Metadata, metaCollectIntentID)
	if open != "" && (open == intentID || slices.Contains(stringSliceMeta(order.Metadata, metaCollectFailed), intentID)) {
		return floatMeta(order.Metadata, metaCollectAmount)
	}
	if order.PaymentStatus == PaymentStatusPaid {
		return 0
	}
	return payableAmountOf(order)
}

// shortfall says in plain words why the intent does not cover the amount asked, or "" when it does.
func shortfall(order *Order, intentID string, intent *treasury.PaymentStatusResponse) string {
	asked := amountAsked(order, intentID)
	if asked <= 0 {
		return ""
	}
	sameCurrency := intent.Currency == "" || order.Currency == "" || strings.EqualFold(intent.Currency, order.Currency)
	if sameCurrency && float64(intent.Amount) >= asked-amountTolerance {
		return ""
	}
	return fmt.Sprintf("%s %.2f was paid, the order asked for %s %.2f", intent.Currency, float64(intent.Amount), order.Currency, asked)
}

// recordShortPayment notes the short payment once: as a failed attempt while the order waits for
// its payment (the order page and staff see the reason), and in the order's history.
func (s *OrderService) recordShortPayment(ctx context.Context, order *Order, intentID, reason string) {
	now := time.Now()
	wrote, err := s.repo.MergeOrderMetadataIf(ctx, order.TenantID, order.ID, func(cur OrderSnapshot) map[string]interface{} {
		return shortPaymentPatch(cur, intentID, reason, now)
	})
	if err != nil {
		s.logger.Warn("could not record a short payment", zap.String("order_id", order.ID.String()), zap.Error(err))
	}
	if !wrote {
		return
	}
	s.logger.Error("a payment does not cover its order; the order is not marked paid",
		zap.String("order_id", order.ID.String()), zap.String("intent_id", intentID), zap.String("reason", reason))
	s.createOrderEvent(ctx, order.ID, eventPaymentShort, "", "", map[string]interface{}{
		"intent_id": intentID, "reason": reason,
	}, nil, "system", "")
}

func shortPaymentPatch(cur OrderSnapshot, intentID, reason string, at time.Time) map[string]interface{} {
	short := stringSliceMeta(cur.Metadata, metaPaymentShortIntents)
	if slices.Contains(short, intentID) {
		return nil
	}
	patch := map[string]interface{}{metaPaymentShortIntents: append(short, intentID)}
	if cur.PaymentStatus != PaymentStatusPaid {
		maps.Copy(patch, PaymentFailurePatch(cur.Metadata, intentID, reason, at))
	}
	return patch
}
