package ordering

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/money"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/Bengo-Hub/httpware"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/ordering-backend/internal/modules/catalog"
	"github.com/bengobox/ordering-backend/internal/payref"
	"github.com/bengobox/ordering-backend/internal/platform/events"
	"github.com/bengobox/ordering-backend/internal/platform/inventory"
	"github.com/bengobox/ordering-backend/internal/platform/logistics"
	"github.com/bengobox/ordering-backend/internal/platform/marketflow"
	"github.com/bengobox/ordering-backend/internal/platform/subscriptions"
	"github.com/bengobox/ordering-backend/internal/platform/treasury"
)

// customerIDValue returns the uuid.UUID value from a *uuid.UUID pointer,
// falling back to uuid.Nil for guest orders.
func customerIDValue(c *uuid.UUID) uuid.UUID {
	if c != nil {
		return *c
	}
	return uuid.Nil
}

// generatePODCode returns a zero-padded 6-digit numeric proof-of-delivery
// confirmation code (e.g. "482913"). Uses crypto/rand; falls back to a
// time-derived value only if the system RNG is unavailable.
func generatePODCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return fmt.Sprintf("%06d", time.Now().UnixNano()%1000000)
	}
	return fmt.Sprintf("%06d", n.Int64())
}

// OrderService provides order business logic.
type OrderService struct {
	repo                Repository
	cartSvc             *CartService
	promoSvc            *PromoService
	loyaltySvc          *LoyaltyService
	feeSvc              *FeeService
	stateMachine        *OrderStateMachine
	eventPublisher      *events.Publisher
	inventoryClient     *inventory.Client
	treasuryClient      *treasury.Client
	subscriptionsClient *subscriptions.Client
	logisticsClient     *logistics.Client
	crmClient           *marketflow.Client
	catalogSvc          catalogLookup
	reviewURLLookup     func(ctx context.Context, tenantID uuid.UUID) string
	logger              *zap.Logger
}

// NewOrderService creates a new order service.
func NewOrderService(
	repo Repository,
	cartSvc *CartService,
	promoSvc *PromoService,
	loyaltySvc *LoyaltyService,
	feeSvc *FeeService,
	inventoryClient *inventory.Client,
	subscriptionsClient *subscriptions.Client,
	catalogSvc *catalog.ProxyService,
	logger *zap.Logger,
) *OrderService {
	return &OrderService{
		repo:                repo,
		cartSvc:             cartSvc,
		promoSvc:            promoSvc,
		loyaltySvc:          loyaltySvc,
		feeSvc:              feeSvc,
		inventoryClient:     inventoryClient,
		subscriptionsClient: subscriptionsClient,
		catalogSvc:          asCatalogLookup(catalogSvc),
		stateMachine:        NewOrderStateMachine(),
		logger:              logger,
	}
}

// SetTreasuryClient sets the treasury client for refund processing.
func (s *OrderService) SetTreasuryClient(client *treasury.Client) {
	s.treasuryClient = client
}

// SetEventPublisher sets the event publisher for the order service.
// This is called after initialization to avoid circular dependencies.
func (s *OrderService) SetEventPublisher(publisher *events.Publisher) {
	s.eventPublisher = publisher
}

// SetLogisticsClient sets the logistics client for rider rating integration.
func (s *OrderService) SetLogisticsClient(client *logistics.Client) {
	s.logisticsClient = client
}

// SetCrmClient sets the MarketFlow CRM client used to upsert the buyer as the single source of
// truth and link the order via crm_contact_id.
// SetReviewURLLookup sets how the service reads a tenant's Google review link, which
// the order-completed and order-delivered events carry for the customer message.
func (s *OrderService) SetReviewURLLookup(fn func(ctx context.Context, tenantID uuid.UUID) string) {
	s.reviewURLLookup = fn
}

// googleReviewURL returns the tenant's Google review link, or "" when none is set.
func (s *OrderService) googleReviewURL(ctx context.Context, tenantID uuid.UUID) string {
	if s.reviewURLLookup == nil {
		return ""
	}
	return s.reviewURLLookup(ctx, tenantID)
}

func (s *OrderService) SetCrmClient(client *marketflow.Client) {
	s.crmClient = client
}

// loyaltyEarnEnabled reports whether the requesting tenant may earn loyalty points, gating on the
// "loyalty_program" subscription feature. Mirrors subscriptions.RequireFeature: gating-exempt
// tokens (platform owner, subscription-exempt, demo, service-charge) are always allowed; a tenant
// superuser is NOT exempt (SEC-3 / auth-client v0.10.0); guests (no claims) get nothing (they have
// no loyalty account anyway).
func (s *OrderService) loyaltyEarnEnabled(ctx context.Context) bool {
	claims, ok := authclient.ClaimsFromContext(ctx)
	if !ok {
		return false
	}
	if claims.IsGatingExempt() {
		return true
	}
	return claims.HasFeature("loyalty_program")
}

// checkSubscription enforces that the tenant has an active subscription before
// allowing order creation. Platform owners bypass this check entirely.
func (s *OrderService) checkSubscription(ctx context.Context, tenantID uuid.UUID) error {
	if httpware.IsPlatformOwner(ctx) {
		return nil
	}
	if s.subscriptionsClient == nil {
		return nil // subscriptions enforcement disabled
	}
	// Extract bearer token from auth claims for the inter-service call
	bearerToken := ""
	if claims, ok := authclient.ClaimsFromContext(ctx); ok {
		_ = claims // token is passed via X-API-Key header from client config
	}
	if !s.subscriptionsClient.IsSubscriptionActive(ctx, tenantID, bearerToken) {
		return ErrSubscriptionRequired
	}
	return nil
}

// checkOrderLimit enforces the tenant's metered max_orders_per_day cap. It asks
// subscriptions-api whether one more order is allowed (within limit, or the merchant opted in
// to extra usage) without counting it; the order is counted from ordering.order.created. A 402
// is surfaced as a *SubscriptionLimitError. Exempt tenants and infra errors fail open
// (CheckUsage returns Allowed=true). subscriptions-api applies the demo bypass server-side, so
// demo merchants are never blocked.
func (s *OrderService) checkOrderLimit(ctx context.Context, tenantID uuid.UUID) error {
	if s.subscriptionsClient == nil {
		return nil
	}
	if claims, ok := authclient.ClaimsFromContext(ctx); ok {
		if claims.IsGatingExempt() { // SEC-3: superuser is NOT exempt
			return nil
		}
	}
	dec := s.subscriptionsClient.CheckUsage(ctx, tenantID, "orders", 1)
	if !dec.Allowed {
		return &SubscriptionLimitError{Body: dec.Body}
	}
	return nil
}

// Checkout creates an order from a cart.
func (s *OrderService) Checkout(ctx context.Context, req CheckoutRequest) (*Order, error) {
	// Enforce active subscription
	if err := s.checkSubscription(ctx, req.TenantID); err != nil {
		return nil, err
	}
	// Enforce the metered daily-order cap (honours opt-in overage server-side).
	if err := s.checkOrderLimit(ctx, req.TenantID); err != nil {
		return nil, err
	}

	// Check for idempotency
	if req.IdempotencyKey != "" {
		existingOrder, err := s.repo.GetOrderByIdempotencyKey(ctx, req.TenantID, req.IdempotencyKey)
		if err == nil && existingOrder != nil {
			return existingOrder, nil
		}
	}

	// Get cart
	cart, err := s.cartSvc.GetCart(ctx, req.TenantID, req.CartID)
	if err != nil {
		return nil, err
	}

	// Validate cart
	if cart.Status != CartStatusActive {
		return nil, ErrCartAlreadyCheckedOut
	}

	if len(cart.Items) == 0 {
		return nil, ErrCartEmpty
	}

	// Determine fulfillment type (default to delivery; "schedule" = delivery at a chosen time)
	fulfillmentType, ftErr := resolveFulfillment(req.FulfillmentType, req.ScheduledFor)
	if ftErr != nil {
		return nil, ftErr
	}

	// Validate delivery address if provided (not required for pickup orders)
	var deliveryAddress *CustomerAddress
	if fulfillmentType == FulfillmentTypePickup {
		// Pickup orders don't need a delivery address
	} else if req.DeliveryAddressID != nil {
		deliveryAddress, err = s.repo.GetAddress(ctx, req.TenantID, *req.DeliveryAddressID)
		if err != nil {
			return nil, ErrInvalidDeliveryAddress
		}
		if deliveryAddress.UserID != req.UserID {
			return nil, ErrInvalidDeliveryAddress
		}
	}

	// Apply promo code if provided
	var promoCodeID *uuid.UUID
	var discountTotal float64 = cart.DiscountTotal
	if req.PromoCode != "" {
		result, err := s.promoSvc.ValidatePromoCode(ctx, req.TenantID, cart.OutletID, req.PromoCode, cart.Items, &req.UserID)
		if err != nil || !result.Valid {
			return nil, ErrPromoCodeNotFound
		}
		promoCodeID = result.PromoCodeID
		discountTotal = result.DiscountAmount
	} else if cart.PromoCodeID != nil {
		promoCodeID = cart.PromoCodeID
	}

	// Validate loyalty points
	loyaltyPointsRedeemed := req.LoyaltyPointsRedeemed
	loyaltyDiscount := float64(loyaltyPointsRedeemed) * LoyaltyPointValue
	if loyaltyPointsRedeemed > 0 {
		account, err := s.loyaltySvc.GetAccountByUser(ctx, req.TenantID, req.UserID)
		if err != nil || account.BalancePoints < loyaltyPointsRedeemed {
			return nil, ErrInsufficientLoyaltyPoints
		}
	}

	// Delivery is priced by logistics for the saved address's pin; ordering's own fees on top.
	var dropLat, dropLng *float64
	if deliveryAddress != nil {
		dropLat, dropLng = deliveryAddress.Latitude, deliveryAddress.Longitude
	}
	delivery, dErr := s.priceDelivery(ctx, req.TenantID, cart.OutletID, fulfillmentType, dropLat, dropLng, cart.Subtotal)
	if dErr != nil {
		return nil, dErr
	}
	// The discount comes off the taxable value before VAT, so the order's VAT is on what the
	// customer actually pays.
	orderTax := cart.VATAfterDiscount(discountTotal + loyaltyDiscount)
	fees := s.feeSvc.CalculateFees(ctx, req.TenantID, cart.Subtotal, orderTax, delivery, discountTotal+loyaltyDiscount)
	grandTotal := fees.GrandTotal
	deliveryFee := fees.DeliveryFee

	// Generate order number
	orderNumber, err := s.repo.GenerateOrderNumber(ctx, req.TenantID, cart.OutletID)
	if err != nil {
		s.logger.Error("failed to generate order number", zap.Error(err))
		return nil, err
	}

	// Reserve stock via inventory service (fail fast if stock unavailable)
	var reservationID *uuid.UUID
	if s.inventoryClient != nil {
		reservationID, err = s.reserveStockForItems(ctx, req.TenantID, uuid.Nil, cart.Items, req.IdempotencyKey)
		if err != nil {
			return nil, err
		}
	}

	// Calculate loyalty points earned — gated on the tenant's loyalty_program subscription feature.
	loyaltyPointsEarned := 0
	if s.loyaltyEarnEnabled(ctx) {
		loyaltyPointsEarned = s.loyaltySvc.CalculatePointsForAmount(grandTotal)
	}

	// Determine payment method and status
	paymentMethod := req.PaymentMethod
	if paymentMethod == "" {
		paymentMethod = PaymentMethodMpesa // default
	}
	paymentStatus := PaymentStatusPending
	if paymentMethod == PaymentMethodCOD {
		paymentStatus = "cod_pending"
	}

	// Create order
	now := time.Now()
	order := &Order{
		TenantID:              req.TenantID,
		OutletID:              cart.OutletID,
		CustomerID:            &req.UserID,
		CartID:                &cart.ID,
		OrderNumber:           orderNumber,
		Status:                OrderStatusPending,
		PaymentStatus:         PaymentStatus(paymentStatus),
		PaymentMethod:         paymentMethod,
		FulfillmentType:       fulfillmentType,
		ScheduledFor:          req.ScheduledFor,
		Currency:              cart.Currency,
		Subtotal:              cart.Subtotal,
		DiscountTotal:         discountTotal,
		TaxTotal:              orderTax,
		DeliveryFee:           deliveryFee,
		PackagingFee:          fees.PackagingFee,
		ServiceFee:            fees.ServiceFee,
		SmallOrderFee:         fees.SmallOrderFee,
		GrandTotal:            grandTotal,
		LoyaltyPointsEarned:   loyaltyPointsEarned,
		LoyaltyPointsRedeemed: loyaltyPointsRedeemed,
		DeliveryAddressID:     req.DeliveryAddressID,
		PromoCodeID:           promoCodeID,
		Instructions:          req.Instructions,
		Channel:               req.Channel,
		IdempotencyKey:        req.IdempotencyKey,
		PlacedAt:              &now,
		DeliveryAddress:       deliveryAddress,
		DeliveryLatitude:      deliveryPin(fulfillmentType, dropLat),
		DeliveryLongitude:     deliveryPin(fulfillmentType, dropLng),
		ReservationID:         reservationID,
		Metadata:              withDeliveryQuote(nil, delivery, ""),
	}

	// Hand-over code: the rider's proof of delivery, or the code shown at the counter to collect.
	if needsHandoverCode(fulfillmentType, cartLineMetadata(cart.Items)) {
		order.PODCode = generatePODCode()
	}

	if err := s.createOrderWithRetry(ctx, order); err != nil {
		s.logger.Error("failed to create order", zap.Error(err))
		return nil, err
	}

	// Create order items from cart items
	for _, cartItem := range cart.Items {
		orderItem := &OrderItem{
			OrderID:      order.ID,
			InventorySKU: cartItem.InventorySKU,
			VariantID:    cartItem.VariantID,
			NameSnapshot: cartItem.NameSnapshot,
			Quantity:     cartItem.Quantity,
			UnitPrice:    cartItem.UnitPrice,
			TotalPrice:   cartItem.TotalPrice,
			Notes:        cartItem.Notes,
			Metadata:     cartItem.Metadata,
		}
		if err := s.repo.CreateOrderItem(ctx, orderItem); err != nil {
			s.logger.Error("failed to create order item", zap.Error(err))
		}
	}

	// Record promo redemption
	if promoCodeID != nil {
		if err := s.promoSvc.RecordPromoRedemption(ctx, *promoCodeID, order.ID, req.UserID, discountTotal); err != nil {
			s.logger.Error("failed to record promo redemption", zap.Error(err))
		}
	}

	// Deduct loyalty points if redeemed. Resolve the customer phone so the redeem can be mirrored
	// to pos-api (loyalty source of truth, keyed on phone).
	if loyaltyPointsRedeemed > 0 {
		ci := s.orderContactInfo(ctx, order)
		if err := s.loyaltySvc.RedeemPoints(ctx, req.TenantID, req.UserID, loyaltyPointsRedeemed, &order.ID, "Points redeemed for order "+orderNumber, ci.Phone); err != nil {
			s.logger.Error("failed to deduct loyalty points", zap.Error(err))
		}
	}

	// Mark cart as checked out
	cart.Status = CartStatusCheckedOut
	if err := s.repo.UpdateCart(ctx, cart); err != nil {
		s.logger.Error("failed to mark cart as checked out", zap.Error(err))
	}

	// Create initial order event
	s.createOrderEvent(ctx, order.ID, "order_created", "", string(OrderStatusPending), nil, &req.UserID, "user", "")

	// Keep the customer's consent and link the CRM contact before order.created goes out.
	s.linkCustomer(ctx, order, req.Consent)

	// Publish order.created event to NATS
	s.publishOrderCreated(ctx, order, len(cart.Items))

	// For scheduled orders, publish a scheduling event so logistics can plan ahead
	if order.ScheduledFor != nil {
		s.publishOrderScheduled(ctx, order)
	}

	s.logger.Info("order created",
		zap.String("id", order.ID.String()),
		zap.String("orderNumber", order.OrderNumber),
		zap.String("fulfillmentType", string(fulfillmentType)),
		zap.Float64("grandTotal", order.GrandTotal))

	return order, nil
}

// CreateOrderFromItems creates an order directly from a list of items (convenience endpoint for frontend).
func (s *OrderService) CreateOrderFromItems(ctx context.Context, req CreateOrderFromItemsRequest) (*Order, error) {
	// Enforce active subscription
	if err := s.checkSubscription(ctx, req.TenantID); err != nil {
		return nil, err
	}
	// Enforce the metered daily-order cap (honours opt-in overage server-side).
	if err := s.checkOrderLimit(ctx, req.TenantID); err != nil {
		return nil, err
	}

	if len(req.Items) == 0 {
		return nil, ErrCartEmpty
	}

	// Determine fulfillment type (default to delivery; "schedule" = delivery at a chosen time).
	// Pickup orders support cash-on-pickup (pay at the counter on collection), interpreted via
	// payment_method == "cod" the same way delivery uses cash-on-delivery: a cod/cash pickup order
	// is placed as cod_pending and settled when the order is marked completed (collected).
	fulfillmentType, ftErr := resolveFulfillment(req.FulfillmentType, req.ScheduledFor)
	if ftErr != nil {
		return nil, ftErr
	}

	// Never trust client-submitted unit prices / modifier prices — re-derive every line's
	// authoritative price from the catalog before it's charged or persisted.
	if tenant, tErr := s.repo.GetTenantByID(ctx, req.TenantID); tErr == nil {
		validated, priceErr := s.validateAndPriceItems(ctx, tenant.Slug, req.TenantID, req.Items, req.UserID.String())
		if priceErr != nil {
			return nil, priceErr
		}
		req.Items = validated
	}

	var subtotal float64
	for _, it := range req.Items {
		subtotal += it.TotalPrice
	}

	// Delivery is priced by logistics-api's quote for the pin (areas, geofence, distance rate).
	delivery, dErr := s.priceDelivery(ctx, req.TenantID, req.OutletID, fulfillmentType, req.DeliveryLat, req.DeliveryLng, subtotal)
	if dErr != nil {
		return nil, dErr
	}
	deliveryFee := delivery.Fee
	// Promo codes were accepted by this (items-based) checkout but never applied: the storefront
	// showed the discount and the order charged the full price. Validate the code against the same
	// promo service the cart checkout uses.
	discountTotal := 0.0
	var promoCodeID *uuid.UUID
	if code := strings.TrimSpace(req.PromoCode); code != "" && s.promoSvc != nil {
		result, pErr := s.promoSvc.ValidatePromoCode(ctx, req.TenantID, req.OutletID, code, cartItemsFromInputs(req.Items), &req.UserID)
		if pErr != nil || result == nil || !result.Valid {
			return nil, ErrPromoCodeNotFound
		}
		promoCodeID = result.PromoCodeID
		discountTotal = result.DiscountAmount
		if discountTotal > subtotal {
			discountTotal = subtotal
		}
	}
	fees := s.feeSvc.CalculateFees(ctx, req.TenantID, subtotal, 0, delivery, discountTotal)
	grandTotal := fees.GrandTotal

	// Reserve stock via inventory service (fail fast if stock unavailable)
	var reservationID *uuid.UUID
	if s.inventoryClient != nil {
		var reserveErr error
		reservationID, reserveErr = s.reserveStockForOrderItems(ctx, req.TenantID, uuid.Nil, req.Items, "")
		if reserveErr != nil {
			return nil, reserveErr
		}
	}

	orderNumber, err := s.repo.GenerateOrderNumber(ctx, req.TenantID, req.OutletID)
	if err != nil {
		s.logger.Error("failed to generate order number", zap.Error(err))
		s.releaseReservationOnError(ctx, req.TenantID, reservationID)
		return nil, err
	}

	loyaltyPointsEarned := 0
	if s.loyaltyEarnEnabled(ctx) {
		loyaltyPointsEarned = s.loyaltySvc.CalculatePointsForAmount(grandTotal)
	}
	instructions := orderInstructions(fulfillmentType, req.DeliveryAddress, req.DeliveryNotes)

	paymentMethod, paymentStatus, paymentMeta, pmErr := resolvePaymentMethod(req.PaymentMethod, req.MpesaCode)
	if pmErr != nil {
		s.releaseReservationOnError(ctx, req.TenantID, reservationID)
		return nil, pmErr
	}
	if plErr := s.ensurePayLaterAccepted(ctx, req.TenantID, paymentMethod); plErr != nil {
		s.releaseReservationOnError(ctx, req.TenantID, reservationID)
		return nil, plErr
	}
	if dupErr := s.ensureMpesaCodeUnused(ctx, req.TenantID, paymentMeta); dupErr != nil {
		s.releaseReservationOnError(ctx, req.TenantID, reservationID)
		return nil, dupErr
	}

	now := time.Now()
	order := &Order{
		TenantID:            req.TenantID,
		OutletID:            req.OutletID,
		CustomerID:          &req.UserID,
		CartID:              nil,
		OrderNumber:         orderNumber,
		Status:              OrderStatusPending,
		PaymentStatus:       PaymentStatus(paymentStatus),
		PaymentMethod:       paymentMethod,
		FulfillmentType:     fulfillmentType,
		ScheduledFor:        req.ScheduledFor,
		Currency:            "KES",
		Subtotal:            subtotal,
		DiscountTotal:       discountTotal,
		TaxTotal:            0,
		DeliveryFee:         deliveryFee,
		PackagingFee:        fees.PackagingFee,
		ServiceFee:          fees.ServiceFee,
		SmallOrderFee:       fees.SmallOrderFee,
		GrandTotal:          grandTotal,
		LoyaltyPointsEarned: loyaltyPointsEarned,
		Instructions:        instructions,
		Channel:             req.Channel,
		ReservationID:       reservationID,
		PromoCodeID:         promoCodeID,
		Metadata:            withDeliveryQuote(mergeMetadata(orderNotesMetadata(nil, req.OrderNotes, req.RequestUtensils), paymentMeta), delivery, req.DeliveryPlaceName),
		// DeliveryAddressID was previously never set here even when the checkout request
		// resolved a real saved address -- req.DeliveryLat/Lng were used only transiently
		// for the delivery-fee calc above and then discarded, so the order's own dropoff
		// coordinates could never be recovered again after creation. Every downstream
		// consumer that reads them back via order.DeliveryAddress (publishOrderReady's
		// payload to logistics-api/rider-app, the order/tracking API response, etc.)
		// silently got nothing. See CreateAddressRequestDTO/CustomerAddress for the
		// actual lat/lng source of truth this now lets those reads resolve.
		DeliveryAddressID: req.DeliveryAddressID,
		// The pin the delivery was priced for, saved address or a freshly picked location.
		DeliveryLatitude:  deliveryPin(fulfillmentType, req.DeliveryLat),
		DeliveryLongitude: deliveryPin(fulfillmentType, req.DeliveryLng),
		PlacedAt:          &now,
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	// Hand-over code: the rider's proof of delivery, or the code shown at the counter to collect.
	if needsHandoverCode(fulfillmentType, inputLineMetadata(req.Items)) {
		order.PODCode = generatePODCode()
	}

	if err := s.createOrderWithRetry(ctx, order); err != nil {
		s.logger.Error("failed to create order", zap.Error(err))
		s.releaseReservationOnError(ctx, req.TenantID, reservationID)
		return nil, err
	}

	for _, it := range req.Items {
		orderItem := &OrderItem{
			OrderID:      order.ID,
			InventorySKU: it.InventorySKU,
			VariantID:    variantIDFromMetadata(it.Metadata), // stamped from the catalog in validateAndPriceItems
			NameSnapshot: it.Name,
			Quantity:     it.Quantity,
			UnitPrice:    it.UnitPrice,
			TotalPrice:   it.TotalPrice,
			// Metadata was previously dropped here (unlike the cart-based and guest-checkout
			// paths, which both persist it) — fixed so ticket/service/category/modifier
			// snapshots survive on authenticated items-based checkout too.
			Metadata: withModifiersMetadata(it.Metadata, it.Modifiers),
		}
		if err := s.repo.CreateOrderItem(ctx, orderItem); err != nil {
			s.logger.Error("failed to create order item", zap.Error(err))
		}
	}

	s.createOrderEvent(ctx, order.ID, "order_created", "", string(OrderStatusPending), nil, &req.UserID, "user", "")
	s.linkCustomer(ctx, order, req.Consent)
	s.publishOrderCreated(ctx, order, len(req.Items))

	// For scheduled orders, publish a scheduling event so logistics can plan ahead
	if order.ScheduledFor != nil {
		s.publishOrderScheduled(ctx, order)
	}

	s.autoAcceptCOD(ctx, order)

	s.logger.Info("order created from items",
		zap.String("id", order.ID.String()),
		zap.String("orderNumber", order.OrderNumber),
		zap.String("fulfillmentType", string(fulfillmentType)),
		zap.Float64("grandTotal", order.GrandTotal))

	return order, nil
}

// cartItemsFromInputs adapts items-based checkout lines to the CartItem shape the promo service
// validates against (scope matching by SKU, minimum spend by line totals).
//
// A variant line goes out with the variant SKU, which is the stock SKU pos-api also sees at the
// till. pos-api's apply call takes a single SKU per line, so a promo code scoped to the parent
// SKU does not match a variant line there; scope the code to the variant SKUs or to the category
// (the category snapshot is sent with every line). Storefront deals, priced by
// applyActiveDealDiscount, match the parent SKU as well.
func cartItemsFromInputs(items []CreateOrderItemInput) []CartItem {
	out := make([]CartItem, 0, len(items))
	for _, it := range items {
		out = append(out, CartItem{
			InventorySKU: it.InventorySKU,
			NameSnapshot: it.Name,
			Quantity:     it.Quantity,
			UnitPrice:    it.UnitPrice,
			TotalPrice:   it.TotalPrice,
			Modifiers:    it.Modifiers,
			Metadata:     it.Metadata,
		})
	}
	return out
}

// orderHasBooking reports whether the order contains any event-ticket or service-appointment
// line (flagged by the storefront via per-line metadata is_ticket / is_service). Loads the
// order's items if they aren't already populated.
func (s *OrderService) orderHasBooking(ctx context.Context, order *Order) bool {
	items := order.Items
	if len(items) == 0 {
		if loaded, err := s.repo.ListOrderItems(ctx, order.ID); err == nil {
			items = loaded
			order.Items = loaded
		}
	}
	for _, it := range items {
		if it.Metadata == nil {
			continue
		}
		if b, _ := it.Metadata["is_ticket"].(bool); b {
			return true
		}
		if b, _ := it.Metadata["is_service"].(bool); b {
			return true
		}
	}
	return false
}

// applyBookingDeposit returns the amount payable NOW. For a booking cart (event ticket / service
// appointment) at an outlet with a configured deposit % > 0, that is the deposit
// (money.Round2(grand_total * pct/100)); the remaining balance is collected at the appointment. The
// deposit/balance/full-amount and percent are stamped into order.metadata (and persisted) so the
// storefront can show the split and downstream systems can reconcile. Any error or non-booking /
// zero-deposit case falls through to the full grand total, so deposits never block a checkout.
func (s *OrderService) applyBookingDeposit(ctx context.Context, order *Order) float64 {
	full := order.GrandTotal
	if full <= 0 || !s.orderHasBooking(ctx, order) {
		return full
	}
	pct, err := s.repo.GetOutletBookingDepositPercent(ctx, order.TenantID, order.OutletID)
	if err != nil {
		s.logger.Warn("booking deposit: failed to read outlet deposit percent, charging full",
			zap.String("order_id", order.ID.String()), zap.Error(err))
		return full
	}
	if pct <= 0 || pct >= 100 {
		return full // 0 = pay in full; >=100 is effectively full up front
	}
	deposit := money.Round2(full * float64(pct) / 100.0)
	if deposit <= 0 || deposit >= full {
		return full
	}
	balance := money.Round2(full - deposit)
	if order.Metadata == nil {
		order.Metadata = map[string]interface{}{}
	}
	order.Metadata["deposit_percent"] = pct
	order.Metadata["deposit_amount"] = deposit
	order.Metadata["balance_due"] = balance
	order.Metadata["full_amount"] = full
	if err := s.repo.UpdateOrder(ctx, order); err != nil {
		s.logger.Warn("booking deposit: failed to persist deposit metadata on order",
			zap.String("order_id", order.ID.String()), zap.Error(err))
	}
	s.logger.Info("booking deposit applied",
		zap.String("order_id", order.ID.String()),
		zap.Int("deposit_percent", pct),
		zap.Float64("deposit", deposit),
		zap.Float64("balance_due", balance))
	return deposit
}

// buildCheckoutResult creates a payment intent in treasury and returns a CheckoutResult.
func (s *OrderService) BuildCheckoutResult(ctx context.Context, order *Order, customerEmail, customerPhone string) *CheckoutResult {
	// Build line item breakdown (subtotal + fees + discounts = grand total)
	lineItems := buildOrderLineItems(order)

	// Upsert the buyer into the CRM (single source of truth, per CROSS-SERVICE-DATA-OWNERSHIP.md) and
	// link the order, so the order, the payment intent, and downstream events all carry
	// crm_contact_id. Best-effort and non-fatal — never blocks checkout. Keyed by phone (the CRM's
	// per-tenant unique key); ordering stores only the reference, never customer PII.
	// linkCustomer already tried this when the order was created; this retries a CRM outage.
	s.linkCRMContact(ctx, order, customerEmail, customerPhone)

	// Booking deposits: for event-ticket / service-appointment carts the outlet may collect
	// only a deposit % up front (the balance is settled at the appointment). payableAmount is
	// the deposit when applicable, else the full grand total; deposit_amount/balance_due are
	// stamped into order.metadata for the storefront + downstream reporting.
	payableAmount := s.applyBookingDeposit(ctx, order)

	result := &CheckoutResult{
		OrderID:       order.ID,
		OrderNumber:   order.OrderNumber,
		Amount:        payableAmount,
		Currency:      order.Currency,
		Status:        string(order.Status),
		PaymentMethod: string(order.PaymentMethod),
		LineItems:     lineItems,
	}
	if ch := PaymentChannelOf(order); ch != "" {
		result.PaymentMethod = ch // the storefront shows "we are confirming your M-Pesa payment", no STK push
	}

	// Online-payment orders get a retry window: a declined or abandoned payment leaves the order
	// pending (stock held) until it closes. See payment_retry.go.
	if !isOfflinePayment(order) && payableAmount > 0 && stringMeta(order.Metadata, metaPaymentRetryUntil) == "" {
		base := order.CreatedAt
		if order.PlacedAt != nil {
			base = *order.PlacedAt
		}
		until := base.Add(s.paymentRetryWindow(ctx, order.TenantID)).UTC().Format(time.RFC3339)
		if err := s.stampOrderMetadata(ctx, order, map[string]interface{}{metaPaymentRetryUntil: until}); err != nil {
			s.logger.Warn("could not stamp the payment retry window", zap.String("order_id", order.ID.String()), zap.Error(err))
		}
	}

	// Create payment intent in treasury if the payable amount is non-zero
	if s.treasuryClient != nil && payableAmount > 0 {
		intentID, err := s.createOrderIntent(ctx, order, payableAmount, customerEmail, customerPhone, 1)
		if err != nil {
			s.logger.Warn("failed to create payment intent, order created without it",
				zap.String("order_id", order.ID.String()),
				zap.Error(err))
			result.PaymentError = "Payment gateway unavailable. Please retry or contact support."
		} else {
			result.PaymentIntentID = intentID.String()
			result.InitiateURL = s.initiateURL(order.TenantID, intentID)
		}
	}

	return result
}

// createOrderIntent creates a treasury payment intent for an order and records it on the order
// (payment_intent_id column, metadata intent list). attempt 1 uses the canonical payref; later
// attempts get their own reference so treasury creates a new intent.
func (s *OrderService) createOrderIntent(ctx context.Context, order *Order, amount float64, customerEmail, customerPhone string, attempt int) (uuid.UUID, error) {
	// Pass line items as metadata for treasury invoicing and analytics
	lineItems := buildOrderLineItems(order)
	lineItemsForMeta := make([]map[string]interface{}, 0, len(lineItems))
	for _, li := range lineItems {
		lineItemsForMeta = append(lineItemsForMeta, map[string]interface{}{
			"label":    li.Label,
			"amount":   li.Amount,
			"currency": li.Currency,
		})
	}

	intentReq := treasury.PaymentIntentRequest{
		TenantID:      order.TenantID,
		ReferenceID:   payref.BuildAttempt("ORD", "", order.TenantID, order.ID, attempt),
		ReferenceType: "order",
		OrderID:       order.ID,
		Amount:        amount,
		Currency:      order.Currency,
		PaymentMethod: "pending",
		SourceService: "ordering",
		Description:   fmt.Sprintf("Order %s", order.OrderNumber),
		CustomerEmail: customerEmail,
		CustomerPhone: customerPhone,
		CrmContactId:  order.CrmContactID,
		Metadata: map[string]interface{}{
			"service":        "ordering",
			"entity_id":      order.ID.String(),
			"line_items":     lineItemsForMeta,
			"order_number":   order.OrderNumber,
			"customer_email": customerEmail,
			"customer_phone": customerPhone,
			"attempt":        attempt,
		},
	}

	intentResp, err := s.treasuryClient.CreatePaymentIntent(ctx, intentReq)
	if err != nil {
		return uuid.Nil, err
	}
	intentID := intentResp.ResolvedID()
	// The poller, staff payment prompts and refunds all need to know the intent. It used to live
	// only in the checkout response, so the poller never checked treasury and timed paid orders
	// out on age alone when the success event was missed.
	if err := s.repo.SetOrderPaymentIntent(ctx, order.TenantID, order.ID, intentID); err != nil {
		s.logger.Warn("could not record the payment intent on the order", zap.String("order_id", order.ID.String()), zap.Error(err))
	} else {
		order.PaymentIntentID = &intentID
	}
	if _, err := s.repo.MergeOrderMetadataIf(ctx, order.TenantID, order.ID, func(cur OrderSnapshot) map[string]interface{} {
		return intentRecordPatch(cur.Metadata, intentID)
	}); err != nil {
		s.logger.Warn("could not record the payment intent in metadata", zap.String("order_id", order.ID.String()), zap.Error(err))
	} else {
		order.Metadata = mergeMetadata(order.Metadata, intentRecordPatch(order.Metadata, intentID))
	}
	return intentID, nil
}

// initiateURL is the treasury pay page's public initiate route for an intent. Empty when no
// public treasury URL is configured; the pay page then resolves it itself.
func (s *OrderService) initiateURL(tenantID, intentID uuid.UUID) string {
	base := s.treasuryClient.PublicBaseURL()
	if base == "" {
		return ""
	}
	return fmt.Sprintf("%s/api/v1/pay/%s/intents/%s/initiate", base, tenantID.String(), intentID.String())
}

// buildOrderLineItems constructs a structured fee breakdown from an order's pricing fields.
func buildOrderLineItems(order *Order) []LineItem {
	currency := order.Currency
	var items []LineItem

	// Subtotal (items total before fees/discounts)
	subtotal := order.GrandTotal
	if order.DeliveryFee > 0 {
		subtotal -= order.DeliveryFee
	}
	if order.PackagingFee > 0 {
		subtotal -= order.PackagingFee
	}
	if order.TaxTotal > 0 {
		subtotal -= order.TaxTotal
	}
	if order.DiscountTotal > 0 {
		subtotal += order.DiscountTotal
	}
	if subtotal > 0 {
		items = append(items, LineItem{Label: "Subtotal", Amount: money.Round2(subtotal), Currency: currency})
	}

	if order.DeliveryFee > 0 {
		items = append(items, LineItem{Label: "Delivery Fee", Amount: money.Round2(order.DeliveryFee), Currency: currency})
	}
	if order.PackagingFee > 0 {
		items = append(items, LineItem{Label: "Packaging Fee", Amount: money.Round2(order.PackagingFee), Currency: currency})
	}
	if order.TaxTotal > 0 {
		items = append(items, LineItem{Label: "Tax", Amount: money.Round2(order.TaxTotal), Currency: currency})
	}
	if order.DiscountTotal > 0 {
		items = append(items, LineItem{Label: "Discount", Amount: -money.Round2(order.DiscountTotal), Currency: currency})
	}

	return items
}

// GuestCheckout creates an order for a guest user. It accepts items directly from the
// frontend local cart. If items are provided in the request they are used; otherwise it
// falls back to looking up a backend cart by session (for backwards compatibility).
// Guest orders do not earn loyalty points. A nil UUID is used for CustomerID.
func (s *OrderService) GuestCheckout(ctx context.Context, req GuestCheckoutRequest) (*Order, error) {
	// Determine fulfillment type (default to delivery; "schedule" = delivery at a chosen time).
	// Guest checkout used to ignore the requested time entirely.
	fulfillmentType, ftErr := resolveFulfillment(req.FulfillmentType, req.ScheduledFor)
	if ftErr != nil {
		return nil, ftErr
	}

	// Resolve items: prefer items from request payload, fall back to backend cart
	var orderItems []CreateOrderItemInput
	var cartID *uuid.UUID

	if len(req.Items) > 0 {
		orderItems = req.Items
	} else {
		// Legacy path: look up backend cart by session
		guestCart, err := s.repo.GetActiveCartBySession(ctx, req.TenantID, req.OutletID, req.SessionID)
		if err != nil || guestCart == nil {
			return nil, ErrCartNotFound
		}
		items, err := s.repo.ListCartItems(ctx, guestCart.ID)
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return nil, ErrCartEmpty
		}
		cartID = &guestCart.ID
		for _, ci := range items {
			orderItems = append(orderItems, CreateOrderItemInput{
				InventorySKU: ci.InventorySKU,
				Name:         ci.NameSnapshot,
				Quantity:     ci.Quantity,
				UnitPrice:    ci.UnitPrice,
				TotalPrice:   ci.TotalPrice,
			})
		}
		// Mark cart as checked out
		defer func() {
			guestCart.Status = CartStatusCheckedOut
			if uerr := s.repo.UpdateCart(ctx, guestCart); uerr != nil {
				s.logger.Error("failed to mark guest cart as checked out", zap.Error(uerr))
			}
		}()
	}

	if len(orderItems) == 0 {
		return nil, ErrCartEmpty
	}

	// Never trust client-submitted unit prices / modifier prices — re-derive every line's
	// authoritative price from the catalog before it's charged or persisted.
	if tenant, tErr := s.repo.GetTenantByID(ctx, req.TenantID); tErr == nil {
		// A guest has no user id — the contact phone (falling back to the anonymous cart's
		// session id) is the closest stand-in for "which customer" a per-customer redemption cap
		// should track; an empty key would just exempt every guest from that cap entirely.
		customerKey := req.ContactPhone
		if customerKey == "" {
			customerKey = req.SessionID
		}
		validated, priceErr := s.validateAndPriceItems(ctx, tenant.Slug, req.TenantID, orderItems, customerKey)
		if priceErr != nil {
			return nil, priceErr
		}
		orderItems = validated
	}

	// Calculate totals from items
	var subtotal float64
	for _, it := range orderItems {
		subtotal += it.TotalPrice
	}

	delivery, dErr := s.priceDelivery(ctx, req.TenantID, req.OutletID, fulfillmentType, req.DeliveryLat, req.DeliveryLng, subtotal)
	if dErr != nil {
		return nil, dErr
	}
	deliveryFee := delivery.Fee
	fees := s.feeSvc.CalculateFees(ctx, req.TenantID, subtotal, 0, delivery, 0)
	grandTotal := fees.GrandTotal

	// Generate order number
	orderNumber, err := s.repo.GenerateOrderNumber(ctx, req.TenantID, req.OutletID)
	if err != nil {
		s.logger.Error("failed to generate order number", zap.Error(err))
		return nil, err
	}

	instructions := orderInstructions(fulfillmentType, req.DeliveryAddress, req.DeliveryNotes, req.Instructions)

	// Reserve stock via inventory service
	var reservationID *uuid.UUID
	if s.inventoryClient != nil {
		reservationID, err = s.reserveStockForOrderItems(ctx, req.TenantID, uuid.Nil, orderItems, "")
		if err != nil {
			return nil, err
		}
	}

	// Determine payment method + status from the request (mirrors Checkout/CreateOrderFromItems).
	// Without this, guest orders fell back to the ent default (mpesa) regardless of the
	// customer's selection, so COD / M-Pesa-on-delivery never stuck on the guest path.
	paymentMethod, paymentStatus, paymentMeta, pmErr := resolvePaymentMethod(req.PaymentMethod, req.MpesaCode)
	if pmErr != nil {
		s.releaseReservationOnError(ctx, req.TenantID, reservationID)
		return nil, pmErr
	}
	if plErr := s.ensurePayLaterAccepted(ctx, req.TenantID, paymentMethod); plErr != nil {
		s.releaseReservationOnError(ctx, req.TenantID, reservationID)
		return nil, plErr
	}
	if dupErr := s.ensureMpesaCodeUnused(ctx, req.TenantID, paymentMeta); dupErr != nil {
		s.releaseReservationOnError(ctx, req.TenantID, reservationID)
		return nil, dupErr
	}

	now := time.Now()
	order := &Order{
		TenantID:        req.TenantID,
		OutletID:        req.OutletID,
		CustomerID:      nil, // guest orders have no customer
		CartID:          cartID,
		OrderNumber:     orderNumber,
		Status:          OrderStatusPending,
		PaymentStatus:   paymentStatus,
		PaymentMethod:   paymentMethod,
		FulfillmentType: fulfillmentType,
		ScheduledFor:    req.ScheduledFor,
		Currency:        "KES",
		Subtotal:        subtotal,
		DiscountTotal:   0,
		TaxTotal:        0,
		DeliveryFee:     deliveryFee,
		PackagingFee:    fees.PackagingFee,
		ServiceFee:      fees.ServiceFee,
		SmallOrderFee:   fees.SmallOrderFee,
		GrandTotal:      grandTotal,
		// Guest orders have no CustomerID/CustomerAddress row, so DeliveryAddressID can never
		// resolve dropoff coordinates the way authenticated checkout does — persist the raw
		// lat/lng the client sent (already used transiently above for the delivery-fee zone
		// calc) so publishOrderReady can still hand the rider real coordinates instead of none.
		// Pickup orders keep none (deliveryPin), like the signed-in checkout paths.
		DeliveryLatitude:      deliveryPin(fulfillmentType, req.DeliveryLat),
		DeliveryLongitude:     deliveryPin(fulfillmentType, req.DeliveryLng),
		LoyaltyPointsEarned:   0,
		LoyaltyPointsRedeemed: 0,
		Instructions:          instructions,
		Channel:               req.Channel,
		Source:                "guest",
		ReservationID:         reservationID,
		PlacedAt:              &now,
		CreatedAt:             now,
		UpdatedAt:             now,
		Metadata: orderNotesMetadata(map[string]interface{}{
			"guest":        true,
			"contactName":  req.ContactName,
			"contactEmail": req.ContactEmail,
			"contactPhone": req.ContactPhone,
			"sessionId":    req.SessionID,
		}, req.OrderNotes, req.RequestUtensils),
	}
	order.Metadata = withDeliveryQuote(mergeMetadata(order.Metadata, paymentMeta), delivery, req.DeliveryPlaceName)

	// Hand-over code: the rider's proof of delivery, or the code shown at the counter to collect.
	if needsHandoverCode(fulfillmentType, inputLineMetadata(orderItems)) {
		order.PODCode = generatePODCode()
	}

	if err := s.createOrderWithRetry(ctx, order); err != nil {
		s.logger.Error("failed to create guest order", zap.Error(err))
		s.releaseReservationOnError(ctx, req.TenantID, reservationID)
		return nil, err
	}

	// Create order items
	for _, it := range orderItems {
		orderItem := &OrderItem{
			OrderID:      order.ID,
			InventorySKU: it.InventorySKU,
			VariantID:    variantIDFromMetadata(it.Metadata), // stamped from the catalog in validateAndPriceItems
			NameSnapshot: it.Name,
			Quantity:     it.Quantity,
			UnitPrice:    it.UnitPrice,
			TotalPrice:   it.TotalPrice,
			Metadata:     withModifiersMetadata(it.Metadata, it.Modifiers),
		}
		if err := s.repo.CreateOrderItem(ctx, orderItem); err != nil {
			s.logger.Error("failed to create guest order item", zap.Error(err))
		}
	}

	s.createOrderEvent(ctx, order.ID, "order_created", "", string(OrderStatusPending), nil, nil, "guest", "")
	s.linkCustomer(ctx, order, req.Consent)
	s.publishOrderCreated(ctx, order, len(orderItems))
	if order.ScheduledFor != nil {
		s.publishOrderScheduled(ctx, order)
	}
	s.autoAcceptCOD(ctx, order)

	s.logger.Info("guest order created",
		zap.String("id", order.ID.String()),
		zap.String("orderNumber", order.OrderNumber),
		zap.String("contactName", req.ContactName),
		zap.String("contactEmail", req.ContactEmail),
		zap.String("contactPhone", req.ContactPhone),
		zap.Float64("grandTotal", order.GrandTotal))

	return order, nil
}

// processStockConsumption handles background ingredient deduction from inventory based on recipes.
func (s *OrderService) processStockConsumption(ctx context.Context, order *Order) {
	if s.inventoryClient == nil {
		s.logger.Warn("inventory client not initialized, skipping stock consumption", zap.String("orderID", order.ID.String()))
		return
	}

	// Fetch tenant details for slug
	tenant, err := s.repo.GetTenantByID(ctx, order.TenantID)
	if err != nil {
		s.logger.Error("failed to get tenant for stock consumption", zap.Error(err), zap.String("tenantID", order.TenantID.String()))
		return
	}

	// Inject the tenant into ctx so the inventory S2S client propagates X-Tenant-ID/Slug.
	// This path runs from NATS consumers (e.g. logistics delivery events) on a bare
	// context.Background() with no tenant, which made inventory resolve the wrong tenant
	// ("no default warehouse for tenant") and silently skip stock deduction.
	ctx = httpware.WithTenantSlug(httpware.WithTenantID(ctx, order.TenantID.String()), tenant.Slug)

	// Fetch order items if not loaded
	if len(order.Items) == 0 {
		items, err := s.repo.ListOrderItems(ctx, order.ID)
		if err != nil {
			s.logger.Error("failed to list order items for stock consumption", zap.Error(err), zap.String("orderID", order.ID.String()))
			return
		}
		order.Items = items
	}

	consumptionMap := make(map[string]float64) // SKU -> Quantity

	for _, item := range order.Items {
		// Item already carries its inventory SKU — no need to look up CatalogItem
		sku := item.InventorySKU
		if sku == "" {
			s.logger.Warn("order item missing inventory SKU", zap.String("itemID", item.ID.String()))
			continue
		}

		// Lookup recipe by SKU
		recipe, err := s.inventoryClient.GetRecipeBySKU(ctx, tenant.Slug, sku)
		if err != nil {
			// It's possible some items don't have recipes associated
			s.logger.Debug("no recipe found for catalog item", zap.String("sku", sku))
			continue
		}

		// Calculate ingredient needs: (ingredient.qty / recipe.output_qty) * order_item.qty
		for _, ing := range recipe.Ingredients {
			neededQty := (ing.Quantity / recipe.OutputQty) * float64(item.Quantity)
			consumptionMap[ing.SKU] += neededQty
		}
	}

	if len(consumptionMap) == 0 {
		return
	}

	// Convert map to consumption request items
	consumptionItems := make([]inventory.ConsumptionItem, 0, len(consumptionMap))
	for sku, qty := range consumptionMap {
		consumptionItems = append(consumptionItems, inventory.ConsumptionItem{
			SKU:      sku,
			Quantity: qty,
		})
	}

	req := inventory.ConsumptionRequest{
		TenantID: order.TenantID,
		OrderID:  order.ID,
		Items:    consumptionItems,
		Reason:   "sale",
		// One deduction per order even if a retry or a duplicate finalize reaches inventory.
		IdempotencyKey: "ordering-consume-" + order.ID.String(),
	}

	resp, err := s.inventoryClient.RecordConsumption(ctx, tenant.Slug, req)
	if err != nil {
		s.logger.Error("failed to record stock consumption in inventory service", zap.Error(err), zap.String("orderID", order.ID.String()))
		return
	}

	s.logger.Info("stock consumption recorded successfully",
		zap.String("orderID", order.ID.String()),
		zap.String("consumptionID", resp.ID.String()))
}

// GetOrder retrieves an order by ID.
func (s *OrderService) GetOrder(ctx context.Context, tenantID, orderID uuid.UUID) (*Order, error) {
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return nil, err
	}

	// Load order items
	items, err := s.repo.ListOrderItems(ctx, orderID)
	if err == nil {
		order.Items = items
	}

	// Load events
	events, err := s.repo.ListOrderEvents(ctx, orderID)
	if err == nil {
		order.Events = events
	}

	// Load delivery address
	if order.DeliveryAddressID != nil {
		address, err := s.repo.GetAddress(ctx, tenantID, *order.DeliveryAddressID)
		if err == nil {
			order.DeliveryAddress = address
		}
	}

	// Enrich customer contact info
	s.enrichOrderContact(ctx, order)

	return order, nil
}

// DeleteOrder permanently removes an order and its items/events.
func (s *OrderService) DeleteOrder(ctx context.Context, tenantID, orderID uuid.UUID) error {
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return err
	}
	if !orderDeletable(order) {
		return ErrOrderNotDeletable
	}

	// Release any inventory reservation still held (an unpaid order nobody accepted).
	if order.ReservationID != nil && order.Status == OrderStatusPending {
		go s.releaseOrderReservation(context.WithoutCancel(ctx), order, "order_deleted")
	}

	return s.repo.DeleteOrder(ctx, tenantID, orderID)
}

// orderDeletable reports whether an order can be removed outright. A live order has a POS record,
// kitchen tickets, maybe a rider job and a customer waiting; deleting it would leave all of those
// behind with nothing to close them, so it must be rejected (cancelled) first. Finished orders and
// pending ones never shown to the outlet can go.
func orderDeletable(order *Order) bool {
	if order == nil {
		return false
	}
	switch order.Status {
	case OrderStatusCancelled, OrderStatusRefunded, OrderStatusPaymentTimeout,
		OrderStatusCompleted, OrderStatusDelivered:
		return true
	case OrderStatusPending:
		return !alreadyHandedOff(order) && stringMeta(order.Metadata, metaOutletOfferedAt) == ""
	}
	return false
}

// GetOrderEvents retrieves all lifecycle events for an order.
func (s *OrderService) GetOrderEvents(ctx context.Context, tenantID, orderID uuid.UUID) ([]OrderEvent, error) {
	// Verify order exists and belongs to tenant
	_, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return nil, err
	}
	return s.repo.ListOrderEvents(ctx, orderID)
}

// GetOrderByNumber retrieves an order by order number.
func (s *OrderService) GetOrderByNumber(ctx context.Context, tenantID uuid.UUID, orderNumber string) (*Order, error) {
	return s.repo.GetOrderByNumber(ctx, tenantID, orderNumber)
}

// ListOrders lists orders with filters.
func (s *OrderService) ListOrders(ctx context.Context, filter OrderFilter) ([]Order, int, error) {
	orders, total, err := s.repo.ListOrders(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	for i := range orders {
		s.enrichOrderContact(ctx, &orders[i])
	}
	return orders, total, nil
}

// enrichOrderContact populates CustomerName/Email/Phone on an order from metadata or user lookup.
func (s *OrderService) enrichOrderContact(ctx context.Context, order *Order) {
	ci := s.orderContactInfo(ctx, order)
	order.CustomerName = ci.Name
	order.CustomerEmail = ci.Email
	order.CustomerPhone = ci.Phone
}

// GetCustomerAddress retrieves a customer address by ID (used by checkout to resolve addressId).
func (s *OrderService) GetCustomerAddress(ctx context.Context, tenantID, addressID uuid.UUID) (*CustomerAddress, error) {
	return s.repo.GetAddress(ctx, tenantID, addressID)
}

// GetAnalyticsSummary returns aggregated metrics for the dashboard.
func (s *OrderService) GetAnalyticsSummary(ctx context.Context, tenantID uuid.UUID, dateFrom, dateTo time.Time) (*AnalyticsSummary, error) {
	return s.repo.GetAnalyticsSummary(ctx, tenantID, dateFrom, dateTo)
}

// StatusCounts returns the number of open orders per status for the staff dashboard cards.
func (s *OrderService) StatusCounts(ctx context.Context, tenantID uuid.UUID, outletID *uuid.UUID) (map[string]int, error) {
	return s.repo.StatusCounts(ctx, tenantID, outletID)
}

// finalizeOrder runs the one-time terminal finalization for an order: awarding loyalty points
// and deducting stock. Delivery orders end at "delivered" and pickup or dine-in orders at
// "completed"; planTransition decides when it is owed and UpdateOrderStatus only calls it after
// winning the status write, so it runs once per order.
func (s *OrderService) finalizeOrder(ctx context.Context, tenantID uuid.UUID, order *Order) {
	// Award loyalty points (guests have no CustomerID and are skipped). Resolve the customer phone
	// so the earn can be mirrored to pos-api (loyalty source of truth, keyed on phone).
	if order.CustomerID != nil && order.LoyaltyPointsEarned > 0 {
		ci := s.orderContactInfo(ctx, order)
		if err := s.loyaltySvc.EarnPoints(ctx, tenantID, *order.CustomerID, order.LoyaltyPointsEarned, &order.ID, "Points earned for order "+order.OrderNumber, ci.Phone, ci.Name); err != nil {
			s.logger.Error("failed to award loyalty points", zap.Error(err))
		}
	}
	// Consume (finalize) the inventory reservation so reserved stock is deducted.
	// Use WithoutCancel so the async call keeps the request's tenant/auth context
	// (so inventory's S2S tenant resolution matches the reservation's tenant) while
	// surviving the HTTP request's completion. With a bare context.Background() the
	// tenant was lost → inventory consume resolved the wrong tenant → "reservation
	// not found" → stock was never deducted and reservations leaked.
	finalizeCtx := context.WithoutCancel(ctx)
	// Deduct stock via EXACTLY ONE path. consumeOrderReservation and
	// processStockConsumption each deduct on_hand independently (RecordConsumption does
	// not finalize the reservation), so running both double-deducts. When the order has
	// a reservation (the normal recipe path), consuming it deducts the reserved BOM;
	// otherwise (reservation soft-failed / non-recipe goods) fall back to direct BOM
	// consumption. The previous "run both" only deducted once because the BOM path was
	// a silent no-op from a blank-SKU bug.
	if order.ReservationID != nil {
		go s.consumeOrderReservation(finalizeCtx, order)
	} else {
		go s.processStockConsumption(finalizeCtx, order)
	}
}

// transitionEffects are the one-time effects a status change owes other services. They are
// decided from the order as read (planTransition), and run only by the request whose
// compare-and-set write won (UpdateOrderStatus, CancelOrder).
type transitionEffects struct {
	// markPaid flips a pay-on-collection order to paid as part of the status write.
	markPaid bool
	// settleCOD books the tender taken at the door or counter in treasury.
	settleCOD bool
	// finalize awards loyalty points and consumes the stock reservation.
	finalize bool
	// refund requests a treasury refund for a prepaid order that is being cancelled.
	refund bool
	// release frees the stock reservation of a cancelled order.
	release bool
}

// planTransition decides the effects of moving order to newStatus. Delivery orders end at
// "delivered" and pickup or dine-in orders at "completed"; whichever comes first finalizes the
// order (a delivered order later marked completed is not finalized again). A pay-on-collection
// order is marked paid at that point and settled in treasury, unless the counter already rang it
// through the POS terminal (treasury then holds it as a POS intent and settling again would book
// the sale twice).
func planTransition(order *Order, newStatus OrderStatus) transitionEffects {
	var fx transitionEffects
	if order == nil {
		return fx
	}
	switch newStatus {
	case OrderStatusDelivered, OrderStatusCompleted:
		fx.finalize = order.DeliveredAt == nil && order.CompletedAt == nil
		if order.PaymentMethod == PaymentMethodCOD && order.PaymentStatus != PaymentStatusPaid {
			fx.markPaid = true
			paidAtPOS, _ := order.Metadata[metaPaidAtPOS].(bool)
			fx.settleCOD = !paidAtPOS
		}
	case OrderStatusCancelled:
		fx.refund = order.PaymentStatus == PaymentStatusPaid && order.PaymentMethod != PaymentMethodCOD && order.GrandTotal > 0
		fx.release = order.ReservationID != nil
	}
	return fx
}

// applyTransition sets the new status, its timestamp and (for pay-on-collection) the paid flag on
// the in-memory order before it is written.
func applyTransition(order *Order, newStatus OrderStatus, fx transitionEffects, now time.Time) {
	order.Status = newStatus
	switch newStatus {
	case OrderStatusConfirmed:
		order.ConfirmedAt = &now
	case OrderStatusReady:
		order.ReadyAt = &now
	case OrderStatusDelivered:
		order.DeliveredAt = &now
	case OrderStatusCompleted:
		order.CompletedAt = &now
	case OrderStatusCancelled:
		order.CancelledAt = &now
	}
	if fx.markPaid {
		order.PaymentStatus = PaymentStatusPaid
	}
}

// customerMayCancel reports whether a customer can still cancel their own order. Once the kitchen
// has started (preparing) the food exists and only the outlet decides; before that a cancellation
// is free.
func customerMayCancel(status OrderStatus) bool {
	return status == OrderStatusPending || status == OrderStatusConfirmed
}

// CustomerMayCancel is the exported form of customerMayCancel for handlers.
func CustomerMayCancel(status OrderStatus) bool { return customerMayCancel(status) }

// UpdateOrderStatus transitions an order to a new status.
func (s *OrderService) UpdateOrderStatus(ctx context.Context, tenantID, orderID uuid.UUID, newStatus OrderStatus, actorID *uuid.UUID, actorType, ipAddress string) (*Order, error) {
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return nil, err
	}

	// repo.GetOrder (unlike the OrderService.GetOrder read path) does not hydrate
	// DeliveryAddress. publishOrderReady/publishOrderOutForDelivery/publishOrderDelivered
	// below all guard on order.DeliveryAddress != nil to attach dropoff lat/lng to the
	// logistics/rider event payload — without this, every delivery order that reaches
	// "ready" through this path (which includes every COD order, since COD never goes
	// through the payment-driven confirm path) publishes with no delivery coordinates at
	// all, so the rider app's map/Google-Maps-link has nothing to point at.
	if order.DeliveryAddressID != nil && order.DeliveryAddress == nil {
		if addr, aErr := s.repo.GetAddress(ctx, tenantID, *order.DeliveryAddressID); aErr == nil {
			order.DeliveryAddress = addr
		}
	}

	// Validate transition
	if !s.stateMachine.CanTransition(order.Status, newStatus) {
		return nil, ErrInvalidStatusTransition
	}
	if err := validateFulfilmentTransition(order.FulfillmentType, order.Status, newStatus); err != nil {
		return nil, err
	}
	// Accepting an order whose online payment has not landed would send unpaid food to the kitchen.
	if order.Status == OrderStatusPending && newStatus == OrderStatusConfirmed && !readyForAcceptance(order) {
		return nil, ErrPaymentPending
	}
	// A rejection through the status endpoint is a cancellation: one implementation, so the customer
	// is told, redeemed points come back and the outlet and kitchen hear about it the same way.
	if newStatus == OrderStatusCancelled {
		return s.CancelOrder(ctx, tenantID, orderID, "Order rejected by the outlet", actorID, actorType, ipAddress)
	}

	oldStatus := order.Status
	effects := planTransition(order, newStatus)
	applyTransition(order, newStatus, effects, time.Now())

	// Single winner: the write only lands if the order is still at oldStatus. Every one-time side
	// effect (treasury settlement, loyalty, stock) runs after this, so a redelivered or racing
	// event (logistics publishes task.delivered and task.completed for the same drop-off) can never
	// award points or deduct stock twice.
	applied, err := s.repo.UpdateOrderStatusAtomic(ctx, tenantID, orderID, oldStatus, order)
	if err != nil {
		return nil, err
	}
	if !applied {
		s.logger.Info("order status update lost a concurrent race, skipping duplicate side effects",
			zap.String("id", orderID.String()), zap.String("attempted_status", string(newStatus)))
		return s.repo.GetOrder(ctx, tenantID, orderID)
	}

	if effects.settleCOD {
		method, reference := codSettlement(order)
		s.settleOfflinePayment(ctx, tenantID, order, method, reference)
	}
	if effects.finalize {
		s.finalizeOrder(ctx, tenantID, order)
	}

	// Create order event
	s.createOrderEvent(ctx, order.ID, "status_changed", string(oldStatus), string(newStatus), nil, actorID, actorType, ipAddress)

	// Publish order.status.changed event to NATS
	s.publishOrderStatusChanged(ctx, order, oldStatus, newStatus)

	// A pending->confirmed transition reached through this generic status-update path
	// (staff/admin manual confirm, or any COD order — COD never flips payment_status to
	// "paid" until delivery/collection, so UpdatePaymentStatus's own justConfirmed branch
	// never fires for it) must ALSO emit ordering.order.confirmed, the one event pos-api's
	// ConfirmedOrderConsumer listens for to create the online order's POS/KDS record.
	// Without this, every COD pickup/delivery order was silently invisible to POS staff.
	// ConfirmedOrderConsumer is idempotent on OrderLink.external_order_id, so a duplicate
	// emission from the payment-driven path (which sets status via UpdatePaymentStatusAtomic
	// directly, not through this function) is harmless if it ever overlaps.
	if oldStatus == OrderStatusPending && newStatus == OrderStatusConfirmed {
		s.handOffToOutlet(ctx, order)
	}

	s.logger.Info("order status updated",
		zap.String("id", order.ID.String()),
		zap.String("from", string(oldStatus)),
		zap.String("to", string(newStatus)))

	return order, nil
}

// needsDeliveryCatchUp reports whether a delivery order the rider already has (picked up or
// delivered, as logistics reports) is still at a kitchen status because staff never marked it
// ready. Such an order is caught up to ready before the rider's transition is applied.
func needsDeliveryCatchUp(o *Order) bool {
	if o == nil || !isDeliveryFulfilment(o.FulfillmentType) {
		return false
	}
	return o.Status == OrderStatusConfirmed || o.Status == OrderStatusPreparing
}

// CatchUpDeliveryToReady moves a delivery order the rider already has from confirmed or preparing
// to ready without publishing anything: the kitchen steps are history by then, and replaying them
// would message the customer "preparing" and "ready" after the food left, and would ask logistics
// for a second rider. The step is kept in the order history. Returns the order as it now stands.
// Before this, logistics' picked-up and delivered events were skipped for such orders, so 000014
// (delivered 2026-11-18) stayed "preparing" and the customer never got the delivered notice.
func (s *OrderService) CatchUpDeliveryToReady(ctx context.Context, tenantID, orderID uuid.UUID) (*Order, error) {
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return nil, err
	}
	if !needsDeliveryCatchUp(order) {
		return order, nil
	}
	oldStatus := order.Status
	applyTransition(order, OrderStatusReady, transitionEffects{}, time.Now())
	applied, err := s.repo.UpdateOrderStatusAtomic(ctx, tenantID, orderID, oldStatus, order)
	if err != nil {
		return nil, err
	}
	if !applied {
		return s.repo.GetOrder(ctx, tenantID, orderID)
	}
	s.createOrderEvent(ctx, order.ID, "status_caught_up", string(oldStatus), string(OrderStatusReady),
		map[string]interface{}{"reason": "rider already has the order"}, nil, "system", "")
	s.logger.Info("delivery order caught up to ready from rider progress",
		zap.String("id", order.ID.String()), zap.String("from", string(oldStatus)))
	return order, nil
}

// CancelOrder cancels an order with a reason.
func (s *OrderService) CancelOrder(ctx context.Context, tenantID, orderID uuid.UUID, reason string, actorID *uuid.UUID, actorType, ipAddress string) (*Order, error) {
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return nil, err
	}

	// Check if order can be cancelled
	if !s.stateMachine.CanTransition(order.Status, OrderStatusCancelled) {
		return nil, ErrOrderCannotBeCancelled
	}

	oldStatus := order.Status
	effects := planTransition(order, OrderStatusCancelled)
	applyTransition(order, OrderStatusCancelled, effects, time.Now())
	order.CancellationReason = reason

	// Single winner, as in UpdateOrderStatus: a customer cancel racing the outlet's reject (or the
	// payment poller) must not refund, release or hand back points twice.
	applied, err := s.repo.UpdateOrderStatusAtomic(ctx, tenantID, orderID, oldStatus, order)
	if err != nil {
		return nil, err
	}
	if !applied {
		s.logger.Info("order cancel lost a concurrent status change, skipping duplicate side effects",
			zap.String("id", orderID.String()))
		current, gErr := s.repo.GetOrder(ctx, tenantID, orderID)
		if gErr != nil {
			return nil, gErr
		}
		if current.Status != OrderStatusCancelled {
			return nil, ErrOrderCannotBeCancelled
		}
		return current, nil
	}

	// A prepaid order the outlet rejects (out of stock, closing early) must give the customer's
	// money back, not just stop the kitchen. The outcome is recorded on the order so staff can
	// follow up a failed refund manually.
	if effects.refund {
		s.refundCancelledPrepaidOrder(ctx, order, reason)
		s.recordRefundOutcome(ctx, order)
	}

	// Release inventory reservation if one exists. WithoutCancel keeps the tenant/auth context
	// (see finalizeOrder); a bare context.Background() lost the tenant and the hold leaked.
	if effects.release {
		go s.releaseOrderReservation(context.WithoutCancel(ctx), order, "order_cancelled")
	}

	// Refund loyalty points if they were redeemed. Resolve the customer phone so the refund (an
	// earn) can be mirrored to pos-api (loyalty source of truth, keyed on phone).
	if order.LoyaltyPointsRedeemed > 0 && order.CustomerID != nil {
		ci := s.orderContactInfo(ctx, order)
		if err := s.loyaltySvc.EarnPoints(ctx, tenantID, *order.CustomerID, order.LoyaltyPointsRedeemed, &order.ID, "Points refunded for cancelled order "+order.OrderNumber, ci.Phone, ci.Name); err != nil {
			s.logger.Error("failed to refund loyalty points", zap.Error(err))
		}
	}

	// Create order event
	payload := map[string]interface{}{"reason": reason}
	s.createOrderEvent(ctx, order.ID, "order_cancelled", string(oldStatus), string(OrderStatusCancelled), payload, actorID, actorType, ipAddress)

	// ordering.order.cancelled tells the customer and voids the POS record and its tickets;
	// status.changed keeps every status-driven consumer in step.
	s.publishOrderCancelled(ctx, order, reason, actorType)
	s.publishOrderStatusChanged(ctx, order, oldStatus, OrderStatusCancelled)

	s.logger.Info("order cancelled",
		zap.String("id", order.ID.String()),
		zap.String("reason", reason))

	return order, nil
}

// refundCancelledPrepaidOrder requests a treasury refund for a cancelled order that was already
// paid online (never for COD, which collected nothing). Best-effort: the result is stamped into
// order.metadata (refund_status requested/failed) and payment_status flips to refunded only when
// treasury accepted the refund.
func (s *OrderService) refundCancelledPrepaidOrder(ctx context.Context, order *Order, reason string) {
	if order.PaymentStatus != PaymentStatusPaid || order.PaymentMethod == PaymentMethodCOD || order.GrandTotal <= 0 {
		return
	}
	if order.Metadata == nil {
		order.Metadata = map[string]interface{}{}
	}
	var paymentID uuid.UUID
	if pidStr, ok := order.Metadata["payment_intent_id"].(string); ok {
		paymentID, _ = uuid.Parse(pidStr)
	}
	if paymentID == uuid.Nil && order.PaymentIntentID != nil {
		paymentID = *order.PaymentIntentID
	}
	if s.treasuryClient == nil || paymentID == uuid.Nil {
		order.Metadata["refund_status"] = "manual_required"
		s.logger.Warn("cancelled prepaid order has no payment reference; refund must be done manually",
			zap.String("order_id", order.ID.String()))
		return
	}
	if reason == "" {
		reason = "Order cancelled"
	}
	if _, err := s.treasuryClient.CreateRefund(ctx, treasury.RefundRequest{
		TenantID:       order.TenantID,
		PaymentID:      paymentID,
		Amount:         order.GrandTotal,
		Reason:         reason,
		IdempotencyKey: fmt.Sprintf("refund-%s", order.ID.String()),
	}); err != nil {
		order.Metadata["refund_status"] = "failed"
		s.logger.Error("refund for cancelled prepaid order failed",
			zap.String("order_id", order.ID.String()), zap.Error(err))
		return
	}
	order.Metadata["refund_status"] = "requested"
	order.PaymentStatus = PaymentStatusRefunded
}

// recordRefundOutcome persists what refundCancelledPrepaidOrder decided: the refund_status stamp
// and, when treasury accepted the refund, payment_status refunded.
func (s *OrderService) recordRefundOutcome(ctx context.Context, order *Order) {
	if rs := stringMeta(order.Metadata, "refund_status"); rs != "" {
		if err := s.repo.MergeOrderMetadata(ctx, order.TenantID, order.ID, map[string]interface{}{"refund_status": rs}); err != nil {
			s.logger.Warn("failed to record refund status", zap.String("order_id", order.ID.String()), zap.Error(err))
		}
	}
	if order.PaymentStatus == PaymentStatusRefunded {
		if _, err := s.repo.UpdatePaymentStatusAtomic(ctx, order.TenantID, order.ID, PaymentStatusPaid, order); err != nil {
			s.logger.Warn("failed to record refunded payment status", zap.String("order_id", order.ID.String()), zap.Error(err))
		}
	}
}

// RateOrder submits a customer rating (1-5 stars) for a delivered/completed order.
// RateOrderOpts holds optional rider rating fields for the RateOrder call.
type RateOrderOpts struct {
	RiderRating  *int
	RiderComment string
}

func (s *OrderService) RateOrder(ctx context.Context, tenantID, orderID, customerID uuid.UUID, rating int, comment string, opts ...RateOrderOpts) (*Order, error) {
	if rating < 1 || rating > 5 {
		return nil, ErrInvalidRating
	}

	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return nil, err
	}

	// Only the order owner can rate
	if order.CustomerID == nil || *order.CustomerID != customerID {
		return nil, ErrUnauthorized
	}

	return s.applyRating(ctx, tenantID, order, customerID, rating, comment, opts...)
}

// RateOrderGuest rates an order without an authenticated customer. The caller is
// authorized by possession of the unguessable order UUID (the emailed review link).
func (s *OrderService) RateOrderGuest(ctx context.Context, tenantID, orderID uuid.UUID, rating int, comment string, opts ...RateOrderOpts) (*Order, error) {
	if rating < 1 || rating > 5 {
		return nil, ErrInvalidRating
	}
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return nil, err
	}
	customerID := uuid.Nil
	if order.CustomerID != nil {
		customerID = *order.CustomerID
	}
	return s.applyRating(ctx, tenantID, order, customerID, rating, comment, opts...)
}

// applyRating runs the status/double-rate checks, persists the rating, and fires the outlet
// aggregate update, rated event, and rider-rating side effects. Shared by RateOrder (owner
// checked) and RateOrderGuest (authorized by the order UUID).
func (s *OrderService) applyRating(ctx context.Context, tenantID uuid.UUID, order *Order, customerID uuid.UUID, rating int, comment string, opts ...RateOrderOpts) (*Order, error) {
	// Only delivered or completed orders can be rated
	if order.Status != OrderStatusDelivered && order.Status != OrderStatusCompleted {
		return nil, ErrOrderNotRatable
	}

	// Prevent double-rating
	if order.Rating != nil {
		return nil, ErrAlreadyRated
	}

	now := time.Now()
	order.Rating = &rating
	order.RatingComment = comment
	order.RatedAt = &now

	if err := s.repo.UpdateOrder(ctx, order); err != nil {
		return nil, err
	}

	// Recalculate outlet rating aggregate
	go s.updateOutletRating(context.Background(), order.TenantID, order.OutletID, rating, comment)

	// Publish order.rated event
	if s.eventPublisher != nil {
		evt := events.NewEvent("ordering.order.rated", order.ID, tenantID, map[string]interface{}{
			"order_id":     order.ID.String(),
			"order_number": order.OrderNumber,
			"customer_id":  customerID.String(),
			"outlet_id":    order.OutletID.String(),
			"rating":       rating,
			"comment":      comment,
		})
		_ = s.eventPublisher.Publish(ctx, "ordering.order.rated", evt)
	}

	// Rate the rider via logistics if rider rating was provided and order has a delivery assignment
	if len(opts) > 0 && opts[0].RiderRating != nil && s.logisticsClient != nil {
		riderRating := *opts[0].RiderRating
		if riderRating >= 1 && riderRating <= 5 {
			// The rating goes to the rider of the order's delivery task (the fulfilment module keeps
			// the task id on the order's assignment). It used to send the ORDER id as the task id on
			// a user-only route, so no rider rating ever landed.
			taskID, taskErr := s.repo.LatestLogisticsTaskID(ctx, order.ID)
			if taskErr == nil && taskID != uuid.Nil {
				req := logistics.RateRiderRequest{Rating: riderRating, Comment: opts[0].RiderComment}
				if order.CustomerID != nil {
					req.CustomerUserID = order.CustomerID.String()
				}
				go func() {
					rateCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					if rateErr := s.logisticsClient.RateRider(rateCtx, tenantID, taskID, req); rateErr != nil {
						s.logger.Warn("failed to rate rider via logistics",
							zap.Error(rateErr),
							zap.String("order_id", order.ID.String()))
					}
				}()
			}
		}
	}

	s.logger.Info("order rated",
		zap.String("id", order.ID.String()),
		zap.Int("rating", rating))

	return order, nil
}

// updateOutletRating recalculates and upserts the materialized outlet rating aggregate.
func (s *OrderService) updateOutletRating(ctx context.Context, tenantID, outletID uuid.UUID, newRating int, comment string) {
	existing, err := s.repo.GetOutletRating(ctx, tenantID, outletID)
	if err != nil {
		// Not found — initialize
		existing = &OutletRatingData{
			TenantID: tenantID,
			OutletID: outletID,
		}
	}

	// Increment star bucket
	switch newRating {
	case 5:
		existing.FiveStar++
	case 4:
		existing.FourStar++
	case 3:
		existing.ThreeStar++
	case 2:
		existing.TwoStar++
	case 1:
		existing.OneStar++
	}

	existing.TotalRatings++
	if comment != "" {
		existing.TotalReviews++
	}

	// Recalculate weighted average
	totalStars := float64(existing.FiveStar*5 + existing.FourStar*4 + existing.ThreeStar*3 + existing.TwoStar*2 + existing.OneStar*1)
	existing.AverageRating = totalStars / float64(existing.TotalRatings)

	if err := s.repo.UpsertOutletRating(ctx, existing); err != nil {
		s.logger.Error("failed to upsert outlet rating", zap.Error(err),
			zap.String("outletID", outletID.String()))
	}
}

// GetOutletRating retrieves the materialized rating aggregate for an outlet.
func (s *OrderService) GetOutletRating(ctx context.Context, tenantID, outletID uuid.UUID) (*OutletRatingData, error) {
	return s.repo.GetOutletRating(ctx, tenantID, outletID)
}

// SetOutletBookingDepositPercent sets the outlet's booking deposit % (caller validates 0-100).
func (s *OrderService) SetOutletBookingDepositPercent(ctx context.Context, tenantID, outletID uuid.UUID, percent int) error {
	return s.repo.SetOutletBookingDepositPercent(ctx, tenantID, outletID, percent)
}

// RefundOrder processes a full refund for an order.
// It validates the order status, initiates a refund via treasury-api,
// releases inventory reservations, and publishes an order.refunded event.
func (s *OrderService) RefundOrder(ctx context.Context, req RefundOrderRequest) (*Order, error) {
	order, err := s.repo.GetOrder(ctx, req.TenantID, req.OrderID)
	if err != nil {
		return nil, err
	}

	// Validate order can be refunded (must be delivered or completed)
	if order.Status != OrderStatusDelivered && order.Status != OrderStatusCompleted {
		return nil, ErrOrderNotRefundable
	}

	// Check if already refunded
	if order.PaymentStatus == PaymentStatusRefunded {
		return nil, ErrOrderAlreadyRefunded
	}

	// Validate state machine transition
	if !s.stateMachine.CanTransition(order.Status, OrderStatusRefunded) {
		return nil, ErrOrderNotRefundable
	}

	// Initiate refund via treasury-api if a treasury client is configured
	// and the order has a payment (grand total > 0)
	if s.treasuryClient != nil && order.GrandTotal > 0 {
		// Look up payment intent for this order from metadata or payments module
		// The order stores payment_intent_id in metadata after payment processing
		var paymentID uuid.UUID
		if order.Metadata != nil {
			if pidStr, ok := order.Metadata["payment_intent_id"].(string); ok {
				paymentID, _ = uuid.Parse(pidStr)
			}
		}

		if paymentID != uuid.Nil {
			refundReq := treasury.RefundRequest{
				TenantID:       req.TenantID,
				PaymentID:      paymentID,
				Amount:         order.GrandTotal,
				Reason:         req.Reason,
				IdempotencyKey: fmt.Sprintf("refund-%s", req.OrderID.String()),
			}

			_, refundErr := s.treasuryClient.CreateRefund(ctx, refundReq)
			if refundErr != nil {
				s.logger.Error("failed to create refund via treasury",
					zap.Error(refundErr),
					zap.String("orderID", req.OrderID.String()))
				return nil, fmt.Errorf("%w: %v", ErrRefundFailed, refundErr)
			}
		}
	}

	// Release inventory reservation if one exists
	if order.ReservationID != nil && s.inventoryClient != nil {
		tenant, tenantErr := s.repo.GetTenantByID(ctx, req.TenantID)
		if tenantErr == nil {
			if releaseErr := s.inventoryClient.ReleaseReservation(ctx, tenant.Slug, *order.ReservationID, "order_refunded"); releaseErr != nil {
				s.logger.Warn("failed to release reservation on refund",
					zap.Error(releaseErr),
					zap.String("reservationID", order.ReservationID.String()))
			}
		}
	}

	// Update order status
	oldStatus := order.Status
	now := time.Now()
	order.Status = OrderStatusRefunded
	order.PaymentStatus = PaymentStatusRefunded
	order.CancellationReason = req.Reason
	order.CancelledAt = &now

	if err := s.repo.UpdateOrder(ctx, order); err != nil {
		return nil, fmt.Errorf("failed to update order status to refunded: %w", err)
	}

	// Create order event
	payload := map[string]interface{}{
		"reason": req.Reason,
	}
	actorType := "staff"
	s.createOrderEvent(ctx, order.ID, "order_refunded", string(oldStatus), string(OrderStatusRefunded), payload, req.ActorID, actorType, "")

	// Publish order.refunded event to NATS
	s.publishOrderRefunded(ctx, order, req.Reason)

	// Publish status change event
	s.publishOrderStatusChanged(ctx, order, oldStatus, OrderStatusRefunded)

	s.logger.Info("order refunded",
		zap.String("id", order.ID.String()),
		zap.String("orderNumber", order.OrderNumber),
		zap.String("reason", req.Reason),
		zap.Float64("grandTotal", order.GrandTotal))

	return order, nil
}

// publishOrderRefunded publishes an order.refunded event to NATS.
func (s *OrderService) publishOrderRefunded(ctx context.Context, order *Order, reason string) {
	if s.eventPublisher == nil {
		return
	}

	ci := s.orderContactInfo(ctx, order)
	ctx = events.WithCRMContact(ctx, order.CrmContactID)
	data := events.OrderRefundedData{
		OrderID:       order.ID,
		OrderNumber:   order.OrderNumber,
		CustomerID:    customerIDValue(order.CustomerID),
		CustomerEmail: ci.Email,
		CustomerName:  ci.Name,
		CustomerPhone: ci.Phone,
		TotalAmount:   order.GrandTotal,
		Currency:      order.Currency,
		Reason:        reason,
		RefundedAt:    time.Now(),
	}

	if err := s.eventPublisher.PublishOrderRefunded(ctx, order.TenantID, data); err != nil {
		s.logger.Error("failed to publish order.refunded event",
			zap.Error(err),
			zap.String("order_id", order.ID.String()))
	}
}

func toFloat64(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

// UpdatePaymentStatus updates the payment status of an order.
//
// The read-decide-write sequence below is guarded by UpdatePaymentStatusAtomic, which constrains
// its write to WHERE payment_status = oldStatus (the value just read) and reports whether it
// actually applied. This closes a real race: this function has MULTIPLE legitimate concurrent
// callers for the same order (the treasury.payment.succeeded NATS consumer, the payment-status
// HTTP poller fallback, and a COD/webhook path — see TreasuryPaymentConsumer's own doc comment,
// which already claimed re-confirmation was "safe" without anything actually enforcing it). Two
// of those racing for the same order could both read payment_status=pending, both decide
// justConfirmed=true and oldStatus!=paid, and both go on to publish order.payment_confirmed /
// order.confirmed — double fulfillment (e.g. two KDS tickets, two event tickets issued) even
// though the underlying payment itself only happened once. If the atomic update reports it did
// NOT apply, another request already won this exact transition, so this call skips the one-time
// side effects entirely rather than re-running them.
func (s *OrderService) UpdatePaymentStatus(ctx context.Context, tenantID, orderID uuid.UUID, newStatus PaymentStatus, payload map[string]interface{}) (*Order, error) {
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return nil, err
	}

	oldStatus := order.PaymentStatus
	if oldStatus == newStatus {
		// Already in this state (a redelivered treasury event, the poller and the webhook all
		// confirming the same payment). The CAS below would still match, so without this a
		// repeat call re-ran the side effects (duplicate order event, re-offer to the outlet).
		return order, nil
	}
	order.PaymentStatus = newStatus

	// Confirm the order on successful payment only when the tenant accepts orders automatically.
	// With manual acceptance (the default) the paid order stays pending and is offered to the
	// outlet below; it is confirmed when staff accept it.
	justConfirmed := false
	autoAccept := s.autoAcceptEnabled(ctx, tenantID)
	if newStatus == PaymentStatusPaid && order.Status == OrderStatusPending && autoAccept {
		now := time.Now()
		order.Status = OrderStatusConfirmed
		order.ConfirmedAt = &now
		justConfirmed = true
	}

	applied, err := s.repo.UpdatePaymentStatusAtomic(ctx, tenantID, orderID, oldStatus, order)
	if err != nil {
		return nil, err
	}
	if !applied {
		// Another concurrent/racing call already transitioned payment_status away from oldStatus —
		// re-fetch the current state and return it without re-running event publishing below.
		s.logger.Info("payment status already transitioned by a concurrent request — skipping duplicate side effects",
			zap.String("id", orderID.String()), zap.String("attempted_status", string(newStatus)))
		return s.repo.GetOrder(ctx, tenantID, orderID)
	}

	// Create order event
	s.createOrderEvent(ctx, order.ID, "payment_"+string(newStatus), string(oldStatus), string(newStatus), payload, nil, "system", "")

	// On the transition INTO paid, emit order.payment_confirmed with line items so downstream
	// services (e.g. inventory ticket issuance for event orders) can react. Guard on the status
	// change so re-confirmation (COD + webhook both calling this) does not double-emit and cause
	// duplicate ticket issuance. Best-effort; never blocks payment.
	// Also skip terminal orders: a late payment landing on a cancelled/timed-out/refunded order must
	// NOT trigger fulfillment (e.g. issue a ticket for an order the customer no longer holds) — that
	// is an orphaned payment requiring reconciliation/refund, not fulfillment.
	terminal := order.Status == OrderStatusCancelled || order.Status == OrderStatusRefunded || order.Status == OrderStatusPaymentTimeout
	if newStatus == PaymentStatusPaid && oldStatus != PaymentStatusPaid && !terminal {
		s.publishPaymentConfirmed(ctx, order)
	} else if newStatus == PaymentStatusPaid && oldStatus != PaymentStatusPaid && terminal {
		s.logger.Warn("payment landed on a terminal order — not fulfilling; needs reconciliation",
			zap.String("order_id", order.ID.String()), zap.String("order_status", string(order.Status)))
	}

	// On the payment-driven confirmation of a pickup/delivery order, emit ordering.order.confirmed
	// carrying the line items so downstream services (pos-api KDS handoff, etc.) can react. Scheduled
	// and ticket-only (dine_in) fulfilment are intentionally skipped per the cross-service contract.
	// Best-effort — never blocks checkout/payment.
	if justConfirmed && !terminal {
		s.handOffToOutlet(ctx, order)
	} else if newStatus == PaymentStatusPaid && order.Status == OrderStatusPending && !terminal {
		// Manual acceptance: the outlet sees the paid order and accepts or rejects it.
		s.offerToOutlet(ctx, order)
	}

	s.logger.Info("order payment status updated",
		zap.String("id", order.ID.String()),
		zap.String("paymentStatus", string(newStatus)))

	return order, nil
}

// publishPaymentConfirmed emits order.payment_confirmed carrying the paid line items (incl. metadata).
func (s *OrderService) publishPaymentConfirmed(ctx context.Context, order *Order) {
	if s.eventPublisher == nil || order == nil {
		return
	}
	// Ensure buyer contact is populated. Guest orders store it in metadata (contactEmail/contactName);
	// the transient CustomerEmail/Name fields are only filled by enrichOrderContact. Without this the
	// payment_confirmed event — and therefore the issued ticket — carries an empty buyer_email, so no
	// ticket email can be sent to the purchaser.
	if order.CustomerEmail == "" || order.CustomerName == "" {
		s.enrichOrderContact(ctx, order)
	}
	items := order.Items
	if len(items) == 0 {
		if loaded, err := s.repo.ListOrderItems(ctx, order.ID); err == nil {
			items = loaded
		}
	}
	lines := make([]events.OrderPaymentConfirmedLine, 0, len(items))
	for _, it := range items {
		lines = append(lines, events.OrderPaymentConfirmedLine{
			SKU:       it.InventorySKU,
			Name:      it.NameSnapshot,
			Quantity:  it.Quantity,
			UnitPrice: it.UnitPrice,
			Metadata:  it.Metadata,
		})
	}
	customerID := ""
	if order.CustomerID != nil {
		customerID = order.CustomerID.String()
	}
	if err := s.eventPublisher.PublishOrderPaymentConfirmed(ctx, order.TenantID, events.OrderPaymentConfirmedData{
		OrderID:       order.ID,
		OrderNumber:   order.OrderNumber,
		CustomerID:    customerID,
		CustomerEmail: order.CustomerEmail,
		CustomerName:  order.CustomerName,
		Currency:      order.Currency,
		Lines:         lines,
	}); err != nil {
		s.logger.Warn("publish order.payment_confirmed failed", zap.String("order_id", order.ID.String()), zap.Error(err))
	}
}

// publishOrderConfirmed emits ordering.order.confirmed: the hand-off that makes pos-api create the
// outlet's POS record (KDS tickets, kitchen chits, pickup queue entry) or, for service lines, a
// calendar appointment. Everything the outlet needs to prepare and hand the order over travels on
// the event: each line's category (station routing), modifiers and notes, the booking fields of a
// service line, whether the customer already paid online or pays on collection/delivery (and the
// amount to collect), the delivery destination and, for a scheduled order, the promised time.
// Best-effort; never blocks payment.
func (s *OrderService) publishOrderConfirmed(ctx context.Context, order *Order) {
	s.publishOutletHandoff(ctx, order, false)
}

// deliveryAddressText is the drop-off address as one line (empty unless the order is delivered):
// the saved address with its rider notes, or for a guest the address they typed at checkout.
func (s *OrderService) deliveryAddressText(ctx context.Context, order *Order) string {
	if order == nil || !isDeliveryFulfilment(order.FulfillmentType) {
		return ""
	}
	if order.DeliveryAddress == nil && order.DeliveryAddressID != nil {
		if addr, aErr := s.repo.GetAddress(ctx, order.TenantID, *order.DeliveryAddressID); aErr == nil {
			order.DeliveryAddress = addr
		}
	}
	if order.DeliveryAddress == nil {
		// Guest delivery: GuestCheckout stores the typed address (plus rider notes) here.
		return strings.TrimSpace(order.Instructions)
	}
	text := strings.TrimSpace(strings.Join([]string{
		order.DeliveryAddress.AddressLine1, order.DeliveryAddress.AddressLine2, order.DeliveryAddress.City,
	}, " "))
	if order.DeliveryAddress.Instructions != "" {
		text += " (" + order.DeliveryAddress.Instructions + ")"
	}
	return text
}

// publishOutletHandoff builds the outlet payload and publishes it as ordering.order.confirmed, or,
// when awaitingAcceptance, as ordering.order.awaiting_acceptance (the outlet must accept first).
func (s *OrderService) publishOutletHandoff(ctx context.Context, order *Order, awaitingAcceptance bool) {
	if s.eventPublisher == nil || order == nil {
		return
	}
	ci := s.orderContactInfo(ctx, order)
	ctx = events.WithCRMContact(ctx, order.CrmContactID)
	if len(order.Items) == 0 {
		if items, lErr := s.repo.ListOrderItems(ctx, order.ID); lErr == nil {
			order.Items = items
		}
	}
	items := make([]map[string]interface{}, 0, len(order.Items))
	for _, it := range order.Items {
		items = append(items, outletLinePayload(it))
	}

	deliveryAddress := s.deliveryAddressText(ctx, order)

	tenantSlug := httpware.GetTenantSlug(ctx)
	if tenantSlug == "" {
		if tenant, tErr := s.repo.GetTenantByID(ctx, order.TenantID); tErr == nil && tenant != nil {
			tenantSlug = tenant.Slug
		}
	}

	fulfillment := order.FulfillmentType
	if fulfillment == FulfillmentTypeScheduled {
		fulfillment = FulfillmentTypeDelivery // legacy rows: "scheduled" was always a delivery
	}
	publish := s.eventPublisher.PublishOrderConfirmed
	if awaitingAcceptance {
		publish = s.eventPublisher.PublishOrderAwaitingAcceptance
	}
	if err := publish(ctx, order.TenantID, events.OrderConfirmedData{
		OrderID:         order.ID,
		OrderNumber:     order.OrderNumber,
		OutletID:        order.OutletID,
		FulfillmentType: string(fulfillment),
		CustomerName:    ci.Name,
		CustomerEmail:   ci.Email,
		CustomerPhone:   ci.Phone,
		Items:           items,
		PaymentMethod:   string(order.PaymentMethod),
		PaymentStatus:   string(order.PaymentStatus),
		GrandTotal:      order.GrandTotal,
		DeliveryFee:     order.DeliveryFee,
		DiscountTotal:   order.DiscountTotal,
		Currency:        order.Currency,
		Instructions:    outletNotes(order),
		DeliveryAddress: deliveryAddress,
		ScheduledFor:    order.ScheduledFor,
		TenantSlug:      tenantSlug,
		PaymentChannel:  PaymentChannelOf(order),
		MpesaCode:       stringMeta(order.Metadata, metaMpesaCode),
		CollectionCode:  collectionCode(order),
	}); err != nil {
		s.logger.Warn("publish outlet hand-off failed",
			zap.String("order_id", order.ID.String()), zap.Bool("awaiting_acceptance", awaitingAcceptance), zap.Error(err))
	}
}

// outletLineMetadataKeys are the per-line metadata keys the outlet acts on: booking fields for
// service/ticket lines and the catalog snapshot stamped at checkout. For a variant line the
// line sku is the variant SKU and the name its display name ("T-shirt, Red / M"); the variant_*
// keys and parent_sku let pos-api tickets and the KDS show the size and colour and group by product.
var outletLineMetadataKeys = []string{
	"is_service", "is_ticket", "appointment_date", "appointment_time", "staff_id",
	"duration_minutes", "inventory_item_id", "item_type", "deposit_percent",
	metaVariantID, metaVariantSKU, metaVariantName, metaVariantAttributes, metaParentSKU,
}

// outletLinePayload renders one order line for the outlet hand-off event.
func outletLinePayload(it OrderItem) map[string]interface{} {
	line := map[string]interface{}{
		"sku":         it.InventorySKU,
		"name":        it.NameSnapshot,
		"quantity":    it.Quantity,
		"unit_price":  it.UnitPrice,
		"total_price": it.TotalPrice,
	}
	if it.Notes != "" {
		line["notes"] = it.Notes
	}
	if it.Metadata == nil {
		return line
	}
	if cat, _ := it.Metadata["category"].(string); cat != "" {
		line["category"] = cat
	}
	if n, _ := it.Metadata["notes"].(string); n != "" && it.Notes == "" {
		line["notes"] = n
	}
	if mods, ok := it.Metadata["modifiers"]; ok {
		line["modifiers"] = mods
	}
	meta := map[string]interface{}{}
	for _, k := range outletLineMetadataKeys {
		if v, ok := it.Metadata[k]; ok {
			meta[k] = v
		}
	}
	if len(meta) > 0 {
		line["metadata"] = meta
	}
	return line
}

// PayWithWallet debits the user's wallet via treasury S2S and marks the order as paid.
func (s *OrderService) PayWithWallet(ctx context.Context, tenantID, orderID, userID uuid.UUID) (*Order, error) {
	if s.treasuryClient == nil {
		return nil, fmt.Errorf("treasury client not configured")
	}
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return nil, err
	}
	if order.PaymentStatus == PaymentStatusPaid {
		return order, nil // idempotent
	}
	if order.GrandTotal <= 0 {
		return nil, fmt.Errorf("order has no payable amount")
	}
	_, err = s.treasuryClient.DebitUserWallet(ctx, tenantID, userID, order.GrandTotal,
		"order_"+orderID.String(), "Payment for order "+order.OrderNumber)
	if err != nil {
		return nil, fmt.Errorf("wallet debit failed: %w", err)
	}
	return s.UpdatePaymentStatus(ctx, tenantID, orderID, PaymentStatusPaid, map[string]interface{}{
		"payment_method": "wallet",
		"user_id":        userID.String(),
	})
}

// InitiateOrderPaymentInput parameterizes a staff/rider-triggered payment initiation for an order.
type InitiateOrderPaymentInput struct {
	TenantID      uuid.UUID
	OrderID       uuid.UUID
	PaymentMethod string // optional; defaults to "paystack" (primary gateway, supports all M-Pesa rails + card)
	PhoneNumber   string // optional override; defaults to the order's customer phone
}

// InitiateOrderPayment lets a rider/staff member trigger payment on an existing order's payment
// intent (e.g. prompt the customer for an M-Pesa STK push at delivery). It reuses treasury's
// public per-intent initiate primitive via the S2S-configured treasury client, so the public
// route is never exposed to staff clients directly. It resolves the phone (override → customer
// phone → delivery contact phone) and defaults the method to mpesa.
func (s *OrderService) InitiateOrderPayment(ctx context.Context, in InitiateOrderPaymentInput) (*treasury.InitiateIntentPaymentResponse, error) {
	if s.treasuryClient == nil {
		return nil, ErrTreasuryNotConfigured
	}

	order, err := s.repo.GetOrder(ctx, in.TenantID, in.OrderID)
	if err != nil {
		return nil, err
	}
	if order.PaymentIntentID == nil || *order.PaymentIntentID == uuid.Nil {
		return nil, ErrNoPaymentIntent
	}

	paymentMethod := in.PaymentMethod
	if paymentMethod == "" {
		// Paystack is the primary gateway and supports all M-Pesa rails (STK push,
		// paybill, till) plus card, so it's the sensible default for a rider-triggered prompt.
		paymentMethod = string(PaymentMethodPaystack)
	}

	phone := in.PhoneNumber
	if phone == "" {
		phone = order.CustomerPhone
	}
	if phone == "" && order.DeliveryAddress != nil {
		phone = order.DeliveryAddress.ContactPhone
	}

	resp, err := s.treasuryClient.InitiateIntentPayment(ctx, in.TenantID, order.PaymentIntentID.String(), paymentMethod, phone)
	if err != nil {
		s.logger.Warn("treasury initiate intent payment failed",
			zap.String("order_id", in.OrderID.String()),
			zap.String("intent_id", order.PaymentIntentID.String()),
			zap.Error(err))
		return nil, fmt.Errorf("%w: %v", ErrPaymentInitiateFailed, err)
	}
	return resp, nil
}

// createOrderEvent creates an order event record.
func (s *OrderService) createOrderEvent(ctx context.Context, orderID uuid.UUID, eventType, fromStatus, toStatus string, payload map[string]interface{}, actorID *uuid.UUID, actorType, ipAddress string) {
	event := &OrderEvent{
		OrderID:     orderID,
		EventType:   eventType,
		FromStatus:  fromStatus,
		ToStatus:    toStatus,
		Payload:     payload,
		ActorUserID: actorID,
		ActorType:   actorType,
		IPAddress:   ipAddress,
		OccurredAt:  time.Now(),
	}

	if err := s.repo.CreateOrderEvent(ctx, event); err != nil {
		s.logger.Error("failed to create order event", zap.Error(err))
	}
}

// --- Inventory Reservation Helpers ---

// withModifiersMetadata returns a copy of metadata with the selected modifiers snapshotted
// under the "modifiers" key (never mutates the caller's map), so the order line's existing
// generic metadata JSON column carries the customer's selections through to order-detail/
// receipt display with no schema change. No-op (returns metadata unchanged) when there are no
// modifiers to add.
func withModifiersMetadata(metadata map[string]interface{}, modifiers []CartItemModifier) map[string]interface{} {
	if len(modifiers) == 0 {
		return metadata
	}
	out := make(map[string]interface{}, len(metadata)+1)
	for k, v := range metadata {
		out[k] = v
	}
	snapshot := make([]map[string]interface{}, 0, len(modifiers))
	for _, m := range modifiers {
		snapshot = append(snapshot, map[string]interface{}{
			"group_id":         m.GroupID.String(),
			"group_name":       m.GroupName,
			"option_id":        m.OptionID.String(),
			"option_name":      m.OptionName,
			"price_adjustment": m.PriceAdjustment,
		})
	}
	out["modifiers"] = snapshot
	return out
}

// modifierLinesForCartItem maps a cart line's selected modifier options to the inventory
// reservation/consumption modifier contract. Each option carries its inventory modifier-option
// id (OptionID); inventory resolves it to the consumable SKU and explodes/deducts it. This is
// how ordering sales deduct modifier stock (e.g. "Extra Cheese") the same way POS sales do.
func modifierLinesForCartItem(ci CartItem) []inventory.ModifierLine {
	if len(ci.Modifiers) == 0 {
		return nil
	}
	lines := make([]inventory.ModifierLine, 0, len(ci.Modifiers))
	for _, m := range ci.Modifiers {
		if m.OptionID == uuid.Nil {
			continue
		}
		lines = append(lines, inventory.ModifierLine{
			InventoryModifierOptionID: m.OptionID.String(),
			Quantity:                  1, // one application per sold unit; inventory scales by line qty
		})
	}
	return lines
}

// reserveStockForItems checks availability and creates an inventory reservation
// for a set of cart items (or order items). Returns the reservation ID on success,
// or a wrapped ErrStockNotAvailable on failure.
func (s *OrderService) reserveStockForItems(ctx context.Context, tenantID, orderID uuid.UUID, items []CartItem, idempotencyKey string) (*uuid.UUID, error) {
	tenant, err := s.repo.GetTenantByID(ctx, tenantID)
	if err != nil {
		s.logger.Warn("failed to get tenant for inventory reservation, skipping", zap.Error(err))
		return nil, nil
	}

	reservationItems := make([]inventory.ReservationItem, 0, len(items))
	var ticketLines []CartItem
	for _, ci := range items {
		if ci.InventorySKU == "" {
			continue
		}
		// Event tickets are NOT inventory stock — capacity is enforced at issuance time, not via a
		// stock reservation. Skip them here so a SERVICE event item (0 inventory balance) never 409s,
		// but collect them for a soft capacity pre-check below.
		if isTicketItem(ci.Metadata) {
			ticketLines = append(ticketLines, ci)
			continue
		}
		reservationItems = append(reservationItems, inventory.ReservationItem{
			SKU:       ci.InventorySKU,
			Quantity:  ci.Quantity,
			Modifiers: modifierLinesForCartItem(ci),
		})
	}
	// Soft pre-check ticket capacity so a buyer isn't charged for a sold-out event. Best-effort:
	// never blocks when inventory is unreachable (final capacity is still enforced at issuance).
	if len(ticketLines) > 0 {
		if err := s.checkTicketCapacity(ctx, tenant.Slug, ticketLines); err != nil {
			return nil, err
		}
	}
	if len(reservationItems) == 0 {
		return nil, nil
	}

	// Check bulk availability as an advisory signal — catalog isAvailable is the authoritative
	// source of truth for ordering. Inventory stock levels may lag or use BOM expansion
	// (raw materials) that the ordering layer doesn't control. Log warnings but never block.
	skus := make([]string, len(reservationItems))
	for i, ri := range reservationItems {
		skus[i] = ri.SKU
	}
	availabilities, bulkErr := s.inventoryClient.CheckBulkAvailability(ctx, tenant.Slug, skus)
	if bulkErr == nil {
		availMap := make(map[string]float64, len(availabilities))
		for _, a := range availabilities {
			availMap[a.SKU] = a.Available
		}
		var unavailable []string
		for _, ri := range reservationItems {
			avail, found := availMap[ri.SKU]
			if !found || avail < float64(ri.Quantity) {
				unavailable = append(unavailable, ri.SKU)
			}
		}
		if len(unavailable) > 0 {
			s.logger.Warn("inventory reports low/unknown stock for items (catalog availability is authoritative)",
				zap.Strings("skus", unavailable),
				zap.String("tenantID", tenantID.String()))
			// Do not block — catalog override isAvailable controls customer-facing availability
		}
	}

	// Use the provided orderID, or generate a placeholder if not yet known
	resOrderID := orderID
	if resOrderID == uuid.Nil {
		resOrderID = uuid.New()
	}

	reserveReq := inventory.ReservationRequest{
		TenantID:       tenantID,
		OrderID:        resOrderID,
		Items:          reservationItems,
		IdempotencyKey: idempotencyKey,
	}
	reservation, reserveErr := s.inventoryClient.CreateReservation(ctx, tenant.Slug, reserveReq)
	if reserveErr != nil {
		// Soft failure: BOM expansion or stock shortfall in inventory-api should not block
		// order creation. The catalog override isAvailable flag is the customer-facing gate.
		s.logger.Warn("stock reservation failed, proceeding without reservation",
			zap.Error(reserveErr),
			zap.String("tenantID", tenantID.String()))
		return nil, nil
	}

	// Manual-only availability (the platform default): inventory held every line in full and
	// the tenant has chosen to sell into negative stock, so never reject for a shortfall.
	if reservation.OversellAllowed {
		return &reservation.ID, nil
	}

	// Check for partial reservations (tenants that auto-hide on stock-out only). The catalog
	// override isAvailable flag, driven by inventory's per-outlet stock.out cascade, is the
	// primary gate that hides sold-out items, so this order-time block only fires in the
	// narrow race where an ingredient depletes between add-to-cart and checkout.
	for _, ri := range reservation.Items {
		if !ri.IsFullyReserved {
			s.logger.Warn("partial reservation detected, releasing",
				zap.String("sku", ri.SKU),
				zap.Float64("requested", ri.RequestedQty),
				zap.Float64("reserved", ri.ReservedQty))
			_ = s.inventoryClient.ReleaseReservation(ctx, tenant.Slug, reservation.ID, "partial_reservation_rejected")
			return nil, fmt.Errorf("%w: item %s only has %g available (requested %g)",
				ErrStockNotAvailable, ri.SKU, ri.AvailableQty, ri.RequestedQty)
		}
	}

	return &reservation.ID, nil
}

// reserveStockForOrderItems is a convenience wrapper that converts OrderItems
// to the CartItem shape expected by reserveStockForItems.
func (s *OrderService) reserveStockForOrderItems(ctx context.Context, tenantID, orderID uuid.UUID, items []CreateOrderItemInput, idempotencyKey string) (*uuid.UUID, error) {
	cartItems := make([]CartItem, 0, len(items))
	for _, it := range items {
		if it.InventorySKU != "" {
			cartItems = append(cartItems, CartItem{
				InventorySKU: it.InventorySKU,
				Quantity:     it.Quantity,
				Metadata:     it.Metadata, // preserve so ticket lines can be excluded from reservation
				Modifiers:    it.Modifiers,
			})
		}
	}
	return s.reserveStockForItems(ctx, tenantID, orderID, cartItems, idempotencyKey)
}

// createOrderWithRetry inserts an order, regenerating the order number and retrying on a
// unique-violation. Combined with the per-tenant unique index + gap-safe generator, this makes
// order-number assignment race-safe under concurrent checkouts.
func (s *OrderService) createOrderWithRetry(ctx context.Context, order *Order) error {
	const maxAttempts = 5
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err = s.repo.CreateOrder(ctx, order); err == nil {
			return nil
		}
		if !isOrderNumberConflict(err) {
			return err
		}
		num, gerr := s.repo.GenerateOrderNumber(ctx, order.TenantID, order.OutletID)
		if gerr != nil {
			return err
		}
		order.OrderNumber = num
	}
	return err
}

// isOrderNumberConflict reports whether err is a duplicate order_number unique-constraint violation.
func isOrderNumberConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "order_number") &&
		(strings.Contains(msg, "duplicate") || strings.Contains(msg, "unique") || strings.Contains(msg, "23505"))
}

// isTicketItem reports whether a line is an event ticket (capacity-gated at issuance, not
// inventory-stocked) based on the cart metadata flag set by the public event page.
func isTicketItem(meta map[string]interface{}) bool {
	if meta == nil {
		return false
	}
	v, ok := meta["is_ticket"].(bool)
	return ok && v
}

// checkTicketCapacity soft-validates event-ticket availability against live event capacity
// (per-tier when a tier is selected). Best-effort: returns nil when inventory is unreachable so
// it never blocks checkout; returns ErrStockNotAvailable only when capacity is known to be short.
func (s *OrderService) checkTicketCapacity(ctx context.Context, tenantSlug string, lines []CartItem) error {
	if s.inventoryClient == nil {
		return nil
	}
	for _, ci := range lines {
		eventID, _ := ci.Metadata["event_item_id"].(string)
		if eventID == "" {
			continue
		}
		av, err := s.inventoryClient.GetEventAvailability(ctx, tenantSlug, eventID)
		if err != nil || av == nil {
			s.logger.Warn("ticket availability pre-check skipped (inventory unavailable)",
				zap.String("event_item_id", eventID), zap.Error(err))
			continue
		}
		remaining := av.Remaining
		if tierID, _ := ci.Metadata["tier_id"].(string); tierID != "" {
			for _, t := range av.Tiers {
				if t.TierID == tierID {
					remaining = t.Remaining
					break
				}
			}
		}
		if remaining < ci.Quantity {
			return fmt.Errorf("%w: %s has only %d ticket(s) left (requested %d)",
				ErrStockNotAvailable, ci.InventorySKU, remaining, ci.Quantity)
		}
	}
	return nil
}

// releaseOrderReservation releases the inventory reservation for an order, if one exists.
func (s *OrderService) releaseOrderReservation(ctx context.Context, order *Order, reason string) {
	if order.ReservationID == nil || s.inventoryClient == nil {
		return
	}
	tenant, err := s.repo.GetTenantByID(ctx, order.TenantID)
	if err != nil {
		s.logger.Error("failed to get tenant for reservation release", zap.Error(err))
		return
	}
	// Same tenant injection as consumeOrderReservation: callers include NATS consumers and the
	// payment poller, whose contexts carry no tenant.
	ctx = httpware.WithTenantSlug(httpware.WithTenantID(ctx, order.TenantID.String()), tenant.Slug)
	if releaseErr := s.inventoryClient.ReleaseReservation(ctx, tenant.Slug, *order.ReservationID, reason); releaseErr != nil {
		s.logger.Warn("failed to release inventory reservation",
			zap.Error(releaseErr),
			zap.String("reservationID", order.ReservationID.String()),
			zap.String("orderID", order.ID.String()))
	} else {
		s.logger.Info("inventory reservation released",
			zap.String("reservationID", order.ReservationID.String()),
			zap.String("orderID", order.ID.String()),
			zap.String("reason", reason))
	}
}

// consumeOrderReservation consumes (finalizes) the inventory reservation for a completed order.
func (s *OrderService) consumeOrderReservation(ctx context.Context, order *Order) {
	if order.ReservationID == nil || s.inventoryClient == nil {
		return
	}
	tenant, err := s.repo.GetTenantByID(ctx, order.TenantID)
	if err != nil {
		s.logger.Error("failed to get tenant for reservation consumption", zap.Error(err))
		return
	}
	// Inject tenant into ctx so the inventory S2S client propagates X-Tenant-ID/Slug — this
	// runs from NATS consumers (logistics delivery events) on a tenant-less context.Background(),
	// which otherwise made inventory resolve the wrong tenant and the consume "not found".
	ctx = httpware.WithTenantSlug(httpware.WithTenantID(ctx, order.TenantID.String()), tenant.Slug)
	if consumeErr := s.inventoryClient.ConsumeReservation(ctx, tenant.Slug, *order.ReservationID); consumeErr != nil {
		// Benign case: for recipe orders the BOM consumption (RecordConsumption, keyed by order ID)
		// already finalizes the reservation server-side, so this call sees it already consumed. Stock
		// is still deducted exactly once — log at info, not warn, to avoid false alarms.
		if msg := strings.ToLower(consumeErr.Error()); strings.Contains(msg, "already consumed") || strings.Contains(msg, "not found") {
			s.logger.Info("inventory reservation already finalized (consumed via recipe BOM consumption)",
				zap.String("reservationID", order.ReservationID.String()),
				zap.String("orderID", order.ID.String()))
		} else {
			s.logger.Warn("failed to consume inventory reservation",
				zap.Error(consumeErr),
				zap.String("reservationID", order.ReservationID.String()),
				zap.String("orderID", order.ID.String()))
		}
	} else {
		s.logger.Info("inventory reservation consumed",
			zap.String("reservationID", order.ReservationID.String()),
			zap.String("orderID", order.ID.String()))
	}
}

// --- Event Publishing Helpers ---

// orderContactInfo extracts customer name, email, phone from an order.
// For guest orders these come from order.Metadata; for authenticated orders
// from the user profile (looked up via auth-client cache when available).
type contactInfo struct {
	Name  string
	Email string
	Phone string
}

func (s *OrderService) orderContactInfo(ctx context.Context, order *Order) contactInfo {
	ci := contactInfo{}

	// Guest orders: contact info is in metadata
	if order.Metadata != nil {
		if v, ok := order.Metadata["contactName"].(string); ok {
			ci.Name = v
		}
		if v, ok := order.Metadata["contactEmail"].(string); ok {
			ci.Email = v
		}
		if v, ok := order.Metadata["contactPhone"].(string); ok {
			ci.Phone = v
		}
	}

	// Authenticated orders: resolve from the customer edge on the order
	// (loaded when order is fetched with WithCustomer, or look up from DB)
	if ci.Email == "" && order.CustomerID != nil {
		uci, err := order.contact, error(nil)
		if uci == nil {
			uci, err = s.repo.FindUserByID(ctx, *order.CustomerID)
		}
		if err == nil && uci != nil {
			if ci.Email == "" {
				ci.Email = uci.Email
			}
			if ci.Name == "" {
				// If FullName is just the email, derive a display name from the email prefix
				if uci.FullName != "" && uci.FullName != uci.Email {
					ci.Name = uci.FullName
				} else if uci.Email != "" {
					parts := strings.SplitN(uci.Email, "@", 2)
					ci.Name = strings.ReplaceAll(parts[0], ".", " ")
					// Title-case the derived name
					words := strings.Fields(ci.Name)
					for i, w := range words {
						if len(w) > 0 {
							words[i] = strings.ToUpper(w[:1]) + w[1:]
						}
					}
					ci.Name = strings.Join(words, " ")
				}
			}
			if ci.Phone == "" {
				ci.Phone = uci.Phone
			}
		}
	}

	return ci
}

// publishOrderCreated publishes an order.created event to NATS.
func (s *OrderService) publishOrderCreated(ctx context.Context, order *Order, itemCount int) {
	if s.eventPublisher == nil {
		return
	}

	ci := s.orderContactInfo(ctx, order)
	ctx = events.WithCRMContact(ctx, order.CrmContactID)
	data := events.OrderCreatedData{
		OrderID:        order.ID,
		OrderNumber:    order.OrderNumber,
		CustomerID:     customerIDValue(order.CustomerID),
		CustomerEmail:  ci.Email,
		CustomerName:   ci.Name,
		CustomerPhone:  ci.Phone,
		OutletID:       order.OutletID,
		TotalAmount:    order.GrandTotal,
		Currency:       order.Currency,
		ItemCount:      itemCount,
		PODCode:        deliveryCode(order),
		CollectionCode: collectionCode(order),
		Delivery:       deliveryNoticeOf(order, s.deliveryAddressText(ctx, order)),
	}

	if err := s.eventPublisher.PublishOrderCreated(ctx, order.TenantID, data); err != nil {
		s.logger.Error("failed to publish order.created event",
			zap.Error(err),
			zap.String("order_id", order.ID.String()))
	}
}

// publishOrderStatusChanged publishes an order.status.changed event to NATS.
func (s *OrderService) publishOrderStatusChanged(ctx context.Context, order *Order, oldStatus, newStatus OrderStatus) {
	if s.eventPublisher == nil {
		return
	}

	ci := s.orderContactInfo(ctx, order)
	ctx = events.WithCRMContact(ctx, order.CrmContactID)
	data := events.OrderStatusChangedData{
		OrderID:        order.ID,
		OrderNumber:    order.OrderNumber,
		CustomerID:     customerIDValue(order.CustomerID),
		CustomerEmail:  ci.Email,
		CustomerName:   ci.Name,
		CustomerPhone:  ci.Phone,
		PreviousStatus: string(oldStatus),
		NewStatus:      string(newStatus),
		ChangedAt:      time.Now(),
	}

	if err := s.eventPublisher.PublishOrderStatusChanged(ctx, order.TenantID, data); err != nil {
		s.logger.Error("failed to publish order.status.changed event",
			zap.Error(err),
			zap.String("order_id", order.ID.String()))
	}

	// Publish specific events for key status changes
	switch newStatus {
	case OrderStatusReady:
		switch {
		case order.FulfillmentType == FulfillmentTypePickup:
			// Pickup orders: notify customer for pickup instead of logistics dispatch
			s.publishOrderForPickup(ctx, order)
		case isDeliveryFulfilment(order.FulfillmentType):
			// Only a delivery order needs a rider. order.ready is what logistics-api turns into a
			// delivery task (and auto-dispatches), so dine-in orders must never emit it.
			s.publishOrderReady(ctx, order)
		}
	case OrderStatusOutForDelivery:
		s.publishOrderOutForDelivery(ctx, order)
	case OrderStatusDelivered:
		// DELIVERY orders terminate here (they never reach "completed"). Publish a
		// delivered event carrying full customer contact info so the notifications
		// service can send the review/rating email (mirrors the completed case).
		s.publishOrderDelivered(ctx, order)
	case OrderStatusCompleted:
		s.publishOrderCompleted(ctx, order)
	}
}

// publishOrderScheduled publishes an order.scheduled event to NATS so logistics can plan ahead.
func (s *OrderService) publishOrderScheduled(ctx context.Context, order *Order) {
	if s.eventPublisher == nil {
		return
	}

	if order.ScheduledFor == nil {
		return
	}

	ci := s.orderContactInfo(ctx, order)
	ctx = events.WithCRMContact(ctx, order.CrmContactID)
	data := events.OrderScheduledData{
		OrderID:       order.ID,
		OrderNumber:   order.OrderNumber,
		CustomerID:    customerIDValue(order.CustomerID),
		CustomerEmail: ci.Email,
		CustomerName:  ci.Name,
		CustomerPhone: ci.Phone,
		OutletID:      order.OutletID,
		ScheduledFor:  *order.ScheduledFor,
		TotalAmount:   order.GrandTotal,
		Currency:      order.Currency,
	}

	if err := s.eventPublisher.PublishOrderScheduled(ctx, order.TenantID, data); err != nil {
		s.logger.Error("failed to publish order.scheduled event",
			zap.Error(err),
			zap.String("order_id", order.ID.String()))
	}
}

// publishOrderForPickup publishes an order.for_pickup event to NATS (notify customer for pickup).
func (s *OrderService) publishOrderForPickup(ctx context.Context, order *Order) {
	if s.eventPublisher == nil {
		return
	}

	ci := s.orderContactInfo(ctx, order)
	ctx = events.WithCRMContact(ctx, order.CrmContactID)
	// Populate line items so POS creates the click-and-collect order WITH priced lines.
	// Previously Items was left nil, so every pickup order reached POS empty.
	if len(order.Items) == 0 {
		if items, lErr := s.repo.ListOrderItems(ctx, order.ID); lErr == nil {
			order.Items = items
		}
	}
	pickupItems := make([]map[string]interface{}, 0, len(order.Items))
	for _, it := range order.Items {
		pickupItems = append(pickupItems, map[string]interface{}{
			"sku":        it.InventorySKU,
			"name":       it.NameSnapshot,
			"quantity":   it.Quantity,
			"unit_price": it.UnitPrice,
		})
	}
	data := events.OrderForPickupData{
		OrderID:       order.ID,
		OrderNumber:   order.OrderNumber,
		CustomerID:    customerIDValue(order.CustomerID),
		CustomerEmail: ci.Email,
		CustomerName:  ci.Name,
		CustomerPhone: ci.Phone,
		OutletID:      order.OutletID,
		Items:         pickupItems,
		// The customer shows this at the counter; staff check it before handing the order over.
		CollectionCode: collectionCode(order),
	}
	// Where to collect: the "ready for pickup" messages name the outlet.
	if loc, lErr := s.repo.GetOutletLocation(ctx, order.TenantID, order.OutletID); lErr == nil {
		data.OutletName = loc.Name
	}

	if err := s.eventPublisher.PublishOrderForPickup(ctx, order.TenantID, data); err != nil {
		s.logger.Error("failed to publish order.for_pickup event",
			zap.Error(err),
			zap.String("order_id", order.ID.String()))
	}
}

// publishOrderOutForDelivery publishes an ordering.order.out_for_delivery event to NATS.
func (s *OrderService) publishOrderOutForDelivery(ctx context.Context, order *Order) {
	if s.eventPublisher == nil {
		return
	}
	ci := s.orderContactInfo(ctx, order)
	ctx = events.WithCRMContact(ctx, order.CrmContactID)
	data := events.OrderOutForDeliveryData{
		OrderID:       order.ID,
		OrderNumber:   order.OrderNumber,
		CustomerID:    customerIDValue(order.CustomerID),
		CustomerEmail: ci.Email,
		CustomerName:  ci.Name,
		CustomerPhone: ci.Phone,
		PODCode:       deliveryCode(order),
		// The rider's name is stamped on the order when logistics assigns them (task.assigned).
		RiderName:  stringMeta(order.Metadata, "rider_name"),
		RiderPhone: stringMeta(order.Metadata, "rider_phone"),
	}

	// No rider stamped on the order yet: read it from the task's tracking view over the
	// service-key route (the slug task list refuses this service's key). Left empty when the
	// order has no task or logistics is unavailable.
	if s.logisticsClient != nil && data.RiderName == "" {
		if taskID, tErr := s.repo.LatestLogisticsTaskID(ctx, order.ID); tErr == nil && taskID != uuid.Nil {
			if info, taskErr := s.logisticsClient.GetTracking(ctx, order.TenantID, taskID); taskErr == nil && info != nil {
				data.RiderName = info.RiderName
				if info.RiderPhone != "" {
					data.RiderPhone = info.RiderPhone
				}
			} else if taskErr != nil {
				s.logger.Warn("failed to resolve rider for out_for_delivery event",
					zap.Error(taskErr),
					zap.String("order_id", order.ID.String()))
			}
		}
	}

	if err := s.eventPublisher.PublishOrderOutForDelivery(ctx, order.TenantID, data); err != nil {
		s.logger.Error("failed to publish order.out_for_delivery event",
			zap.Error(err),
			zap.String("order_id", order.ID.String()))
	}
}

// publishOrderReady publishes an order.ready event to NATS (for logistics integration).
func (s *OrderService) publishOrderReady(ctx context.Context, order *Order) {
	if s.eventPublisher == nil {
		return
	}

	ci := s.orderContactInfo(ctx, order)
	ctx = events.WithCRMContact(ctx, order.CrmContactID)
	data := events.OrderReadyData{
		OrderID:         order.ID,
		OrderNumber:     order.OrderNumber,
		OutletID:        order.OutletID,
		CustomerID:      customerIDValue(order.CustomerID),
		CustomerEmail:   ci.Email,
		CustomerName:    ci.Name,
		CustomerPhone:   ci.Phone,
		PaymentMethod:   string(order.PaymentMethod),
		DeliveryFee:     order.DeliveryFee,
		GrandTotal:      order.GrandTotal,
		Instructions:    order.Instructions,
		FulfillmentType: string(order.FulfillmentType),
		PODCode:         deliveryCode(order),
	}
	data.DeliveryZoneID, data.DeliveryZoneName, data.DistanceKm = deliveryZoneOf(order.Metadata)
	// Line items let the rider check the bag at the counter (name + quantity only).
	if len(order.Items) == 0 {
		if items, lErr := s.repo.ListOrderItems(ctx, order.ID); lErr == nil {
			order.Items = items
		}
	}
	for _, it := range order.Items {
		data.Items = append(data.Items, map[string]interface{}{
			"sku":      it.InventorySKU,
			"name":     it.NameSnapshot,
			"quantity": it.Quantity,
		})
	}
	// For COD orders, set the cash collection amount
	if order.PaymentMethod == PaymentMethodCOD {
		data.CashOnDelivery = order.GrandTotal
	}

	// Resolve the tenant slug (ctx first, local tenant projection as fallback) so the
	// fulfilment consumer never has to substitute the tenant UUID for the slug when
	// dispatching to logistics ("stock not deducted" / bad-slug bug class).
	if slug := httpware.GetTenantSlug(ctx); slug != "" {
		data.TenantSlug = slug
	} else if tenant, tErr := s.repo.GetTenantByID(ctx, order.TenantID); tErr == nil && tenant != nil {
		data.TenantSlug = tenant.Slug
	}

	// Add delivery address if available
	if order.DeliveryAddress != nil {
		data.DeliveryAddress = map[string]interface{}{
			"id":            order.DeliveryAddress.ID.String(),
			"label":         order.DeliveryAddress.Label,
			"address_line1": order.DeliveryAddress.AddressLine1,
			"address_line2": order.DeliveryAddress.AddressLine2,
			"city":          order.DeliveryAddress.City,
			"county":        order.DeliveryAddress.County,
			"country":       order.DeliveryAddress.Country,
			"latitude":      order.DeliveryAddress.Latitude,
			"longitude":     order.DeliveryAddress.Longitude,
			"contact_name":  order.DeliveryAddress.ContactName,
			"contact_phone": order.DeliveryAddress.ContactPhone,
			"instructions":  order.DeliveryAddress.Instructions,
		}
		if order.DeliveryAddress.ContactName != "" {
			data.CustomerName = order.DeliveryAddress.ContactName
		}
		if order.DeliveryAddress.ContactPhone != "" {
			data.CustomerPhone = order.DeliveryAddress.ContactPhone
		}
	} else if order.DeliveryLatitude != nil && order.DeliveryLongitude != nil {
		// Guest checkout: no CustomerAddress row to read from (DeliveryAddressID is always nil
		// for guest orders), so fall back to the scalar coordinates GuestCheckout persisted
		// directly on the order. order.Instructions already holds the guest's typed delivery
		// address (GuestCheckout builds it from the same DeliveryAddress request field before
		// appending notes), so it doubles as address_line1 here.
		data.DeliveryAddress = map[string]interface{}{
			"address_line1": order.Instructions,
			"latitude":      *order.DeliveryLatitude,
			"longitude":     *order.DeliveryLongitude,
			"contact_name":  ci.Name,
			"contact_phone": ci.Phone,
		}
	}

	// Add the outlet as the pickup point (see outletLocationPayload).
	loc, err := s.repo.GetOutletLocation(ctx, order.TenantID, order.OutletID)
	if err != nil {
		s.logger.Warn("failed to get outlet location for order.ready event", zap.Error(err))
	} else {
		data.OutletLocation = outletLocationPayload(loc)
	}

	if err := s.eventPublisher.PublishOrderReady(ctx, order.TenantID, data); err != nil {
		s.logger.Error("failed to publish order.ready event",
			zap.Error(err),
			zap.String("order_id", order.ID.String()))
	}
}

// publishOrderCompleted publishes an order.completed event to NATS.
func (s *OrderService) publishOrderCompleted(ctx context.Context, order *Order) {
	if s.eventPublisher == nil {
		return
	}

	ci := s.orderContactInfo(ctx, order)
	ctx = events.WithCRMContact(ctx, order.CrmContactID)
	data := events.OrderCompletedData{
		OrderID:         order.ID,
		OrderNumber:     order.OrderNumber,
		CustomerID:      customerIDValue(order.CustomerID),
		CustomerEmail:   ci.Email,
		CustomerName:    ci.Name,
		CustomerPhone:   ci.Phone,
		TotalAmount:     order.GrandTotal,
		Currency:        order.Currency,
		CompletedAt:     time.Now(),
		GoogleReviewURL: s.googleReviewURL(ctx, order.TenantID),
	}

	if err := s.eventPublisher.PublishOrderCompleted(ctx, order.TenantID, data); err != nil {
		s.logger.Error("failed to publish order.completed event",
			zap.Error(err),
			zap.String("order_id", order.ID.String()))
	}
}

// publishOrderDelivered publishes an ordering.order.delivered event to NATS.
// Delivery orders terminate at "delivered" and never reach "completed", so this
// event carries the same customer contact data the review/rating email needs
// (order_id, order_number, customer name/email) — mirroring publishOrderCompleted.
func (s *OrderService) publishOrderDelivered(ctx context.Context, order *Order) {
	if s.eventPublisher == nil {
		return
	}

	ci := s.orderContactInfo(ctx, order)
	ctx = events.WithCRMContact(ctx, order.CrmContactID)
	data := events.OrderDeliveredData{
		OrderID:         order.ID,
		OrderNumber:     order.OrderNumber,
		CustomerID:      customerIDValue(order.CustomerID),
		CustomerEmail:   ci.Email,
		CustomerName:    ci.Name,
		CustomerPhone:   ci.Phone,
		TotalAmount:     order.GrandTotal,
		Currency:        order.Currency,
		DeliveredAt:     time.Now(),
		GoogleReviewURL: s.googleReviewURL(ctx, order.TenantID),
	}

	if err := s.eventPublisher.PublishOrderDelivered(ctx, order.TenantID, data); err != nil {
		s.logger.Error("failed to publish order.delivered event",
			zap.Error(err),
			zap.String("order_id", order.ID.String()))
	}
}

// publishOrderCancelled publishes an order.cancelled event to NATS.
func (s *OrderService) publishOrderCancelled(ctx context.Context, order *Order, reason, cancelledBy string) {
	if s.eventPublisher == nil {
		return
	}

	ci := s.orderContactInfo(ctx, order)
	ctx = events.WithCRMContact(ctx, order.CrmContactID)
	data := events.OrderCancelledData{
		OrderID:       order.ID,
		OrderNumber:   order.OrderNumber,
		CustomerID:    customerIDValue(order.CustomerID),
		CustomerEmail: ci.Email,
		CustomerName:  ci.Name,
		CustomerPhone: ci.Phone,
		Reason:        reason,
		CancelledBy:   cancelledBy,
		CancelledAt:   time.Now(),
	}

	if err := s.eventPublisher.PublishOrderCancelled(ctx, order.TenantID, data); err != nil {
		s.logger.Error("failed to publish order.cancelled event",
			zap.Error(err),
			zap.String("order_id", order.ID.String()))
	}
}

// ReorderFromPastOrder creates a new cart populated with items from a past order.
// Items that are no longer available are silently skipped.
func (s *OrderService) ReorderFromPastOrder(ctx context.Context, tenantID, userID, orderID uuid.UUID) (*Cart, error) {
	// 1. Get past order with items
	order, err := s.repo.GetOrder(ctx, tenantID, orderID)
	if err != nil {
		return nil, err
	}

	// Ensure the order belongs to this user
	if order.CustomerID == nil || *order.CustomerID != userID {
		return nil, ErrUnauthorized
	}

	// Load order items
	items, err := s.repo.ListOrderItems(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrCartEmpty
	}

	// 2. Create new cart
	cart, err := s.cartSvc.GetOrCreateCart(ctx, tenantID, order.OutletID, &userID, "")
	if err != nil {
		return nil, err
	}

	// 3. For each order item, add to cart (best-effort: skip unavailable)
	for _, item := range items {
		_, addErr := s.cartSvc.AddItem(ctx, AddItemRequest{
			TenantID:     tenantID,
			OutletID:     order.OutletID,
			UserID:       &userID,
			InventorySKU: item.InventorySKU,
			VariantID:    item.VariantID,
			Quantity:     item.Quantity,
			Notes:        item.Notes,
		})
		if addErr != nil {
			s.logger.Warn("skipping unavailable item during reorder",
				zap.String("sku", item.InventorySKU),
				zap.Error(addErr))
			continue
		}
	}

	// 4. Return cart with items
	return s.cartSvc.GetCart(ctx, tenantID, cart.ID)
}

// OrderStateMachine defines valid order status transitions.
type OrderStateMachine struct {
	transitions map[OrderStatus][]OrderStatus
}

// NewOrderStateMachine creates a new order state machine.
func NewOrderStateMachine() *OrderStateMachine {
	return &OrderStateMachine{
		transitions: map[OrderStatus][]OrderStatus{
			OrderStatusPending: {
				OrderStatusConfirmed,
				OrderStatusCancelled,
			},
			OrderStatusConfirmed: {
				OrderStatusPreparing,
				OrderStatusCancelled,
			},
			OrderStatusPreparing: {
				OrderStatusReady,
				OrderStatusCancelled,
			},
			OrderStatusReady: {
				OrderStatusOutForDelivery,
				OrderStatusCompleted, // For pickup orders
				OrderStatusCancelled,
			},
			OrderStatusOutForDelivery: {
				OrderStatusDelivered,
				OrderStatusCancelled,
			},
			OrderStatusDelivered: {
				OrderStatusCompleted,
				OrderStatusRefunded,
			},
			OrderStatusCompleted: {
				OrderStatusRefunded,
			},
			OrderStatusCancelled: {
				// No transitions from cancelled
			},
			OrderStatusRefunded: {
				// No transitions from refunded
			},
		},
	}
}

// CanTransition checks if a status transition is valid.
func (m *OrderStateMachine) CanTransition(from, to OrderStatus) bool {
	allowedTransitions, ok := m.transitions[from]
	if !ok {
		return false
	}

	for _, allowed := range allowedTransitions {
		if allowed == to {
			return true
		}
	}

	return false
}

// GetAllowedTransitions returns the allowed transitions from a status.
func (m *OrderStateMachine) GetAllowedTransitions(from OrderStatus) []OrderStatus {
	return m.transitions[from]
}

// ValidateStatusTransition validates and returns a helpful error message.
func (m *OrderStateMachine) ValidateStatusTransition(from, to OrderStatus) error {
	if m.CanTransition(from, to) {
		return nil
	}

	allowed := m.GetAllowedTransitions(from)
	if len(allowed) == 0 {
		return fmt.Errorf("order status '%s' is final and cannot be changed", from)
	}

	return fmt.Errorf("cannot transition from '%s' to '%s'; allowed transitions: %v", from, to, allowed)
}
