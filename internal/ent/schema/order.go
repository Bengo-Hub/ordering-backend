package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// Order holds the schema definition for the Order entity.
type Order struct {
	ent.Schema
}

// Fields of the Order.
func (Order) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("tenant_id", uuid.UUID{}).
			Comment("Reference to tenant"),
		field.UUID("outlet_id", uuid.UUID{}).
			Comment("Reference to outlet"),
		field.UUID("customer_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("Reference to customer user (nil for guest orders)"),
		field.UUID("crm_contact_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("MarketFlow CRM contact reference — never duplicate contact data here"),
		field.UUID("cart_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("Reference to source cart"),
		field.String("order_number").
			MaxLen(50).
			Comment("Human-readable order number"),
		field.Enum("status").
			Values("pending", "confirmed", "preparing", "ready", "out_for_delivery", "delivered", "completed", "cancelled", "refunded", "payment_timeout").
			Default("pending"),
		field.Enum("payment_status").
			Values("pending", "authorized", "paid", "failed", "refunded", "partially_refunded", "cod_pending", "cod_collected").
			Default("pending"),
		field.Enum("payment_method").
			Values("mpesa", "paystack", "stripe", "cod", "wallet", "loyalty").
			Default("mpesa").
			Comment("Payment method used for this order"),
		field.UUID("payment_intent_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("Reference to treasury-api payment intent; payment details from treasury-api."),
		field.String("currency").
			Default("KES").
			MaxLen(3),
		field.Float("subtotal").
			Comment("Sum of item prices before discounts"),
		field.Float("discount_total").
			Default(0).
			Comment("Total discount amount"),
		field.Float("tax_total").
			Default(0).
			Comment("Total tax amount"),
		field.Float("delivery_fee").
			Default(0).
			Comment("Delivery fee"),
		field.Enum("fulfillment_type").
			Values("delivery", "pickup", "dine_in", "scheduled").
			Default("delivery").
			Comment("Fulfillment method: delivery (rider), pickup (customer collects), dine_in (eat in), scheduled (future delivery)"),
		field.Time("scheduled_for").
			Optional().
			Nillable().
			Comment("Requested delivery/pickup time for scheduled orders"),
		field.Float("packaging_fee").
			Default(0).
			Comment("Packaging/container fee"),
		field.Float("service_fee").
			Default(0).
			Comment("Platform service fee"),
		field.Float("small_order_fee").
			Default(0).
			Comment("Fee for orders below minimum order amount"),
		field.UUID("reservation_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("Inventory reservation ID for stock tracking"),
		field.UUID("appointment_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("POS appointment reference for service bookings"),
		field.UUID("staff_preference_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("Preferred staff member for service booking"),
		field.String("preferred_carrier").
			Optional().
			Comment("Customer carrier preference: internal_fleet or specific carrier ID"),
		field.Float("tip_total").
			Default(0).
			Comment("Tip amount"),
		field.Float("grand_total").
			Comment("Final total amount"),
		field.Int("loyalty_points_earned").
			Default(0),
		field.Int("loyalty_points_redeemed").
			Default(0),
		field.UUID("delivery_address_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("Reference to delivery address"),
		field.Float("delivery_latitude").
			Optional().
			Nillable().
			Comment("Dropoff latitude for guest-checkout delivery orders, which have no CustomerAddress row to resolve coordinates from (delivery_address_id is nil for every guest order). Authenticated checkout resolves coordinates via delivery_address_id -> CustomerAddress instead; this column is the guest-only fallback publishOrderReady reads when that edge is absent."),
		field.Float("delivery_longitude").
			Optional().
			Nillable().
			Comment("Dropoff longitude — see delivery_latitude."),
		field.UUID("promo_code_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("Applied promo code"),
		field.Text("instructions").
			Optional().
			Comment("Delivery/order instructions"),
		field.String("pod_code").
			Optional().
			Nillable().
			MaxLen(12).
			Comment("Proof-of-delivery confirmation code (6-digit numeric); set only for delivery-fulfilment orders"),
		field.Enum("channel").
			Values("web", "mobile_app", "kiosk", "phone", "api").
			Default("web").
			Comment("Order channel"),
		field.String("source").
			Optional().
			MaxLen(100).
			Comment("Order source identifier"),
		field.String("idempotency_key").
			Optional().
			MaxLen(255).
			Comment("Idempotency key for duplicate prevention"),
		field.Time("placed_at").
			Optional().
			Nillable().
			Comment("When order was placed"),
		field.Time("confirmed_at").
			Optional().
			Nillable(),
		field.Time("ready_at").
			Optional().
			Nillable().
			Comment("When order is ready for pickup/delivery"),
		field.Time("delivered_at").
			Optional().
			Nillable(),
		field.Time("completed_at").
			Optional().
			Nillable(),
		field.Time("cancelled_at").
			Optional().
			Nillable(),
		field.Text("cancellation_reason").
			Optional(),
		field.Int("rating").
			Optional().
			Nillable().
			Min(1).
			Max(5).
			Comment("Customer rating 1-5 stars"),
		field.Text("rating_comment").
			Optional().
			Comment("Customer review comment"),
		field.Time("rated_at").
			Optional().
			Nillable().
			Comment("When the customer submitted their rating"),
		field.JSON("metadata", map[string]any{}).
			Optional().
			Comment("Additional metadata"),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Edges of the Order.
func (Order) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("items", OrderItem.Type),
		edge.To("events", OrderEvent.Type),
		edge.To("assignments", OrderAssignment.Type),
		edge.From("outlet", Outlet.Type).
			Ref("orders").
			Field("outlet_id").
			Unique().
			Required(),
		edge.From("customer", User.Type).
			Ref("orders").
			Field("customer_id").
			Unique(),
		edge.From("delivery_address", CustomerAddress.Type).
			Ref("orders").
			Field("delivery_address_id").
			Unique(),
	}
}

// Annotations of the Order.
func (Order) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{
			Table: "orders",
		},
	}
}

// Indexes of the Order.
func (Order) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "outlet_id"),
		index.Fields("tenant_id", "customer_id"),
		index.Fields("tenant_id", "status"),
		index.Fields("tenant_id", "payment_status"),
		// Composite index for common filtering patterns
		index.Fields("tenant_id", "status", "created_at"),
		// Date-range analytics (summary, trend, top items, delivery by area) filter on
		// tenant and created_at and exclude statuses, which the status-led index cannot serve.
		index.Fields("tenant_id", "created_at"),
		index.Fields("tenant_id", "outlet_id", "status"),
		index.Fields("tenant_id", "customer_id", "status"),
		// Order numbers are generated per-tenant/day (YYYYMMDD-NNNN), so uniqueness must be scoped
		// to the tenant — a GLOBAL unique here makes two tenants collide on the same day's NNNN.
		index.Fields("tenant_id", "order_number").
			Unique(),
		// Partial unique index: unique idempotency key when set
		index.Fields("idempotency_key").
			Annotations(entsql.IndexAnnotation{
				Where: "idempotency_key IS NOT NULL",
			}).
			Unique(),
		// Time-based indexes for analytics and reporting
		index.Fields("placed_at"),
		index.Fields("created_at"),
		index.Fields("completed_at"),
		index.Fields("delivered_at"),
		// Delivery address for fulfillment queries
		index.Fields("delivery_address_id"),
		// Channel and source for analytics
		index.Fields("channel"),
		// Fulfillment type for filtering
		index.Fields("fulfillment_type"),
		// Scheduled orders
		index.Fields("scheduled_for"),
		// The scheduler's hand-off scan (ListScheduledOrdersDue): only confirmed scheduled orders,
		// so the scan stays the size of the open working set as history grows.
		index.Fields("scheduled_for").
			StorageKey("order_scheduled_handoff_due").
			Annotations(entsql.IndexWhere("status = 'confirmed' AND scheduled_for IS NOT NULL")),
		// The payment poller (GetStalePaymentOrders, all tenants, oldest first): only orders still
		// waiting for a payment.
		index.Fields("placed_at").
			StorageKey("order_stale_payment_placed_at").
			Annotations(entsql.IndexWhere("status = 'pending' AND payment_status = 'pending'")),
		// One customer's orders by their MarketFlow contact: the customer Year in Review (with
		// tenant_id and created_at as filters) and marketflow's erasure link check, which asks
		// across tenants. Contact ids are random UUIDs, so the id alone is selective; guest
		// orders without one stay out of the index.
		index.Fields("crm_contact_id").
			StorageKey("order_crm_contact_id").
			Annotations(entsql.IndexWhere("crm_contact_id IS NOT NULL")),
		// Metadata lookups by containment (@>), e.g. the manual M-Pesa code reuse check
		// (repository_ent.go metadataContains). jsonb_path_ops keeps it compact.
		index.Fields("metadata").
			StorageKey("order_metadata_gin").
			Annotations(entsql.IndexType("GIN"), entsql.OpClass("jsonb_path_ops")),
	}
}
