package events

import (
	"context"
	"fmt"
	"strings"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

// Publisher publishes events using the fleet-uniform shared-events transactional outbox.
// When repo is wired, events are written to the outbox_events table and the background
// outbox poller publishes them to JetStream (durable + retried) — the same path pos /
// treasury / inventory / projects use. When repo is nil (outbox disabled), it falls back to
// publishing directly to JetStream. Either way the wire envelope and subjects are identical.
type Publisher struct {
	js     nats.JetStreamContext
	repo   eventslib.OutboxRepository
	logger *zap.Logger
}

// NewPublisher creates an event publisher. Pass a non-nil repo to use the transactional
// outbox; pass nil to publish directly to JetStream (fallback).
func NewPublisher(js nats.JetStreamContext, repo eventslib.OutboxRepository, logger *zap.Logger) *Publisher {
	return &Publisher{
		js:     js,
		repo:   repo,
		logger: logger.Named("events.publisher"),
	}
}

// publishViaOutbox writes the event to the shared-events outbox in its own transaction; the
// background poller drains outbox_events to JetStream. Subject is derived from the event
// ({aggregate_type}.{event_type}) by the poller, identical to a direct publish.
func (p *Publisher) publishViaOutbox(ctx context.Context, event *Event) error {
	tx, err := p.repo.BeginTx(ctx)
	if err != nil {
		return fmt.Errorf("outbox begin tx: %w", err)
	}
	if err := eventslib.CreateOutboxRecordInTx(ctx, tx, p.repo, event); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("write outbox: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("outbox commit: %w", err)
	}
	p.logger.Debug("event written to outbox",
		zap.String("event_type", event.EventType),
		zap.String("event_id", event.ID.String()))
	return nil
}

// Event is the canonical shared-events envelope. Ordering previously published a bespoke
// CloudEvents shape (type/data/tenantId); it now emits the fleet-uniform shared-events
// envelope (event_type/payload/aggregate_type/tenant_id) so every consumer decodes it with
// sharedevents.FromJSON, consistent with pos/treasury/inventory/auth.
type Event = eventslib.Event

// splitSubject splits a canonical NATS subject "{aggregate_type}.{event_type}" into its
// aggregate and event-type parts (e.g. "ordering.order.created" -> "ordering","order.created"),
// per the shared-events convention.
func splitSubject(full string) (aggregate, eventType string) {
	if idx := strings.Index(full, "."); idx >= 0 {
		return full[:idx], full[idx+1:]
	}
	return full, full
}

// NewEvent builds a shared-events envelope. fullType is the canonical subject
// ({aggregate_type}.{event_type}); it is decomposed per the shared-events subject convention.
// aggregateID is the event's NATURAL aggregate id (order id / payment-intent id / entity id)
// — never a random UUID, so every event for the same aggregate correlates.
func NewEvent(fullType string, aggregateID, tenantID uuid.UUID, data map[string]interface{}) *Event {
	aggregate, eventType := splitSubject(fullType)
	evt := eventslib.NewEvent(eventType, aggregate, aggregateID, tenantID, data)
	evt.Metadata["source"] = "ordering-service"
	evt.Metadata["correlation_id"] = uuid.New().String()
	return evt
}

// NewEventWithSlug creates a new event including tenant_slug.
func NewEventWithSlug(fullType string, aggregateID, tenantID uuid.UUID, tenantSlug string, data map[string]interface{}) *Event {
	e := NewEvent(fullType, aggregateID, tenantID, data)
	e.WithTenantSlug(tenantSlug)
	return e
}

// Publish publishes an event. Prefers the transactional outbox (durable, retried); falls
// back to a direct JetStream publish when no outbox repo is wired. The subject argument is
// retained for the direct path and call-site clarity; the outbox derives it from the event.
func (p *Publisher) Publish(ctx context.Context, subject string, event *Event) error {
	stampCRMContact(ctx, event)
	if p.repo != nil {
		return p.publishViaOutbox(ctx, event)
	}
	if p.js == nil {
		p.logger.Warn("JetStream not available, skipping event publish",
			zap.String("subject", subject),
			zap.String("event_type", event.EventType))
		return nil
	}

	data, err := event.ToJSON()
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}

	// Build message with headers for traceability; event-id drives consumer idempotency.
	headers := make(nats.Header)
	headers.Set("event-id", event.ID.String())
	headers.Set("event-type", event.EventType)
	if event.TenantID != uuid.Nil {
		headers.Set("tenant-id", event.TenantID.String())
	}

	msg := nats.NewMsg(subject)
	msg.Data = data
	msg.Header = headers

	if _, err := p.js.PublishMsg(msg); err != nil {
		p.logger.Error("failed to publish event to JetStream",
			zap.Error(err),
			zap.String("subject", subject),
			zap.String("event_id", event.ID.String()))
		return fmt.Errorf("publish event: %w", err)
	}

	p.logger.Debug("event published to JetStream",
		zap.String("subject", subject),
		zap.String("event_type", event.EventType),
		zap.String("event_id", event.ID.String()))

	return nil
}

// --- Order Events ---

// OrderCreatedData represents data for order.created event.
type OrderCreatedData struct {
	OrderID       uuid.UUID `json:"order_id"`
	OrderNumber   string    `json:"order_number"`
	CustomerID    uuid.UUID `json:"customer_id"`
	CustomerEmail string    `json:"customer_email,omitempty"`
	CustomerName  string    `json:"customer_name,omitempty"`
	CustomerPhone string    `json:"customer_phone,omitempty"`
	OutletID      uuid.UUID `json:"outlet_id"`
	TotalAmount   float64   `json:"total_amount"`
	Currency      string    `json:"currency"`
	ItemCount     int       `json:"item_count"`
	// PODCode is the 6-digit proof-of-delivery confirmation code; empty for non-delivery orders.
	PODCode string `json:"pod_code"`
	// CollectionCode is the 6-digit code a pickup customer shows at the counter; empty otherwise.
	CollectionCode string `json:"collection_code,omitempty"`
	// Delivery is what the order confirmation tells the customer about the delivery: where, what
	// it costs and how that was worked out. Nil for pickup and dine-in orders.
	Delivery *DeliveryNotice `json:"delivery,omitempty"`
}

// DeliveryNotice is the delivery part of the order confirmation. A distance-priced delivery
// (outside the named areas) carries NeedsConfirmation so the email asks the customer to check
// the area, distance and fee.
type DeliveryNotice struct {
	Address           string  `json:"address,omitempty"`
	Fee               float64 `json:"fee"`
	Free              bool    `json:"free"`
	Area              string  `json:"area,omitempty"`
	Method            string  `json:"method,omitempty"` // zone | per_km
	DistanceKm        float64 `json:"distance_km,omitempty"`
	DistanceType      string  `json:"distance_type,omitempty"`
	EtaMinutes        int     `json:"eta_minutes,omitempty"`
	NeedsConfirmation bool    `json:"needs_confirmation,omitempty"`
}

// PublishOrderCreated publishes an order.created event.
func (p *Publisher) PublishOrderCreated(ctx context.Context, tenantID uuid.UUID, data OrderCreatedData) error {
	payload := map[string]interface{}{
		"order_id":        data.OrderID.String(),
		"order_number":    data.OrderNumber,
		"customer_id":     data.CustomerID.String(),
		"customer_email":  data.CustomerEmail,
		"customer_name":   data.CustomerName,
		"customer_phone":  data.CustomerPhone,
		"outlet_id":       data.OutletID.String(),
		"total_amount":    data.TotalAmount,
		"currency":        data.Currency,
		"item_count":      data.ItemCount,
		"pod_code":        data.PODCode,
		"collection_code": data.CollectionCode,
		"notification": map[string]interface{}{
			"target":          "customer",
			"recipient_email": data.CustomerEmail,
			"recipient_phone": data.CustomerPhone,
		},
	}
	if d := data.Delivery; d != nil {
		// Flat keys, like the rest of the payload, so the notification templates read them directly.
		payload["delivery_address"] = d.Address
		payload["delivery_fee"] = d.Fee
		payload["delivery_free"] = d.Free
		payload["delivery_area"] = d.Area
		payload["delivery_method"] = d.Method
		payload["delivery_distance_km"] = d.DistanceKm
		payload["delivery_distance_type"] = d.DistanceType
		payload["delivery_eta_minutes"] = d.EtaMinutes
		payload["delivery_needs_confirmation"] = d.NeedsConfirmation
	}
	event := NewEvent("ordering.order.created", data.OrderID, tenantID, payload)

	return p.Publish(ctx, "ordering.order.created", event)
}

// OrderStatusChangedData represents data for order.status.changed event.
type OrderStatusChangedData struct {
	OrderID        uuid.UUID `json:"order_id"`
	OrderNumber    string    `json:"order_number"`
	CustomerID     uuid.UUID `json:"customer_id"`
	CustomerEmail  string    `json:"customer_email,omitempty"`
	CustomerName   string    `json:"customer_name,omitempty"`
	CustomerPhone  string    `json:"customer_phone,omitempty"`
	PreviousStatus string    `json:"previous_status"`
	NewStatus      string    `json:"new_status"`
	ChangedAt      time.Time `json:"changed_at"`
}

// PublishOrderStatusChanged publishes an order.status.changed event.
func (p *Publisher) PublishOrderStatusChanged(ctx context.Context, tenantID uuid.UUID, data OrderStatusChangedData) error {
	event := NewEvent("ordering.order.status.changed", data.OrderID, tenantID, map[string]interface{}{
		"order_id":        data.OrderID.String(),
		"order_number":    data.OrderNumber,
		"customer_id":     data.CustomerID.String(),
		"customer_email":  data.CustomerEmail,
		"customer_name":   data.CustomerName,
		"customer_phone":  data.CustomerPhone,
		"previous_status": data.PreviousStatus,
		"new_status":      data.NewStatus,
		"changed_at":      data.ChangedAt.Format(time.RFC3339),
		"notification": map[string]interface{}{
			"target":          "customer",
			"recipient_email": data.CustomerEmail,
			"recipient_phone": data.CustomerPhone,
		},
	})

	return p.Publish(ctx, "ordering.order.status.changed", event)
}

// OrderReadyData represents data for order.ready event.
type OrderReadyData struct {
	// Delivery area and trip distance from the checkout quote, so logistics tags the task
	// without re-resolving the pin.
	DeliveryZoneID   string  `json:"delivery_zone_id,omitempty"`
	DeliveryZoneName string  `json:"delivery_zone_name,omitempty"`
	DistanceKm       float64 `json:"distance_km,omitempty"`

	OrderID         uuid.UUID                `json:"order_id"`
	OrderNumber     string                   `json:"order_number"`
	OutletID        uuid.UUID                `json:"outlet_id"`
	CustomerID      uuid.UUID                `json:"customer_id"`
	DeliveryAddress map[string]interface{}   `json:"delivery_address,omitempty"`
	OutletLocation  map[string]interface{}   `json:"outlet_location,omitempty"`
	Items           []map[string]interface{} `json:"items,omitempty"`
	PaymentMethod   string                   `json:"payment_method,omitempty"`
	CashOnDelivery  float64                  `json:"cash_on_delivery,omitempty"`
	DeliveryFee     float64                  `json:"delivery_fee,omitempty"`
	GrandTotal      float64                  `json:"grand_total,omitempty"`
	CustomerName    string                   `json:"customer_name,omitempty"`
	CustomerEmail   string                   `json:"customer_email,omitempty"`
	CustomerPhone   string                   `json:"customer_phone,omitempty"`
	Instructions    string                   `json:"instructions,omitempty"`
	FulfillmentType string                   `json:"fulfillment_type,omitempty"`
	// PODCode is the customer's proof-of-delivery code. logistics-api keeps it server-side to
	// verify the code the rider enters at the door; it is never shown to the rider.
	PODCode string `json:"pod_code,omitempty"`
	// TenantSlug rides in the envelope + payload so event-driven consumers (fulfilment →
	// logistics dispatch) never have to guess the slug from the tenant UUID.
	TenantSlug string `json:"tenant_slug,omitempty"`
}

// PublishOrderReady publishes an order.ready event.
func (p *Publisher) PublishOrderReady(ctx context.Context, tenantID uuid.UUID, data OrderReadyData) error {
	eventData := map[string]interface{}{
		"order_id":         data.OrderID.String(),
		"order_number":     data.OrderNumber,
		"outlet_id":        data.OutletID.String(),
		"customer_id":      data.CustomerID.String(),
		"delivery_address": data.DeliveryAddress,
		"outlet_location":  data.OutletLocation,
		"items":            data.Items,
		"notification": map[string]interface{}{
			"target": "customer",
		},
	}

	if data.PaymentMethod != "" {
		eventData["payment_method"] = data.PaymentMethod
	}
	if data.PODCode != "" {
		eventData["pod_code"] = data.PODCode
	}
	if data.CashOnDelivery > 0 {
		eventData["cash_on_delivery"] = data.CashOnDelivery
	}
	if data.DeliveryFee > 0 {
		eventData["delivery_fee"] = data.DeliveryFee
	}
	if data.GrandTotal > 0 {
		eventData["grand_total"] = data.GrandTotal
	}
	if data.CustomerName != "" {
		eventData["customer_name"] = data.CustomerName
	}
	if data.CustomerEmail != "" {
		eventData["customer_email"] = data.CustomerEmail
		eventData["notification"] = map[string]interface{}{
			"target":          "customer",
			"recipient_email": data.CustomerEmail,
			"recipient_phone": data.CustomerPhone,
		}
	}
	if data.CustomerPhone != "" {
		eventData["customer_phone"] = data.CustomerPhone
	}
	if data.Instructions != "" {
		eventData["instructions"] = data.Instructions
	}
	if data.FulfillmentType != "" {
		eventData["fulfillment_type"] = data.FulfillmentType
	}
	if data.DeliveryZoneID != "" {
		eventData["delivery_zone_id"] = data.DeliveryZoneID
		eventData["delivery_zone_name"] = data.DeliveryZoneName
	}
	if data.DistanceKm > 0 {
		eventData["distance_km"] = data.DistanceKm
	}

	// Carry the tenant slug (envelope + payload) — the fulfilment consumer needs it for
	// logistics task creation, and event contexts can't resolve it from the request.
	if data.TenantSlug != "" {
		eventData["tenant_slug"] = data.TenantSlug
	}
	event := NewEventWithSlug("ordering.order.ready", data.OrderID, tenantID, data.TenantSlug, eventData)
	return p.Publish(ctx, "ordering.order.ready", event)
}

// OrderConfirmedData represents data for the ordering.order.confirmed event.
// Emitted once an order is confirmed after successful payment, for pickup/delivery
// fulfilment only (scheduled / ticket-only orders are skipped). Carries the line items
// (sku/name/quantity/unit_price) so downstream services (pos-api KDS handoff, etc.) can react.
type OrderConfirmedData struct {
	OrderID         uuid.UUID                `json:"order_id"`
	OrderNumber     string                   `json:"order_number"`
	OutletID        uuid.UUID                `json:"outlet_id"`
	FulfillmentType string                   `json:"fulfillment_type"`
	CustomerName    string                   `json:"customer_name,omitempty"`
	CustomerEmail   string                   `json:"customer_email,omitempty"`
	CustomerPhone   string                   `json:"customer_phone,omitempty"`
	Items           []map[string]interface{} `json:"items"`
	// Payment + fulfilment context the outlet needs to hand the order over correctly: whether
	// it was prepaid online or is cash on collection/delivery (and how much to collect), the
	// delivery destination, the customer's notes and, for scheduled orders, the promised time.
	PaymentMethod   string     `json:"payment_method,omitempty"`
	PaymentStatus   string     `json:"payment_status,omitempty"`
	GrandTotal      float64    `json:"grand_total"`
	DeliveryFee     float64    `json:"delivery_fee"`
	DiscountTotal   float64    `json:"discount_total"`
	Currency        string     `json:"currency,omitempty"`
	Instructions    string     `json:"instructions,omitempty"`
	DeliveryAddress string     `json:"delivery_address,omitempty"`
	ScheduledFor    *time.Time `json:"scheduled_for,omitempty"`
	TenantSlug      string     `json:"tenant_slug,omitempty"`
	// PaymentChannel is "mpesa_manual" when the customer paid the business Till/Paybill and keyed
	// in MpesaCode; the outlet verifies that code before handing the order over.
	PaymentChannel string `json:"payment_channel,omitempty"`
	MpesaCode      string `json:"mpesa_code,omitempty"`
	// CollectionCode is the pickup customer's counter code. The POS keeps it hidden and checks
	// what the customer shows against it at handover.
	CollectionCode string `json:"collection_code,omitempty"`
}

// PublishOrderConfirmed publishes an ordering.order.confirmed event (shared-events
// envelope, consistent with ordering.order.created).
func (p *Publisher) PublishOrderConfirmed(ctx context.Context, tenantID uuid.UUID, data OrderConfirmedData) error {
	return p.publishOrderHandoff(ctx, tenantID, "ordering.order.confirmed", data)
}

// PublishOrderAwaitingAcceptance publishes ordering.order.awaiting_acceptance: the order is placed
// (and paid, or pay-later) and waits for the outlet to accept it. Same payload as confirmed; the
// POS creates its record on hold (no kitchen tickets yet) with Accept / Reject.
func (p *Publisher) PublishOrderAwaitingAcceptance(ctx context.Context, tenantID uuid.UUID, data OrderConfirmedData) error {
	return p.publishOrderHandoff(ctx, tenantID, "ordering.order.awaiting_acceptance", data)
}

func (p *Publisher) publishOrderHandoff(ctx context.Context, tenantID uuid.UUID, subject string, data OrderConfirmedData) error {
	payload := map[string]interface{}{
		"order_id":         data.OrderID.String(),
		"order_number":     data.OrderNumber,
		"tenant_id":        tenantID.String(),
		"outlet_id":        data.OutletID.String(),
		"fulfillment_type": data.FulfillmentType,
		"customer_name":    data.CustomerName,
		"customer_email":   data.CustomerEmail,
		"customer_phone":   data.CustomerPhone,
		"items":            data.Items,
		"payment_method":   data.PaymentMethod,
		"payment_status":   data.PaymentStatus,
		"grand_total":      data.GrandTotal,
		"delivery_fee":     data.DeliveryFee,
		"discount_total":   data.DiscountTotal,
		"currency":         data.Currency,
		"instructions":     data.Instructions,
		"delivery_address": data.DeliveryAddress,
		"tenant_slug":      data.TenantSlug,
		"payment_channel":  data.PaymentChannel,
		"mpesa_code":       data.MpesaCode,
		"collection_code":  data.CollectionCode,
	}
	if data.ScheduledFor != nil {
		payload["scheduled_for"] = data.ScheduledFor.UTC().Format(time.RFC3339)
	}
	event := NewEvent(subject, data.OrderID, tenantID, payload)

	return p.Publish(ctx, subject, event)
}

// OrderCancelledData represents data for order.cancelled event.
type OrderCancelledData struct {
	OrderID       uuid.UUID `json:"order_id"`
	OrderNumber   string    `json:"order_number"`
	CustomerID    uuid.UUID `json:"customer_id"`
	CustomerEmail string    `json:"customer_email,omitempty"`
	CustomerName  string    `json:"customer_name,omitempty"`
	CustomerPhone string    `json:"customer_phone,omitempty"`
	Reason        string    `json:"reason"`
	CancelledBy   string    `json:"cancelled_by"`
	CancelledAt   time.Time `json:"cancelled_at"`
}

// PublishOrderCancelled publishes an order.cancelled event.
func (p *Publisher) PublishOrderCancelled(ctx context.Context, tenantID uuid.UUID, data OrderCancelledData) error {
	event := NewEvent("ordering.order.cancelled", data.OrderID, tenantID, map[string]interface{}{
		"order_id":       data.OrderID.String(),
		"order_number":   data.OrderNumber,
		"customer_id":    data.CustomerID.String(),
		"customer_email": data.CustomerEmail,
		"customer_name":  data.CustomerName,
		"customer_phone": data.CustomerPhone,
		"reason":         data.Reason,
		"cancelled_by":   data.CancelledBy,
		"cancelled_at":   data.CancelledAt.Format(time.RFC3339),
		"notification": map[string]interface{}{
			"target":          "customer",
			"recipient_email": data.CustomerEmail,
			"recipient_phone": data.CustomerPhone,
		},
	})

	return p.Publish(ctx, "ordering.order.cancelled", event)
}

// OrderCompletedData represents data for order.completed event.
type OrderCompletedData struct {
	OrderID       uuid.UUID `json:"order_id"`
	OrderNumber   string    `json:"order_number"`
	CustomerID    uuid.UUID `json:"customer_id"`
	CustomerEmail string    `json:"customer_email,omitempty"`
	CustomerName  string    `json:"customer_name,omitempty"`
	CustomerPhone string    `json:"customer_phone,omitempty"`
	TotalAmount   float64   `json:"total_amount"`
	Currency      string    `json:"currency"`
	CompletedAt   time.Time `json:"completed_at"`
	// GoogleReviewURL is the tenant's "Review us on Google" link, "" when not set.
	GoogleReviewURL string `json:"google_review_url,omitempty"`
}

// PublishOrderCompleted publishes an order.completed event.
func (p *Publisher) PublishOrderCompleted(ctx context.Context, tenantID uuid.UUID, data OrderCompletedData) error {
	event := NewEvent("ordering.order.completed", data.OrderID, tenantID, map[string]interface{}{
		"order_id":          data.OrderID.String(),
		"order_number":      data.OrderNumber,
		"customer_id":       data.CustomerID.String(),
		"customer_email":    data.CustomerEmail,
		"customer_name":     data.CustomerName,
		"customer_phone":    data.CustomerPhone,
		"total_amount":      data.TotalAmount,
		"currency":          data.Currency,
		"completed_at":      data.CompletedAt.Format(time.RFC3339),
		"google_review_url": data.GoogleReviewURL,
		"notification": map[string]interface{}{
			"target":          "customer",
			"recipient_email": data.CustomerEmail,
			"recipient_phone": data.CustomerPhone,
		},
	})

	return p.Publish(ctx, "ordering.order.completed", event)
}

// OrderDeliveredData represents data for the ordering.order.delivered event.
// Delivery orders terminate at "delivered" (never "completed"), so this event
// carries full customer contact info for the review/rating notification email.
type OrderDeliveredData struct {
	OrderID       uuid.UUID `json:"order_id"`
	OrderNumber   string    `json:"order_number"`
	CustomerID    uuid.UUID `json:"customer_id"`
	CustomerEmail string    `json:"customer_email,omitempty"`
	CustomerName  string    `json:"customer_name,omitempty"`
	CustomerPhone string    `json:"customer_phone,omitempty"`
	TotalAmount   float64   `json:"total_amount"`
	Currency      string    `json:"currency"`
	DeliveredAt   time.Time `json:"delivered_at"`
	// GoogleReviewURL is the tenant's "Review us on Google" link, "" when not set.
	GoogleReviewURL string `json:"google_review_url,omitempty"`
}

// PublishOrderDelivered publishes an ordering.order.delivered event.
func (p *Publisher) PublishOrderDelivered(ctx context.Context, tenantID uuid.UUID, data OrderDeliveredData) error {
	event := NewEvent("ordering.order.delivered", data.OrderID, tenantID, map[string]interface{}{
		"order_id":          data.OrderID.String(),
		"order_number":      data.OrderNumber,
		"customer_id":       data.CustomerID.String(),
		"customer_email":    data.CustomerEmail,
		"customer_name":     data.CustomerName,
		"customer_phone":    data.CustomerPhone,
		"total_amount":      data.TotalAmount,
		"currency":          data.Currency,
		"delivered_at":      data.DeliveredAt.Format(time.RFC3339),
		"google_review_url": data.GoogleReviewURL,
		"notification": map[string]interface{}{
			"target":          "customer",
			"recipient_email": data.CustomerEmail,
			"recipient_phone": data.CustomerPhone,
		},
	})

	return p.Publish(ctx, "ordering.order.delivered", event)
}

// OrderPaymentConfirmedLine is a single paid line item (for downstream ticket issuance etc.).
type OrderPaymentConfirmedLine struct {
	SKU       string                 `json:"sku"`
	Name      string                 `json:"name"`
	Quantity  int                    `json:"quantity"`
	UnitPrice float64                `json:"unit_price"`
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
}

// OrderPaymentConfirmedData represents data for the order.payment_confirmed event.
type OrderPaymentConfirmedData struct {
	OrderID       uuid.UUID                   `json:"order_id"`
	OrderNumber   string                      `json:"order_number"`
	CustomerID    string                      `json:"customer_id,omitempty"`
	CustomerEmail string                      `json:"customer_email,omitempty"`
	CustomerName  string                      `json:"customer_name,omitempty"`
	Currency      string                      `json:"currency"`
	Lines         []OrderPaymentConfirmedLine `json:"lines"`
}

// PublishOrderPaymentConfirmed publishes order.payment_confirmed with the paid line items (incl. per-line
// metadata) so downstream services (e.g. inventory ticket issuance) can react.
func (p *Publisher) PublishOrderPaymentConfirmed(ctx context.Context, tenantID uuid.UUID, data OrderPaymentConfirmedData) error {
	lines := make([]map[string]interface{}, 0, len(data.Lines))
	for _, l := range data.Lines {
		lines = append(lines, map[string]interface{}{
			"sku":        l.SKU,
			"name":       l.Name,
			"quantity":   l.Quantity,
			"unit_price": l.UnitPrice,
			"metadata":   l.Metadata,
		})
	}
	event := NewEvent("ordering.order.payment_confirmed", data.OrderID, tenantID, map[string]interface{}{
		"order_id":       data.OrderID.String(),
		"order_number":   data.OrderNumber,
		"customer_id":    data.CustomerID,
		"customer_email": data.CustomerEmail,
		"customer_name":  data.CustomerName,
		"currency":       data.Currency,
		"lines":          lines,
	})
	return p.Publish(ctx, "ordering.order.payment_confirmed", event)
}

// OrderRefundedData represents data for order.refunded event.
type OrderRefundedData struct {
	OrderID       uuid.UUID `json:"order_id"`
	OrderNumber   string    `json:"order_number"`
	CustomerID    uuid.UUID `json:"customer_id"`
	CustomerEmail string    `json:"customer_email,omitempty"`
	CustomerName  string    `json:"customer_name,omitempty"`
	CustomerPhone string    `json:"customer_phone,omitempty"`
	TotalAmount   float64   `json:"total_amount"`
	Currency      string    `json:"currency"`
	Reason        string    `json:"reason"`
	RefundedAt    time.Time `json:"refunded_at"`
}

// PublishOrderRefunded publishes an order.refunded event.
func (p *Publisher) PublishOrderRefunded(ctx context.Context, tenantID uuid.UUID, data OrderRefundedData) error {
	event := NewEvent("ordering.order.refunded", data.OrderID, tenantID, map[string]interface{}{
		"order_id":       data.OrderID.String(),
		"order_number":   data.OrderNumber,
		"customer_id":    data.CustomerID.String(),
		"customer_email": data.CustomerEmail,
		"customer_name":  data.CustomerName,
		"customer_phone": data.CustomerPhone,
		"total_amount":   data.TotalAmount,
		"currency":       data.Currency,
		"reason":         data.Reason,
		"refunded_at":    data.RefundedAt.Format(time.RFC3339),
		"notification": map[string]interface{}{
			"target":          "customer",
			"recipient_email": data.CustomerEmail,
			"recipient_phone": data.CustomerPhone,
		},
	})

	return p.Publish(ctx, "ordering.order.refunded", event)
}

// PublishOrderItemsChanged publishes ordering.order.items_changed: the outlet changed a placed
// order's items, or the balance of such a change was paid. The payload is built once by the
// ordering module, because the outlet's own request gets the same payload as its answer.
func (p *Publisher) PublishOrderItemsChanged(ctx context.Context, tenantID, orderID uuid.UUID, payload map[string]interface{}) error {
	return p.Publish(ctx, "ordering.order.items_changed", NewEvent("ordering.order.items_changed", orderID, tenantID, payload))
}

// PublishOrderRefundPaid publishes ordering.order.refund_paid: the money of one refund went out.
func (p *Publisher) PublishOrderRefundPaid(ctx context.Context, tenantID, orderID uuid.UUID, payload map[string]interface{}) error {
	return p.Publish(ctx, "ordering.order.refund_paid", NewEvent("ordering.order.refund_paid", orderID, tenantID, payload))
}

// --- Payment Events ---

// PaymentInitiatedData represents data for payment.initiated event.
type PaymentInitiatedData struct {
	PaymentIntentID uuid.UUID `json:"payment_intent_id"`
	OrderID         uuid.UUID `json:"order_id"`
	Amount          float64   `json:"amount"`
	Currency        string    `json:"currency"`
	Provider        string    `json:"provider"`
}

// PublishPaymentInitiated publishes a payment.initiated event. Aggregate is "ordering"
// (subject ordering.payment.initiated): the legacy "cafe" aggregate had zero consumers
// and fragmented the service's subject space.
func (p *Publisher) PublishPaymentInitiated(ctx context.Context, tenantID uuid.UUID, data PaymentInitiatedData) error {
	event := NewEvent("ordering.payment.initiated", data.PaymentIntentID, tenantID, map[string]interface{}{
		"payment_intent_id": data.PaymentIntentID.String(),
		"order_id":          data.OrderID.String(),
		"amount":            data.Amount,
		"currency":          data.Currency,
		"provider":          data.Provider,
	})

	return p.Publish(ctx, "ordering.payment.initiated", event)
}

// PaymentCompletedData represents data for payment.completed event.
type PaymentCompletedData struct {
	PaymentID         uuid.UUID `json:"payment_id"`
	OrderID           uuid.UUID `json:"order_id"`
	Amount            float64   `json:"amount"`
	Currency          string    `json:"currency"`
	ProviderReference string    `json:"provider_reference"`
}

// PublishPaymentCompleted publishes a payment.completed event.
func (p *Publisher) PublishPaymentCompleted(ctx context.Context, tenantID uuid.UUID, data PaymentCompletedData) error {
	event := NewEvent("ordering.payment.completed", data.PaymentID, tenantID, map[string]interface{}{
		"payment_id":         data.PaymentID.String(),
		"order_id":           data.OrderID.String(),
		"amount":             data.Amount,
		"currency":           data.Currency,
		"provider_reference": data.ProviderReference,
	})

	return p.Publish(ctx, "ordering.payment.completed", event)
}

// PaymentFailedData represents data for payment.failed event.
type PaymentFailedData struct {
	PaymentIntentID uuid.UUID `json:"payment_intent_id"`
	OrderID         uuid.UUID `json:"order_id"`
	ErrorCode       string    `json:"error_code"`
	ErrorMessage    string    `json:"error_message"`
}

// PublishPaymentFailed publishes a payment.failed event.
func (p *Publisher) PublishPaymentFailed(ctx context.Context, tenantID uuid.UUID, data PaymentFailedData) error {
	event := NewEvent("ordering.payment.failed", data.PaymentIntentID, tenantID, map[string]interface{}{
		"payment_intent_id": data.PaymentIntentID.String(),
		"order_id":          data.OrderID.String(),
		"error_code":        data.ErrorCode,
		"error_message":     data.ErrorMessage,
	})

	return p.Publish(ctx, "ordering.payment.failed", event)
}

// --- Loyalty Events ---

// LoyaltyPointsAwardedData represents data for loyalty.points_awarded event.
type LoyaltyPointsAwardedData struct {
	UserID      uuid.UUID `json:"user_id"`
	OrderID     uuid.UUID `json:"order_id"`
	Points      int       `json:"points"`
	TotalPoints int       `json:"total_points"`
	Reason      string    `json:"reason"`
}

// PublishLoyaltyPointsAwarded publishes a loyalty.points_awarded event.
func (p *Publisher) PublishLoyaltyPointsAwarded(ctx context.Context, tenantID uuid.UUID, data LoyaltyPointsAwardedData) error {
	event := NewEvent("ordering.loyalty.points_awarded", data.OrderID, tenantID, map[string]interface{}{
		"user_id":      data.UserID.String(),
		"order_id":     data.OrderID.String(),
		"points":       data.Points,
		"total_points": data.TotalPoints,
		"reason":       data.Reason,
	})

	return p.Publish(ctx, "ordering.loyalty.points_awarded", event)
}

// --- Scheduled Order Events ---

// OrderScheduledData represents data for order.scheduled event.
type OrderScheduledData struct {
	OrderID       uuid.UUID `json:"order_id"`
	OrderNumber   string    `json:"order_number"`
	CustomerID    uuid.UUID `json:"customer_id"`
	CustomerEmail string    `json:"customer_email,omitempty"`
	CustomerName  string    `json:"customer_name,omitempty"`
	CustomerPhone string    `json:"customer_phone,omitempty"`
	OutletID      uuid.UUID `json:"outlet_id"`
	ScheduledFor  time.Time `json:"scheduled_for"`
	TotalAmount   float64   `json:"total_amount"`
	Currency      string    `json:"currency"`
}

// PublishOrderScheduled publishes an order.scheduled event (for logistics planning).
func (p *Publisher) PublishOrderScheduled(ctx context.Context, tenantID uuid.UUID, data OrderScheduledData) error {
	event := NewEvent("ordering.order.scheduled", data.OrderID, tenantID, map[string]interface{}{
		"order_id":       data.OrderID.String(),
		"order_number":   data.OrderNumber,
		"customer_id":    data.CustomerID.String(),
		"customer_email": data.CustomerEmail,
		"customer_name":  data.CustomerName,
		"customer_phone": data.CustomerPhone,
		"outlet_id":      data.OutletID.String(),
		"scheduled_for":  data.ScheduledFor.Format(time.RFC3339),
		"total_amount":   data.TotalAmount,
		"currency":       data.Currency,
		"notification": map[string]interface{}{
			"target":          "customer",
			"recipient_email": data.CustomerEmail,
			"recipient_phone": data.CustomerPhone,
		},
	})

	return p.Publish(ctx, "ordering.order.scheduled", event)
}

// --- Catalog Events (for POS sync) ---

// CatalogUpdatedData represents data for catalog.updated event.
type CatalogUpdatedData struct {
	ChangeType string    `json:"change_type"` // item_added, item_updated, item_removed, category_updated
	EntityType string    `json:"entity_type"` // menu_item, category, modifier_group
	EntityID   uuid.UUID `json:"entity_id"`
	EntityName string    `json:"entity_name,omitempty"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// PublishCatalogUpdated publishes a catalog.updated event (for POS sync).
func (p *Publisher) PublishCatalogUpdated(ctx context.Context, tenantID uuid.UUID, data CatalogUpdatedData) error {
	event := NewEvent("ordering.catalog.updated", data.EntityID, tenantID, map[string]interface{}{
		"change_type": data.ChangeType,
		"entity_type": data.EntityType,
		"entity_id":   data.EntityID.String(),
		"entity_name": data.EntityName,
		"updated_at":  data.UpdatedAt.Format(time.RFC3339),
	})

	return p.Publish(ctx, "ordering.catalog.updated", event)
}

// --- Pickup Order Events (for POS handoff) ---

// OrderForPickupData represents data for order.for_pickup event.
type OrderForPickupData struct {
	OrderID       uuid.UUID                `json:"order_id"`
	OrderNumber   string                   `json:"order_number"`
	CustomerID    uuid.UUID                `json:"customer_id"`
	CustomerEmail string                   `json:"customer_email,omitempty"`
	CustomerName  string                   `json:"customer_name"`
	CustomerPhone string                   `json:"customer_phone"`
	OutletID      uuid.UUID                `json:"outlet_id"`
	Items         []map[string]interface{} `json:"items"`
	PickupTime    *time.Time               `json:"pickup_time,omitempty"`
	Notes         string                   `json:"notes,omitempty"`
	// OutletName is where to collect; CollectionCode is what the customer shows at the counter.
	OutletName     string `json:"outlet_name,omitempty"`
	CollectionCode string `json:"collection_code,omitempty"`
}

// OrderOutForDeliveryData represents data for order.out_for_delivery event.
type OrderOutForDeliveryData struct {
	OrderID       uuid.UUID `json:"order_id"`
	OrderNumber   string    `json:"order_number"`
	CustomerID    uuid.UUID `json:"customer_id"`
	CustomerEmail string    `json:"customer_email,omitempty"`
	CustomerName  string    `json:"customer_name"`
	CustomerPhone string    `json:"customer_phone"`
	RiderName     string    `json:"rider_name,omitempty"`
	RiderPhone    string    `json:"rider_phone,omitempty"`
	// PODCode is the customer's delivery code, repeated in the "on its way" message so a customer
	// who ordered by phone number only still has it when the rider arrives.
	PODCode string `json:"pod_code,omitempty"`
}

// PublishOrderOutForDelivery publishes an ordering.order.out_for_delivery event.
func (p *Publisher) PublishOrderOutForDelivery(ctx context.Context, tenantID uuid.UUID, data OrderOutForDeliveryData) error {
	eventData := map[string]interface{}{
		"order_id":       data.OrderID.String(),
		"order_number":   data.OrderNumber,
		"customer_id":    data.CustomerID.String(),
		"customer_email": data.CustomerEmail,
		"customer_name":  data.CustomerName,
		"customer_phone": data.CustomerPhone,
		"rider_name":     data.RiderName,
		"rider_phone":    data.RiderPhone,
		"pod_code":       data.PODCode,
		"notification": map[string]interface{}{
			"target":          "customer",
			"recipient_email": data.CustomerEmail,
			"recipient_name":  data.CustomerName,
			"recipient_phone": data.CustomerPhone,
		},
	}
	event := NewEvent("ordering.order.out_for_delivery", data.OrderID, tenantID, eventData)
	return p.Publish(ctx, "ordering.order.out_for_delivery", event)
}

// PublishOrderForPickup publishes an order.for_pickup event (for POS handoff).
func (p *Publisher) PublishOrderForPickup(ctx context.Context, tenantID uuid.UUID, data OrderForPickupData) error {
	eventData := map[string]interface{}{
		"order_id":       data.OrderID.String(),
		"order_number":   data.OrderNumber,
		"customer_id":    data.CustomerID.String(),
		"customer_email": data.CustomerEmail,
		"customer_name":  data.CustomerName,
		"customer_phone": data.CustomerPhone,
		"outlet_id":      data.OutletID.String(),
		"items":          data.Items,
		"notes":          data.Notes,
		"outlet_name":    data.OutletName,
		// collection_code, not pod_code: messages must never tell a pickup customer to give it to a rider.
		"collection_code": data.CollectionCode,
	}

	if data.PickupTime != nil {
		eventData["pickup_time"] = data.PickupTime.Format(time.RFC3339)
	}

	eventData["notification"] = map[string]interface{}{
		"target":          "customer",
		"recipient_email": data.CustomerEmail,
		"recipient_name":  data.CustomerName,
		"recipient_phone": data.CustomerPhone,
	}

	event := NewEvent("ordering.order.for_pickup", data.OrderID, tenantID, eventData)

	return p.Publish(ctx, "ordering.order.for_pickup", event)
}
