package ordering

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// OrderSnapshot is the part of an order a MetadataPatchFunc decides on.
type OrderSnapshot struct {
	Status        OrderStatus
	PaymentStatus PaymentStatus
	Metadata      map[string]interface{}
}

// MetadataPatchFunc decides a metadata patch from an order's current state. It returns nil when
// nothing should be written.
type MetadataPatchFunc func(current OrderSnapshot) map[string]interface{}

// Repository defines the interface for ordering data persistence.
type Repository interface {
	// Cart operations
	CreateCart(ctx context.Context, cart *Cart) error
	GetCart(ctx context.Context, tenantID, cartID uuid.UUID) (*Cart, error)
	GetActiveCartByUser(ctx context.Context, tenantID, outletID, userID uuid.UUID) (*Cart, error)
	GetActiveCartBySession(ctx context.Context, tenantID, outletID uuid.UUID, sessionID string) (*Cart, error)
	UpdateCart(ctx context.Context, cart *Cart) error
	DeleteCart(ctx context.Context, tenantID, cartID uuid.UUID) error
	ListCarts(ctx context.Context, filter CartFilter) ([]Cart, int, error)
	ExpireOldCarts(ctx context.Context, tenantID uuid.UUID) (int, error)

	// CartItem operations
	CreateCartItem(ctx context.Context, item *CartItem) error
	GetCartItem(ctx context.Context, cartID, itemID uuid.UUID) (*CartItem, error)
	GetCartItemBySKU(ctx context.Context, cartID uuid.UUID, sku string, variantID *uuid.UUID) (*CartItem, error)
	UpdateCartItem(ctx context.Context, item *CartItem) error
	DeleteCartItem(ctx context.Context, cartID, itemID uuid.UUID) error
	ListCartItems(ctx context.Context, cartID uuid.UUID) ([]CartItem, error)
	ClearCartItems(ctx context.Context, cartID uuid.UUID) error

	// Order operations
	CreateOrder(ctx context.Context, order *Order) error
	GetOrder(ctx context.Context, tenantID, orderID uuid.UUID) (*Order, error)
	GetOrderByNumber(ctx context.Context, tenantID uuid.UUID, orderNumber string) (*Order, error)
	GetOrderByIdempotencyKey(ctx context.Context, tenantID uuid.UUID, key string) (*Order, error)
	UpdateOrder(ctx context.Context, order *Order) error
	// MergeOrderMetadata sets the given keys on the order's metadata without touching any other
	// column, so bookkeeping stamps never race a concurrent status/payment write.
	MergeOrderMetadata(ctx context.Context, tenantID, orderID uuid.UUID, patch map[string]interface{}) error
	// MergeOrderMetadataIf is MergeOrderMetadata with the patch decided from the order's current
	// status and metadata on every attempt; a nil patch writes nothing. It reports whether it wrote.
	MergeOrderMetadataIf(ctx context.Context, tenantID, orderID uuid.UUID, decide MetadataPatchFunc) (bool, error)
	// SetOrderPaymentIntent records the order's current treasury payment intent (column
	// payment_intent_id), which the payment poller and staff payment prompts read.
	SetOrderPaymentIntent(ctx context.Context, tenantID, orderID, intentID uuid.UUID) error
	// GetConfigValue reads a tenant service-config value (platform default as fallback).
	GetConfigValue(ctx context.Context, tenantID uuid.UUID, key string) (string, bool)
	// MpesaCodeUsed reports whether any order of the tenant already carries this manual M-Pesa code.
	MpesaCodeUsed(ctx context.Context, tenantID uuid.UUID, code string) (bool, error)
	// UpdatePaymentStatusAtomic applies order's status/payment_status/confirmed_at fields via a
	// single UPDATE ... WHERE payment_status = fromStatus, so a caller can safely compute the new
	// order state from a payment_status value it read moments earlier and know the write only
	// takes effect if nothing else changed that field in between. Returns applied=false (not an
	// error) when another request already transitioned payment_status first -- the caller should
	// treat that as "already handled" and skip any one-time side effects (event publishing, etc.)
	// rather than re-running them.
	UpdatePaymentStatusAtomic(ctx context.Context, tenantID, orderID uuid.UUID, fromStatus PaymentStatus, order *Order) (applied bool, err error)
	// UpdateOrderStatusAtomic is UpdatePaymentStatusAtomic's counterpart for the order's own
	// lifecycle status -- a single UPDATE ... WHERE status = fromStatus, guarding against the
	// same class of race UpdateOrderStatus's caller can hit: e.g. logistics-api redelivering
	// the same NATS task.completed message (at-least-once delivery, no idempotency layer on
	// this particular consumer) triggers two concurrent handlers that both read the order at
	// "out_for_delivery" and both compute "delivered" as the next status. Without this guard
	// both writes "succeed" (each logs its own status_changed event), but only one of the two
	// full-row order.Update() calls actually lands last, and the fields it carries are frozen
	// at ITS OWN stale read -- live-reproduced against codevertex-demo: the order's finalize
	// side effects (COD settlement, inventory consumption) correctly ran exactly once each
	// (their own idempotency guards caught the duplicate), but the order's status column
	// itself ended up back at "out_for_delivery" instead of "delivered".
	UpdateOrderStatusAtomic(ctx context.Context, tenantID, orderID uuid.UUID, fromStatus OrderStatus, order *Order) (applied bool, err error)
	DeleteOrder(ctx context.Context, tenantID, orderID uuid.UUID) error
	ListOrders(ctx context.Context, filter OrderFilter) ([]Order, int, error)
	GenerateOrderNumber(ctx context.Context, tenantID, outletID uuid.UUID) (string, error)
	GetAnalyticsSummary(ctx context.Context, tenantID uuid.UUID, dateFrom, dateTo time.Time) (*AnalyticsSummary, error)
	// StatusCounts counts the tenant's open orders per status (optionally one outlet).
	StatusCounts(ctx context.Context, tenantID uuid.UUID, outletID *uuid.UUID) (map[string]int, error)

	// Scheduled order operations
	// ListScheduledOrdersDue returns confirmed scheduled orders inside their prep window that were
	// not handed to the outlet yet, oldest first, at most limit.
	ListScheduledOrdersDue(ctx context.Context, prepBuffer time.Duration, limit int) ([]Order, error)

	// Cross-tenant query for payment polling fallback
	GetStalePaymentOrders(ctx context.Context, olderThan time.Time, after *StalePaymentCursor, limit int) ([]StalePaymentOrder, error)

	// OrderItem operations
	CreateOrderItem(ctx context.Context, item *OrderItem) error
	GetOrderItem(ctx context.Context, orderID, itemID uuid.UUID) (*OrderItem, error)
	ListOrderItems(ctx context.Context, orderID uuid.UUID) ([]OrderItem, error)
	// ApplyItemChange saves an order's changed lines, totals and metadata in one transaction, unless
	// the order was touched since readAt or has left the outlet (false, nothing written).
	ApplyItemChange(ctx context.Context, order *Order, readAt time.Time, kept, added []OrderItem) (applied bool, err error)
	// SetOrderReservation puts a stock reservation on an open order that has none.
	SetOrderReservation(ctx context.Context, tenantID, orderID, reservationID uuid.UUID) (bool, error)

	// OrderEvent operations
	CreateOrderEvent(ctx context.Context, event *OrderEvent) error
	ListOrderEvents(ctx context.Context, orderID uuid.UUID) ([]OrderEvent, error)

	// CustomerAddress operations
	CreateAddress(ctx context.Context, address *CustomerAddress) error
	GetAddress(ctx context.Context, tenantID, addressID uuid.UUID) (*CustomerAddress, error)
	GetDefaultAddress(ctx context.Context, tenantID, userID uuid.UUID) (*CustomerAddress, error)
	UpdateAddress(ctx context.Context, address *CustomerAddress) error
	DeleteAddress(ctx context.Context, tenantID, addressID uuid.UUID) error
	ListAddresses(ctx context.Context, tenantID, userID uuid.UUID) ([]CustomerAddress, error)
	SetDefaultAddress(ctx context.Context, tenantID, userID, addressID uuid.UUID) error
	CountUserAddresses(ctx context.Context, tenantID, userID uuid.UUID) (int, error)

	// PromoCode operations
	CreatePromoCode(ctx context.Context, promo *PromoCode) error
	GetPromoCode(ctx context.Context, tenantID, promoID uuid.UUID) (*PromoCode, error)
	GetPromoCodeByCode(ctx context.Context, tenantID uuid.UUID, code string) (*PromoCode, error)
	UpdatePromoCode(ctx context.Context, promo *PromoCode) error
	DeletePromoCode(ctx context.Context, tenantID, promoID uuid.UUID) error
	ListPromoCodes(ctx context.Context, tenantID uuid.UUID, isActive *bool) ([]PromoCode, error)
	IncrementPromoUsage(ctx context.Context, promoID uuid.UUID) error

	// PromoRedemption operations
	CreatePromoRedemption(ctx context.Context, redemption *PromoRedemption) error
	GetPromoRedemption(ctx context.Context, redemptionID uuid.UUID) (*PromoRedemption, error)
	CountUserPromoRedemptions(ctx context.Context, promoID, userID uuid.UUID) (int, error)
	ListPromoRedemptions(ctx context.Context, promoID uuid.UUID) ([]PromoRedemption, error)

	// LoyaltyAccount operations
	CreateLoyaltyAccount(ctx context.Context, account *LoyaltyAccount) error
	GetLoyaltyAccount(ctx context.Context, tenantID, accountID uuid.UUID) (*LoyaltyAccount, error)
	GetLoyaltyAccountByUser(ctx context.Context, tenantID, userID uuid.UUID) (*LoyaltyAccount, error)
	UpdateLoyaltyAccount(ctx context.Context, account *LoyaltyAccount) error
	AddLoyaltyPoints(ctx context.Context, accountID uuid.UUID, points int) error
	DeductLoyaltyPoints(ctx context.Context, accountID uuid.UUID, points int) error

	// LoyaltyTransaction operations
	CreateLoyaltyTransaction(ctx context.Context, tx *LoyaltyTransaction) error
	ListLoyaltyTransactions(ctx context.Context, accountID uuid.UUID, limit, offset int) ([]LoyaltyTransaction, int, error)

	// User lookup (for event enrichment — email, name, phone)
	FindUserByID(ctx context.Context, userID uuid.UUID) (*UserContactInfo, error)

	// Outlet operations
	GetOutletLocation(ctx context.Context, tenantID, outletID uuid.UUID) (OutletLocation, error)
	// GetOutletBookingDepositPercent returns the outlet's booking deposit % (0-100, 0 when unset).
	GetOutletBookingDepositPercent(ctx context.Context, tenantID, outletID uuid.UUID) (int, error)
	// SetOutletBookingDepositPercent updates the outlet's booking deposit % (caller validates 0-100).
	SetOutletBookingDepositPercent(ctx context.Context, tenantID, outletID uuid.UUID, percent int) error

	// OutletRating operations
	GetOutletRating(ctx context.Context, tenantID, outletID uuid.UUID) (*OutletRatingData, error)
	UpsertOutletRating(ctx context.Context, rating *OutletRatingData) error

	// GroupOrder operations
	CreateGroupOrder(ctx context.Context, g *GroupOrder) error
	GetGroupOrder(ctx context.Context, id uuid.UUID) (*GroupOrder, error)
	GetGroupOrderByInviteCode(ctx context.Context, code string) (*GroupOrder, error)
	UpdateGroupOrder(ctx context.Context, g *GroupOrder) error
	CreateGroupParticipant(ctx context.Context, p *GroupParticipant) error
	ListGroupParticipants(ctx context.Context, groupOrderID uuid.UUID) ([]GroupParticipant, error)
	CountGroupParticipants(ctx context.Context, groupOrderID uuid.UUID) (int, error)
	IsGroupParticipant(ctx context.Context, groupOrderID, userID uuid.UUID) (bool, error)

	// ActivePromos returns active promo codes for a tenant, optionally filtered by outlet
	ListActivePromoCodesForOutlet(ctx context.Context, tenantID uuid.UUID, outletID *uuid.UUID) ([]PromoCode, error)

	// Cart cleanup
	ListDistinctCartTenantIDs(ctx context.Context) ([]uuid.UUID, error)

	// Global/Cross-module lookups for stock processing
	GetTenantByID(ctx context.Context, id uuid.UUID) (*Tenant, error)

	// Tenant feature configuration (from TenantSetting.features JSON)
	// GetServiceConfigValue returns the tenant's value for a service config key, falling back
	// to the platform default row. found is false when neither exists.
	GetServiceConfigValue(ctx context.Context, tenantID uuid.UUID, key string) (value string, found bool, err error)

	// LatestLogisticsTaskID returns the logistics task of the order's most recent delivery
	// assignment (uuid.Nil when the order has none), for service-key calls to logistics-api.
	LatestLogisticsTaskID(ctx context.Context, orderID uuid.UUID) (uuid.UUID, error)
}
