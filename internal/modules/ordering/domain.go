package ordering

import (
	"strings"
	"time"

	"github.com/google/uuid"
)

// CartStatus represents the status of a cart.
type CartStatus string

const (
	CartStatusActive     CartStatus = "active"
	CartStatusCheckedOut CartStatus = "checked_out"
	CartStatusAbandoned  CartStatus = "abandoned"
	CartStatusExpired    CartStatus = "expired"
)

// Cart represents a shopping cart.
type Cart struct {
	ID                    uuid.UUID  `json:"id"`
	TenantID              uuid.UUID  `json:"tenantId"`
	OutletID              uuid.UUID  `json:"outletId"`
	UserID                *uuid.UUID `json:"userId,omitempty"`
	SessionID             string     `json:"sessionId,omitempty"`
	Status                CartStatus `json:"status"`
	Currency              string     `json:"currency"`
	Subtotal              float64    `json:"subtotal"`
	DiscountTotal         float64    `json:"discountTotal"`
	TaxTotal              float64    `json:"taxTotal"`
	DeliveryFee           float64    `json:"deliveryFee"`
	LoyaltyPointsRedeemed int        `json:"loyaltyPointsRedeemed"`
	PromoCodeID           *uuid.UUID `json:"promoCodeId,omitempty"`
	Items                 []CartItem `json:"items,omitempty"`
	ExpiresAt             *time.Time `json:"expiresAt,omitempty"`
	CreatedAt             time.Time  `json:"createdAt"`
	UpdatedAt             time.Time  `json:"updatedAt"`
}

// CartItemModifier represents a selected modifier option on a cart item. Kind and LineLabel are
// copied from the catalog when the option is chosen, so the kitchen docket and the customer's
// order keep the words the dish was sold with. Both are empty on lines from before kinds existed.
type CartItemModifier struct {
	GroupID         uuid.UUID `json:"group_id"`
	GroupName       string    `json:"group_name"`
	Kind            string    `json:"kind,omitempty"`
	LineLabel       string    `json:"line_label,omitempty"`
	OptionID        uuid.UUID `json:"option_id"`
	OptionName      string    `json:"option_name"`
	PriceAdjustment float64   `json:"price_adjustment"`
}

// CartItem represents an item in a shopping cart.
type CartItem struct {
	ID            uuid.UUID              `json:"id"`
	CartID        uuid.UUID              `json:"cartId"`
	InventorySKU  string                 `json:"inventorySku"`
	VariantID     *uuid.UUID             `json:"variantId,omitempty"`
	NameSnapshot  string                 `json:"nameSnapshot"`
	Quantity      int                    `json:"quantity"`
	UnitPrice     float64                `json:"unitPrice"`
	Modifiers     []CartItemModifier     `json:"modifiers,omitempty"`
	ModifierTotal float64                `json:"modifierTotal"`
	TotalPrice    float64                `json:"totalPrice"`
	Notes         string                 `json:"notes,omitempty"`
	Metadata      map[string]interface{} `json:"metadata,omitempty"`
	CreatedAt     time.Time              `json:"createdAt"`
	UpdatedAt     time.Time              `json:"updatedAt"`
}

// OrderStatus represents the status of an order.
type OrderStatus string

const (
	OrderStatusPending        OrderStatus = "pending"
	OrderStatusConfirmed      OrderStatus = "confirmed"
	OrderStatusPreparing      OrderStatus = "preparing"
	OrderStatusReady          OrderStatus = "ready"
	OrderStatusOutForDelivery OrderStatus = "out_for_delivery"
	OrderStatusDelivered      OrderStatus = "delivered"
	OrderStatusCompleted      OrderStatus = "completed"
	OrderStatusCancelled      OrderStatus = "cancelled"
	OrderStatusRefunded       OrderStatus = "refunded"
	OrderStatusPaymentTimeout OrderStatus = "payment_timeout"
)

// PaymentStatus represents the payment status of an order.
type PaymentStatus string

const (
	PaymentStatusPending           PaymentStatus = "pending"
	PaymentStatusAuthorized        PaymentStatus = "authorized"
	PaymentStatusPaid              PaymentStatus = "paid"
	PaymentStatusFailed            PaymentStatus = "failed"
	PaymentStatusRefunded          PaymentStatus = "refunded"
	PaymentStatusPartiallyRefunded PaymentStatus = "partially_refunded"
)

// OrderChannel represents the order source channel.
type OrderChannel string

const (
	OrderChannelWeb       OrderChannel = "web"
	OrderChannelMobileApp OrderChannel = "mobile_app"
	OrderChannelKiosk     OrderChannel = "kiosk"
	OrderChannelPhone     OrderChannel = "phone"
	OrderChannelAPI       OrderChannel = "api"
)

// FulfillmentType represents how the order is fulfilled.
type FulfillmentType string

const (
	FulfillmentTypeDelivery  FulfillmentType = "delivery"
	FulfillmentTypePickup    FulfillmentType = "pickup"
	FulfillmentTypeDineIn    FulfillmentType = "dine_in"
	FulfillmentTypeScheduled FulfillmentType = "scheduled"
)

// PaymentMethod represents the payment method for an order.
type PaymentMethod string

const (
	PaymentMethodMpesa    PaymentMethod = "mpesa"
	PaymentMethodPaystack PaymentMethod = "paystack"
	PaymentMethodStripe   PaymentMethod = "stripe"
	PaymentMethodCOD      PaymentMethod = "cod"
	PaymentMethodWallet   PaymentMethod = "wallet"
	PaymentMethodLoyalty  PaymentMethod = "loyalty"
)

// Order represents a customer order.
type Order struct {
	ID                    uuid.UUID       `json:"id"`
	TenantID              uuid.UUID       `json:"tenantId"`
	OutletID              uuid.UUID       `json:"outletId"`
	CustomerID            *uuid.UUID      `json:"customerId,omitempty"`
	CrmContactID          *uuid.UUID      `json:"crmContactId,omitempty"`
	CartID                *uuid.UUID      `json:"cartId,omitempty"`
	OrderNumber           string          `json:"orderNumber"`
	Status                OrderStatus     `json:"status"`
	PaymentStatus         PaymentStatus   `json:"paymentStatus"`
	PaymentMethod         PaymentMethod   `json:"paymentMethod"`
	FulfillmentType       FulfillmentType `json:"fulfillmentType"`
	ScheduledFor          *time.Time      `json:"scheduledFor,omitempty"`
	Currency              string          `json:"currency"`
	Subtotal              float64         `json:"subtotal"`
	DiscountTotal         float64         `json:"discountTotal"`
	TaxTotal              float64         `json:"taxTotal"`
	DeliveryFee           float64         `json:"deliveryFee"`
	PackagingFee          float64         `json:"packagingFee"`
	ServiceFee            float64         `json:"serviceFee"`
	SmallOrderFee         float64         `json:"smallOrderFee"`
	TipTotal              float64         `json:"tipTotal"`
	GrandTotal            float64         `json:"grandTotal"`
	ReservationID         *uuid.UUID      `json:"reservationId,omitempty"`
	PaymentIntentID       *uuid.UUID      `json:"paymentIntentId,omitempty"`
	LoyaltyPointsEarned   int             `json:"loyaltyPointsEarned"`
	LoyaltyPointsRedeemed int             `json:"loyaltyPointsRedeemed"`
	DeliveryAddressID     *uuid.UUID      `json:"deliveryAddressId,omitempty"`
	// DeliveryLatitude/DeliveryLongitude are the guest-checkout dropoff coordinate fallback —
	// see the ent schema field comment. Authenticated orders resolve coordinates via
	// DeliveryAddressID -> DeliveryAddress instead and leave these nil.
	DeliveryLatitude  *float64     `json:"deliveryLatitude,omitempty"`
	DeliveryLongitude *float64     `json:"deliveryLongitude,omitempty"`
	PromoCodeID       *uuid.UUID   `json:"promoCodeId,omitempty"`
	Instructions      string       `json:"instructions,omitempty"`
	Channel           OrderChannel `json:"channel"`
	Source            string       `json:"source,omitempty"`
	// PODCode is the 6-digit hand-over code: proof of delivery for delivery orders, the counter
	// collection code for pickup orders (see needsHandoverCode). Empty for bookings and dine-in.
	PODCode string `json:"podCode,omitempty"`
	// Resolved customer contact info (from metadata for guests, from user for authenticated)
	CustomerName       string                 `json:"customerName,omitempty"`
	CustomerEmail      string                 `json:"customerEmail,omitempty"`
	CustomerPhone      string                 `json:"customerPhone,omitempty"`
	IdempotencyKey     string                 `json:"idempotencyKey,omitempty"`
	Items              []OrderItem            `json:"items,omitempty"`
	Events             []OrderEvent           `json:"events,omitempty"`
	DeliveryAddress    *CustomerAddress       `json:"deliveryAddress,omitempty"`
	PlacedAt           *time.Time             `json:"placedAt,omitempty"`
	ConfirmedAt        *time.Time             `json:"confirmedAt,omitempty"`
	ReadyAt            *time.Time             `json:"readyAt,omitempty"`
	DeliveredAt        *time.Time             `json:"deliveredAt,omitempty"`
	CompletedAt        *time.Time             `json:"completedAt,omitempty"`
	CancelledAt        *time.Time             `json:"cancelledAt,omitempty"`
	CancellationReason string                 `json:"cancellationReason,omitempty"`
	Rating             *int                   `json:"rating,omitempty"`
	RatingComment      string                 `json:"ratingComment,omitempty"`
	RatedAt            *time.Time             `json:"ratedAt,omitempty"`
	Metadata           map[string]interface{} `json:"metadata,omitempty"`
	CreatedAt          time.Time              `json:"createdAt"`
	UpdatedAt          time.Time              `json:"updatedAt"`
	// PaymentRetry is set while an online-payment order waits for its money: whether the customer
	// can still retry, until when, and the failed attempts so far. Computed on read.
	PaymentRetry *PaymentRetryInfo `json:"paymentRetry,omitempty"`
	// BalanceDue is what a paid order still owes after its items were changed to dearer ones.
	// Computed on read.
	BalanceDue float64 `json:"balanceDue,omitempty"`

	// contact is the signed-in customer's profile when the list query loaded it with the order,
	// so orderContactInfo needs no per-order user lookup.
	contact *UserContactInfo
}

// LineItem is a single component of the order total (delivery fee, packaging, taxes, etc.).
type LineItem struct {
	Label    string  `json:"label"`
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
}

// CheckoutResult wraps an order with payment intent details for the frontend.
type CheckoutResult struct {
	OrderID         uuid.UUID  `json:"orderId"`
	OrderNumber     string     `json:"orderNumber"`
	PaymentIntentID string     `json:"paymentIntentId,omitempty"`
	InitiateURL     string     `json:"initiateUrl,omitempty"`
	Amount          float64    `json:"amount"`
	Currency        string     `json:"currency"`
	Status          string     `json:"status"`
	PaymentMethod   string     `json:"paymentMethod,omitempty"`
	PaymentError    string     `json:"paymentError,omitempty"`
	LineItems       []LineItem `json:"lineItems,omitempty"`
}

// OrderItem represents an item in an order.
type OrderItem struct {
	ID           uuid.UUID              `json:"id"`
	OrderID      uuid.UUID              `json:"orderId"`
	InventorySKU string                 `json:"inventorySku"`
	VariantID    *uuid.UUID             `json:"variantId,omitempty"`
	NameSnapshot string                 `json:"nameSnapshot"`
	Quantity     int                    `json:"quantity"`
	UnitPrice    float64                `json:"unitPrice"`
	TotalPrice   float64                `json:"totalPrice"`
	Notes        string                 `json:"notes,omitempty"`
	Metadata     map[string]interface{} `json:"metadata,omitempty"`
}

// OrderEvent represents an event in the order lifecycle.
type OrderEvent struct {
	ID          uuid.UUID              `json:"id"`
	OrderID     uuid.UUID              `json:"orderId"`
	EventType   string                 `json:"eventType"`
	FromStatus  string                 `json:"fromStatus,omitempty"`
	ToStatus    string                 `json:"toStatus,omitempty"`
	Payload     map[string]interface{} `json:"payload,omitempty"`
	ActorUserID *uuid.UUID             `json:"actorUserId,omitempty"`
	ActorType   string                 `json:"actorType,omitempty"`
	IPAddress   string                 `json:"ipAddress,omitempty"`
	OccurredAt  time.Time              `json:"occurredAt"`
}

// UserContactInfo holds minimal user info for event enrichment.
type UserContactInfo struct {
	Email    string
	FullName string
	Phone    string
	// Birthday is the signed-in customer's optional SSO birthday ("DD/MM" or "DD/MM/YYYY", user
	// metadata "birthday"); passed to the CRM on the order's upsert, never stored on the order.
	Birthday string
}

// UserBirthday reads the SSO birthday kept on a synced user's metadata, "" when none.
func UserBirthday(meta map[string]any) string {
	s, _ := meta["birthday"].(string)
	return strings.TrimSpace(s)
}

// CustomerAddress represents a customer's delivery address.
type CustomerAddress struct {
	ID           uuid.UUID `json:"id"`
	TenantID     uuid.UUID `json:"tenantId"`
	UserID       uuid.UUID `json:"userId"`
	Label        string    `json:"label"`
	AddressLine1 string    `json:"addressLine1"`
	AddressLine2 string    `json:"addressLine2,omitempty"`
	City         string    `json:"city"`
	County       string    `json:"county,omitempty"`
	PostalCode   string    `json:"postalCode,omitempty"`
	Country      string    `json:"country"`
	Latitude     *float64  `json:"latitude,omitempty"`
	Longitude    *float64  `json:"longitude,omitempty"`
	PlusCode     string    `json:"plusCode,omitempty"`
	ContactName  string    `json:"contactName,omitempty"`
	ContactPhone string    `json:"contactPhone,omitempty"`
	Instructions string    `json:"instructions,omitempty"`
	IsVerified   bool      `json:"isVerified"`
	IsDefault    bool      `json:"isDefault"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// Tenant represents a minimalist view of a tenant.
type Tenant struct {
	ID   uuid.UUID `json:"id"`
	Slug string    `json:"slug"`
	Name string    `json:"name"`
}

// PromoCodeType represents the type of discount.
type PromoCodeType string

const (
	PromoCodeTypePercentage   PromoCodeType = "percentage"
	PromoCodeTypeFixedAmount  PromoCodeType = "fixed_amount"
	PromoCodeTypeFreeDelivery PromoCodeType = "free_delivery"
	PromoCodeTypeFreeItem     PromoCodeType = "free_item"
)

// PromoCode represents a promotional discount code.
type PromoCode struct {
	ID                 uuid.UUID              `json:"id"`
	TenantID           uuid.UUID              `json:"tenantId"`
	OutletID           *uuid.UUID             `json:"outletId,omitempty"`
	Code               string                 `json:"code"`
	Name               string                 `json:"name"`
	Description        string                 `json:"description,omitempty"`
	DiscountType       PromoCodeType          `json:"discountType"`
	DiscountValue      float64                `json:"discountValue"`
	MaxDiscountAmount  *float64               `json:"maxDiscountAmount,omitempty"`
	MinSubtotal        float64                `json:"minSubtotal"`
	MaxUses            *int                   `json:"maxUses,omitempty"`
	MaxUsesPerUser     *int                   `json:"maxUsesPerUser,omitempty"`
	UsageCount         int                    `json:"usageCount"`
	IsActive           bool                   `json:"isActive"`
	FirstOrderOnly     bool                   `json:"firstOrderOnly"`
	StartsAt           *time.Time             `json:"startsAt,omitempty"`
	EndsAt             *time.Time             `json:"endsAt,omitempty"`
	EligibleCategories []uuid.UUID            `json:"eligibleCategories,omitempty"`
	EligibleItems      []uuid.UUID            `json:"eligibleItems,omitempty"`
	Metadata           map[string]interface{} `json:"metadata,omitempty"`
	CreatedAt          time.Time              `json:"createdAt"`
	UpdatedAt          time.Time              `json:"updatedAt"`
}

// PromoRedemption represents the redemption of a promo code.
type PromoRedemption struct {
	ID             uuid.UUID `json:"id"`
	PromoCodeID    uuid.UUID `json:"promoCodeId"`
	OrderID        uuid.UUID `json:"orderId"`
	UserID         uuid.UUID `json:"userId"`
	DiscountAmount float64   `json:"discountAmount"`
	RedeemedAt     time.Time `json:"redeemedAt"`
}

// LoyaltyTier represents a loyalty program tier.
type LoyaltyTier string

const (
	LoyaltyTierBronze   LoyaltyTier = "bronze"
	LoyaltyTierSilver   LoyaltyTier = "silver"
	LoyaltyTierGold     LoyaltyTier = "gold"
	LoyaltyTierPlatinum LoyaltyTier = "platinum"
)

// LoyaltyAccount represents a customer's loyalty account.
type LoyaltyAccount struct {
	ID             uuid.UUID   `json:"id"`
	TenantID       uuid.UUID   `json:"tenantId"`
	UserID         uuid.UUID   `json:"userId"`
	BalancePoints  int         `json:"balancePoints"`
	Tier           LoyaltyTier `json:"tier"`
	LifetimePoints int         `json:"lifetimePoints"`
	CreatedAt      time.Time   `json:"createdAt"`
	UpdatedAt      time.Time   `json:"updatedAt"`
}

// LoyaltyTransactionType represents the type of loyalty transaction.
type LoyaltyTransactionType string

const (
	LoyaltyTransactionTypeEarn       LoyaltyTransactionType = "earn"
	LoyaltyTransactionTypeRedeem     LoyaltyTransactionType = "redeem"
	LoyaltyTransactionTypeExpire     LoyaltyTransactionType = "expire"
	LoyaltyTransactionTypeAdjustment LoyaltyTransactionType = "adjustment"
	LoyaltyTransactionTypeBonus      LoyaltyTransactionType = "bonus"
)

// LoyaltyTransaction represents a loyalty points transaction.
type LoyaltyTransaction struct {
	ID              uuid.UUID              `json:"id"`
	AccountID       uuid.UUID              `json:"accountId"`
	OrderID         *uuid.UUID             `json:"orderId,omitempty"`
	Points          int                    `json:"points"`
	TransactionType LoyaltyTransactionType `json:"transactionType"`
	Description     string                 `json:"description,omitempty"`
	OccurredAt      time.Time              `json:"occurredAt"`
	Metadata        map[string]interface{} `json:"metadata,omitempty"`
}

// OutletRatingData represents the materialized rating aggregate for an outlet.
type OutletRatingData struct {
	ID            uuid.UUID `json:"id"`
	TenantID      uuid.UUID `json:"tenantId"`
	OutletID      uuid.UUID `json:"outletId"`
	AverageRating float64   `json:"averageRating"`
	TotalRatings  int       `json:"totalRatings"`
	TotalReviews  int       `json:"totalReviews"`
	FiveStar      int       `json:"fiveStar"`
	FourStar      int       `json:"fourStar"`
	ThreeStar     int       `json:"threeStar"`
	TwoStar       int       `json:"twoStar"`
	OneStar       int       `json:"oneStar"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// RateOrderRequest represents a request to rate an order.
type RateOrderRequest struct {
	Rating  int    `json:"rating" validate:"required,min=1,max=5"`
	Comment string `json:"comment,omitempty"`
}

// GroupOrderStatus represents the status of a group order session.
type GroupOrderStatus string

const (
	GroupOrderStatusOpen       GroupOrderStatus = "open"
	GroupOrderStatusLocked     GroupOrderStatus = "locked"
	GroupOrderStatusCheckedOut GroupOrderStatus = "checked_out"
	GroupOrderStatusExpired    GroupOrderStatus = "expired"
)

// GroupOrder represents a collaborative ordering session.
type GroupOrder struct {
	ID              uuid.UUID          `json:"id"`
	TenantID        uuid.UUID          `json:"tenantId"`
	HostUserID      uuid.UUID          `json:"hostUserId"`
	CartID          uuid.UUID          `json:"cartId"`
	InviteCode      string             `json:"inviteCode"`
	Status          GroupOrderStatus   `json:"status"`
	MaxParticipants int                `json:"maxParticipants"`
	Participants    []GroupParticipant `json:"participants,omitempty"`
	ExpiresAt       time.Time          `json:"expiresAt"`
	CreatedAt       time.Time          `json:"createdAt"`
	UpdatedAt       time.Time          `json:"updatedAt"`
}

// GroupParticipant represents a participant in a group order.
type GroupParticipant struct {
	ID           uuid.UUID `json:"id"`
	GroupOrderID uuid.UUID `json:"groupOrderId"`
	UserID       uuid.UUID `json:"userId"`
	UserName     string    `json:"userName"`
	JoinedAt     time.Time `json:"joinedAt"`
}

// ItemImage represents an image in a multi-image gallery for a catalog item.
type ItemImage struct {
	URL          string `json:"url"`
	Type         string `json:"type"`
	IsPrimary    bool   `json:"is_primary"`
	DisplayOrder int    `json:"display_order"`
}

// DefaultCurrency is the default currency for orders.
const DefaultCurrency = "KES"

// CartExpirationDuration is the default cart expiration duration.
const CartExpirationDuration = 24 * time.Hour

// LoyaltyPointsPerHundred is the base points earned per KES 100 spent (Bronze tier).
const LoyaltyPointsPerHundred = 1 // 1 point per KES 100

// LoyaltyPointValue is the value of each loyalty point in the default currency.
const LoyaltyPointValue = 0.1 // 1 point = 0.1 KES

// Scheduled order constants
const (
	ScheduledMinLeadTime    = 30 * time.Minute // Minimum lead time for scheduled orders
	ScheduledPrepTimeBuffer = 30 * time.Minute // How far ahead to start preparing scheduled orders
)

// CartFilter defines filter options for listing carts.
type CartFilter struct {
	TenantID  uuid.UUID
	OutletID  *uuid.UUID
	UserID    *uuid.UUID
	SessionID string
	Status    *CartStatus
	Limit     int
	Offset    int
}

// StalePaymentOrder holds minimal order data for the payment polling fallback.
type StalePaymentOrder struct {
	ID              uuid.UUID
	TenantID        uuid.UUID
	PaymentIntentID *uuid.UUID
	PaymentStatus   PaymentStatus
	PlacedAt        *time.Time
	CreatedAt       time.Time
	Metadata        map[string]interface{}
}

// StalePaymentCursor is the keyset position after the last order of a GetStalePaymentOrders page.
type StalePaymentCursor struct {
	PlacedAt time.Time
	ID       uuid.UUID
}

// OrderFilter defines filter options for listing orders.
type OrderFilter struct {
	TenantID      uuid.UUID
	OutletID      *uuid.UUID
	CustomerID    *uuid.UUID
	Status        *OrderStatus
	PaymentStatus *PaymentStatus
	DateFrom      *time.Time
	DateTo        *time.Time
	Search        string
	Limit         int
	Offset        int
}

// AddItemRequest represents a request to add an item to cart.
type AddItemRequest struct {
	TenantID     uuid.UUID
	OutletID     uuid.UUID
	UserID       *uuid.UUID
	SessionID    string
	InventorySKU string
	VariantID    *uuid.UUID
	Quantity     int
	Notes        string
	Modifiers    []CartItemModifier // Selected modifier options
}

// UpdateItemRequest represents a request to update a cart item.
type UpdateItemRequest struct {
	TenantID uuid.UUID
	CartID   uuid.UUID
	ItemID   uuid.UUID
	Quantity *int
	Notes    *string
}

// CheckoutRequest represents a request to checkout a cart.
type CheckoutRequest struct {
	TenantID              uuid.UUID
	CartID                uuid.UUID
	UserID                uuid.UUID
	DeliveryAddressID     *uuid.UUID
	PromoCode             string
	LoyaltyPointsRedeemed int
	Instructions          string
	Channel               OrderChannel
	IdempotencyKey        string
	FulfillmentType       FulfillmentType
	ScheduledFor          *time.Time
	PaymentMethod         PaymentMethod
	Consent               *CheckoutConsent
}

// CreateOrderFromItemsRequest is the request to create an order directly from a list of items (frontend contract).
type CreateOrderFromItemsRequest struct {
	TenantID          uuid.UUID
	OutletID          uuid.UUID
	UserID            uuid.UUID
	Items             []CreateOrderItemInput
	DeliveryAddress   string
	DeliveryAddressID *uuid.UUID
	DeliveryLat       *float64
	DeliveryLng       *float64
	// DeliveryPlaceName labels the pin (e.g. "Alupe Market"); stored with the quote.
	DeliveryPlaceName string
	DeliveryNotes     string
	PaymentMethod     string // "mpesa" | "cod"
	PromoCode         string
	Channel           OrderChannel
	FulfillmentType   FulfillmentType
	ScheduledFor      *time.Time
	OrderNotes        string // customer's notes for the kitchen/outlet ("no onions", "ring the bell")
	RequestUtensils   bool
	MpesaCode         string // manual M-Pesa: confirmation code of the customer's payment to the Till/Paybill
	Consent           *CheckoutConsent
}

// OutletLocation is the pickup point a rider is sent to: where the outlet is and how to reach it.
type OutletLocation struct {
	Name      string
	Address   string
	Phone     string
	Latitude  *float64
	Longitude *float64
}

// CreateOrderItemInput is a single line item when creating an order from items.
type CreateOrderItemInput struct {
	InventorySKU string
	Name         string
	Quantity     int
	UnitPrice    float64
	TotalPrice   float64
	Metadata     map[string]interface{} // per-line metadata (e.g. event ticket tier_id/is_ticket)
	// Modifiers are the customer's selected modifier options (e.g. "Extra Cheese") for this
	// line — snapshotted into the persisted order item's metadata for display/receipts, and
	// fed into stock reservation so modifier ingredient stock deducts the same way POS sales do.
	Modifiers []CartItemModifier
}

// GuestCheckoutRequest represents a request for guest checkout (no auth required).
type GuestCheckoutRequest struct {
	TenantID          uuid.UUID
	OutletID          uuid.UUID
	SessionID         string
	ContactEmail      string
	ContactPhone      string
	ContactName       string
	Items             []CreateOrderItemInput // items from frontend local cart
	DeliveryAddress   string
	DeliveryLat       *float64
	DeliveryLng       *float64
	DeliveryPlaceName string
	DeliveryNotes     string
	PaymentMethod     string
	Instructions      string
	Channel           OrderChannel
	FulfillmentType   FulfillmentType
	ScheduledFor      *time.Time
	OrderNotes        string
	RequestUtensils   bool
	MpesaCode         string
	Consent           *CheckoutConsent
}

// CheckoutConsent is the terms line the customer saw above the Place order button: "By placing
// this order you agree to {business}'s Terms and Privacy policy". Placing the order accepts them,
// and the CRM contact gets order notices and offers switched on (unless they opted out before).
// Nil when the storefront showed no such line.
type CheckoutConsent struct {
	TermsURL    string
	PrivacyURL  string
	PolicyOwner string // "tenant" (the business's own policy) or "codevertex" (the fallback)
	Version     string // optional
}

// RefundOrderRequest represents a request to refund an order.
type RefundOrderRequest struct {
	TenantID uuid.UUID
	OrderID  uuid.UUID
	Reason   string
	ActorID  *uuid.UUID
}

// PromoValidationResult represents the result of promo code validation.
type PromoValidationResult struct {
	Valid          bool          `json:"valid"`
	PromoCodeID    *uuid.UUID    `json:"promoCodeId,omitempty"`
	DiscountType   PromoCodeType `json:"discountType,omitempty"`
	DiscountValue  float64       `json:"discountValue,omitempty"`
	DiscountAmount float64       `json:"discountAmount,omitempty"`
	ErrorMessage   string        `json:"errorMessage,omitempty"`
}

// CartSummary represents a cart summary with calculated totals.
type CartSummary struct {
	Subtotal              float64 `json:"subtotal"`
	DiscountTotal         float64 `json:"discountTotal"`
	TaxTotal              float64 `json:"taxTotal"`
	DeliveryFee           float64 `json:"deliveryFee"`
	LoyaltyPointsRedeemed int     `json:"loyaltyPointsRedeemed"`
	LoyaltyDiscount       float64 `json:"loyaltyDiscount"`
	GrandTotal            float64 `json:"grandTotal"`
}

// AnalyticsSummary represents high-level metrics for the dashboard.
type AnalyticsSummary struct {
	TotalRevenue      float64            `json:"totalRevenue"`
	TotalOrders       int                `json:"totalOrders"`
	CancelledOrders   int                `json:"cancelledOrders"`
	OrdersByStatus    map[string]int     `json:"ordersByStatus"`
	RevenueByCurrency map[string]float64 `json:"revenueByCurrency"`
	TopSellingItems   []ItemSalesSummary `json:"topSellingItems"`
	Trend             []DailyMetric      `json:"trend"`
	// DeliveryByArea groups paid delivery orders by the area that priced them.
	DeliveryByArea []DeliveryAreaSummary `json:"deliveryByArea"`
}

// DeliveryAreaSummary is delivery volume and fee income for one delivery area (from the
// logistics quote stored on each order).
type DeliveryAreaSummary struct {
	Area          string  `json:"area"`
	Method        string  `json:"method"` // zone | per_km | "" (orders before quotes were stored)
	Orders        int     `json:"orders"`
	DeliveryFees  float64 `json:"deliveryFees"`
	AvgDistanceKm float64 `json:"avgDistanceKm"`
}

// ItemSalesSummary represents sales metrics for a single item.
type ItemSalesSummary struct {
	InventorySKU string  `json:"inventorySku"`
	NameSnapshot string  `json:"nameSnapshot"`
	Quantity     int     `json:"quantity"`
	Revenue      float64 `json:"revenue"`
}

// DailyMetric represents a metric for a specific day.
type DailyMetric struct {
	Date    string  `json:"date"`
	Orders  int     `json:"orders"`
	Revenue float64 `json:"revenue"`
}
