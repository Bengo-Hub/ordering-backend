// Package payments follows the payments of orders at treasury: the payment events and, as a
// fallback, a poll of the orders still waiting for one. Treasury owns intents, payments and refunds;
// the ordering module opens the intents and applies the results.
package payments

import (
	"context"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/modules/ordering"
	"github.com/bengobox/ordering-backend/internal/platform/treasury"
)

// OrderingRepository is the minimal interface PaymentService needs for polling stale orders.
type OrderingRepository interface {
	GetStalePaymentOrders(ctx context.Context, olderThan time.Time, after *ordering.StalePaymentCursor, limit int) ([]ordering.StalePaymentOrder, error)
}

// PaymentSuccessFunc confirms an order whose payment succeeded. intentID is the intent that paid
// (uuid.Nil when unknown).
type PaymentSuccessFunc func(ctx context.Context, tenantID, orderID, intentID uuid.UUID) error

// PaymentService polls treasury for orders still waiting for their online payment.
type PaymentService struct {
	treasuryClient   *treasury.Client
	logger           *zap.Logger
	orderingRepo     OrderingRepository
	onPaymentSuccess PaymentSuccessFunc
	// onAttemptFailed records a failed, cancelled or expired attempt; the order stays open.
	onAttemptFailed func(ctx context.Context, tenantID, orderID, intentID uuid.UUID, reason string) error
	// onPaymentFailed cancels an order whose retry window closed without a payment.
	onPaymentFailed func(ctx context.Context, tenantID, orderID uuid.UUID, errMsg string) error
}

// NewPaymentService creates a new payment service.
func NewPaymentService(orderingRepo OrderingRepository, treasuryClient *treasury.Client, logger *zap.Logger) *PaymentService {
	return &PaymentService{orderingRepo: orderingRepo, treasuryClient: treasuryClient, logger: logger}
}

// SetPaymentSuccessCallback wires the callback invoked when polling finds a succeeded payment.
func (s *PaymentService) SetPaymentSuccessCallback(fn PaymentSuccessFunc) {
	s.onPaymentSuccess = fn
}

// SetAttemptFailedCallback wires the callback that records a failed payment attempt.
func (s *PaymentService) SetAttemptFailedCallback(fn func(ctx context.Context, tenantID, orderID, intentID uuid.UUID, reason string) error) {
	s.onAttemptFailed = fn
}

// SetPaymentFailedCallback wires the callback invoked when an order's retry window closes unpaid.
func (s *PaymentService) SetPaymentFailedCallback(fn func(ctx context.Context, tenantID, orderID uuid.UUID, errMsg string) error) {
	s.onPaymentFailed = fn
}

// StartPaymentPolling polls for orders stuck in payment_status=pending until ctx is done.
// Every 2 minutes it checks orders placed more than 5 minutes ago (see pollPendingPayments).
func (s *PaymentService) StartPaymentPolling(ctx context.Context) {
	s.logger.Info("payment poller: started (2-minute interval)")
	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			s.logger.Info("payment poller: stopping")
			return
		case <-ticker.C:
			s.pollPendingPayments(ctx)
		}
	}
}

func (s *PaymentService) pollPendingPayments(ctx context.Context) {
	// Every replica runs this ticker; one replica per 2-minute window does the sweep so a
	// stale order is not cancelled or confirmed by several pods at once.
	if !sharedcache.ClaimPeriod(ctx, "ordering:payment-poller", 2*time.Minute) {
		return
	}
	s.sweepPendingPayments(ctx, time.Now())
}
