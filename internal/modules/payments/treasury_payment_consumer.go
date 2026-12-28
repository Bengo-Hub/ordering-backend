package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/platform/treasury"
)

const (
	// Fresh durable name (the earlier push durable is intentionally abandoned). A PULL consumer is
	// used so BOTH ordering replicas can share one durable (work-queue semantics) and it survives pod
	// restarts — unlike push durables, which fail every replica after the first with "consumer is
	// already bound to a subscription".
	treasuryPaymentDurable = "ordering-treasury-pay"
	// treasuryRefundDurable follows refunds treasury could not finish on the spot.
	treasuryRefundDurable     = "ordering-treasury-refund"
	treasuryPaymentAckWait    = 30 * time.Second
	treasuryPaymentMaxDeliver = 8
	treasuryPaymentFetchBatch = 10
	treasuryPaymentFetchWait  = 5 * time.Second
)

// TreasuryPaymentConsumer confirms an order the instant treasury publishes treasury.payment.succeeded
// (shared-events subject on the "treasury" JetStream stream), instead of waiting for the ~5-minute
// HTTP poller. It uses a durable PULL subscription so it is multi-replica and restart safe. The
// poller remains as a durable fallback for any event missed while the consumer is down.
type TreasuryPaymentConsumer struct {
	log              *zap.Logger
	onPaymentSuccess PaymentSuccessFunc
	// onRefund hears where a refund of an order stands (SetRefundHandler).
	onRefund RefundProgressFunc
	// hasFeature gates treasury→ordering payment sync by subscription entitlement. Nil → fail open.
	hasFeature func(ctx context.Context, tenantID, feature string) bool
}

// NewTreasuryPaymentConsumer constructs the consumer. onPaymentSuccess is the same idempotent
// handler the poller uses (UpdatePaymentStatus -> paid -> publish payment_confirmed).
func NewTreasuryPaymentConsumer(log *zap.Logger, onPaymentSuccess PaymentSuccessFunc) *TreasuryPaymentConsumer {
	return &TreasuryPaymentConsumer{
		log:              log.Named("consumers.treasury_payment"),
		onPaymentSuccess: onPaymentSuccess,
	}
}

// RefundProgressFunc applies treasury's news about one refund to the order it belongs to.
type RefundProgressFunc func(ctx context.Context, tenantID, orderID uuid.UUID, news treasury.RefundNews) error

// SetRefundHandler makes the consumer also follow treasury.refund.completed. Set before Start.
func (c *TreasuryPaymentConsumer) SetRefundHandler(fn RefundProgressFunc) { c.onRefund = fn }

// SetFeatureGate wires the subscription entitlement check used to gate payment sync.
func (c *TreasuryPaymentConsumer) SetFeatureGate(fn func(ctx context.Context, tenantID, feature string) bool) {
	c.hasFeature = fn
}

// Start ensures the treasury stream exists then pulls treasury.payment.succeeded in a loop until ctx
// is done.
func (c *TreasuryPaymentConsumer) Start(ctx context.Context, js nats.JetStreamContext) error {
	// Ensure the stream that retains treasury events exists (idempotent; treasury ensures it too).
	if _, err := js.StreamInfo("treasury"); err != nil {
		if _, aerr := js.AddStream(&nats.StreamConfig{
			Name:      "treasury",
			Subjects:  []string{"treasury.>"},
			Retention: nats.LimitsPolicy,
			MaxAge:    72 * time.Hour,
			Storage:   nats.FileStorage,
		}); aerr != nil && aerr != nats.ErrStreamNameAlreadyInUse {
			return fmt.Errorf("treasury payment consumer: ensure stream: %w", aerr)
		}
	}

	if c.onRefund != nil {
		go func() {
			if err := c.consume(ctx, js, "treasury.refund.completed", treasuryRefundDurable, c.handleRefund); err != nil {
				c.log.Error("treasury refund consumer stopped", zap.Error(err))
			}
		}()
	}
	return c.consume(ctx, js, "treasury.payment.succeeded", treasuryPaymentDurable, c.handleMessage)
}

// consume pulls one subject in a loop until ctx is done.
func (c *TreasuryPaymentConsumer) consume(ctx context.Context, js nats.JetStreamContext, subject, durable string, handle func(context.Context, *nats.Msg)) error {
	sub, err := js.PullSubscribe(
		subject,
		durable,
		nats.AckExplicit(),
		nats.AckWait(treasuryPaymentAckWait),
		nats.MaxDeliver(treasuryPaymentMaxDeliver),
		nats.BindStream("treasury"),
	)
	if err != nil {
		return fmt.Errorf("treasury consumer: pull subscribe %s: %w", subject, err)
	}
	c.log.Info("treasury consumer started (pull)", zap.String("subject", subject), zap.String("durable", durable))

	for {
		if ctx.Err() != nil {
			_ = sub.Unsubscribe()
			return nil
		}
		msgs, ferr := sub.Fetch(treasuryPaymentFetchBatch, nats.MaxWait(treasuryPaymentFetchWait))
		if ferr != nil {
			// Timeout simply means no messages were ready in this window — keep polling.
			if errors.Is(ferr, nats.ErrTimeout) {
				continue
			}
			if ctx.Err() != nil {
				_ = sub.Unsubscribe()
				return nil
			}
			c.log.Warn("treasury consumer: fetch error", zap.String("subject", subject), zap.Error(ferr))
			continue
		}
		for _, m := range msgs {
			handle(ctx, m)
		}
	}
}

// refundProgress reads an order refund out of a treasury.refund.completed event. ok is false for
// refunds of anything but an order.
func refundProgress(env sharedEventEnvelope) (tenantID, orderID uuid.UUID, news treasury.RefundNews, ok bool) {
	str := func(key string) string {
		s, _ := env.Payload[key].(string)
		return s
	}
	if str("reference_type") != "order" {
		return uuid.Nil, uuid.Nil, news, false
	}
	amount, _ := strconv.ParseFloat(str("amount"), 64) // treasury sends decimals as text
	news = treasury.RefundNews{TransactionID: str("transaction_id"), Status: str("status"), Amount: amount,
		Currency: str("currency"), Reason: str("reason")}
	tenantID, tErr := uuid.Parse(env.TenantID)
	orderID, oErr := uuid.Parse(str("entity_id"))
	return tenantID, orderID, news, tErr == nil && oErr == nil && news.TransactionID != "" && news.Status != ""
}

func (c *TreasuryPaymentConsumer) handleRefund(ctx context.Context, msg *nats.Msg) {
	var env sharedEventEnvelope
	if err := json.Unmarshal(msg.Data, &env); err != nil {
		c.log.Warn("treasury refund: unmarshal failed", zap.Error(err))
		_ = msg.Ack() // malformed, a redelivery cannot help
		return
	}
	tenantID, orderID, news, ok := refundProgress(env)
	if ok {
		if err := c.onRefund(ctx, tenantID, orderID, news); err != nil {
			c.log.Error("treasury refund: not recorded on the order (will retry)",
				zap.String("order_id", orderID.String()), zap.Error(err))
			_ = msg.NakWithDelay(treasuryPaymentAckWait)
			return
		}
	}
	_ = msg.Ack()
}

// sharedEventEnvelope matches the JSON of github.com/Bengo-Hub/shared-events Event (the format
// treasury publishes): a flat envelope with tenant_id and a payload map.
type sharedEventEnvelope struct {
	EventType string `json:"event_type"`
	TenantID  string `json:"tenant_id"`
	// AggregateID is the payment intent id (treasury publishes payment events on the intent).
	AggregateID string                 `json:"aggregate_id"`
	Payload     map[string]interface{} `json:"payload"`
}

// paidIntentID is the intent that succeeded: the envelope's aggregate id, else a payload field.
// uuid.Nil when none parses.
func paidIntentID(env sharedEventEnvelope) uuid.UUID {
	for _, v := range []interface{}{env.AggregateID, env.Payload["intent_id"], env.Payload["payment_intent_id"]} {
		if s, ok := v.(string); ok {
			if id, err := uuid.Parse(s); err == nil && id != uuid.Nil {
				return id
			}
		}
	}
	return uuid.Nil
}

func (c *TreasuryPaymentConsumer) handleMessage(ctx context.Context, msg *nats.Msg) {
	var env sharedEventEnvelope
	if err := json.Unmarshal(msg.Data, &env); err != nil {
		c.log.Warn("treasury payment: unmarshal failed", zap.Error(err))
		_ = msg.Ack() // malformed — don't redeliver
		return
	}

	// Only order payments concern ordering; ignore subscription/invoice/etc. references.
	refType, _ := env.Payload["reference_type"].(string)
	status, _ := env.Payload["status"].(string)
	refID, _ := env.Payload["reference_id"].(string)
	if refType != "order" || status != "succeeded" {
		_ = msg.Ack()
		return
	}

	// The order UUID now travels in entity_id — reference_id is a prefixed ORD-{slug}-{hex} string.
	// Fall back to reference_id for legacy intents created before the reference redesign.
	orderRef, _ := env.Payload["entity_id"].(string)
	if orderRef == "" {
		orderRef = refID
	}

	tenantID, terr := uuid.Parse(env.TenantID)
	orderID, oerr := uuid.Parse(orderRef)
	if terr != nil || oerr != nil {
		c.log.Warn("treasury payment: bad tenant/order id",
			zap.String("tenant_id", env.TenantID), zap.String("order_ref", orderRef))
		_ = msg.Ack()
		return
	}

	// Gate treasury→ordering payment sync by entitlement. basic_treasury_access is auto-injected
	// into every ordering plan, so this only blocks tenants with no ordering/treasury entitlement.
	// Fails open on lookup failure so a real payment is never stranded by subscriptions-api downtime.
	if c.hasFeature != nil && !c.hasFeature(ctx, tenantID.String(), "basic_treasury_access") {
		c.log.Debug("treasury payment: tenant lacks basic_treasury_access — skipping order sync",
			zap.String("tenant_id", tenantID.String()))
		_ = msg.Ack()
		return
	}

	if c.onPaymentSuccess != nil {
		// UpdatePaymentStatus is idempotent: re-confirming an already-paid order is a no-op and does
		// not re-publish payment_confirmed, so duplicate delivery / overlap with the poller is safe.
		if err := c.onPaymentSuccess(ctx, tenantID, orderID, paidIntentID(env)); err != nil {
			c.log.Error("treasury payment: confirm order failed (will retry)",
				zap.String("order_id", orderID.String()), zap.Error(err))
			// With a pause: confirming asks treasury for the amount, and eight tries in one second
			// would all meet the same outage.
			_ = msg.NakWithDelay(treasuryPaymentAckWait)
			return
		}
	}
	c.log.Info("treasury.payment.succeeded handled",
		zap.String("order_id", orderID.String()), zap.String("tenant_id", tenantID.String()))
	_ = msg.Ack()
}
