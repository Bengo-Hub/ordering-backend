package paymentshandler

import (
	"errors"
	"net/http"
	"slices"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/Bengo-Hub/httpware"
	"github.com/bengobox/ordering-backend/internal/http/handlers"
	identityhandler "github.com/bengobox/ordering-backend/internal/http/handlers/identity"
	"github.com/bengobox/ordering-backend/internal/modules/identity"
	"github.com/bengobox/ordering-backend/internal/platform/posdiscounts"
	"github.com/bengobox/ordering-backend/internal/platform/treasury"
)

// PaymentMethodHandler serves the payment options of the checkout. Ordering keeps no payment data:
// gateways, wallet and payment ladder are read from treasury.
type PaymentMethodHandler struct {
	log      *zap.Logger
	treasury *treasury.Client
	pos      *posdiscounts.Client // outlet M-Pesa details for the manual M-Pesa option (optional)
}

// SetPOSClient wires the pos-api S2S client used to read an outlet's own M-Pesa Till/Paybill.
func (h *PaymentMethodHandler) SetPOSClient(c *posdiscounts.Client) { h.pos = c }

// NewPaymentMethodHandler constructs a PaymentMethodHandler instance.
// treasuryClient is used to fetch the tenant's enabled gateways and the user's wallet balance; it
// may be nil in contexts that do not need them (those fields are then omitted).
func NewPaymentMethodHandler(log *zap.Logger, treasuryClient *treasury.Client) *PaymentMethodHandler {
	return &PaymentMethodHandler{
		log:      log.Named("payments.PaymentMethodHandler"),
		treasury: treasuryClient,
	}
}

// Register mounts the checkout payment options. They are open to guests (gateways only); a
// signed-in customer also gets their wallet.
func (h *PaymentMethodHandler) Register(r chi.Router, auth *identityhandler.Authenticator) {
	r.With(auth.OptionalAuth).Get("/payment-methods", h.ListPaymentMethods)
}

// --- Response Types ---

// PaymentGatewayResponse describes one payment gateway the tenant has enabled. Field names
// mirror the frontend PaymentGateway type (ordering-frontend/src/lib/api/payment-methods.ts).
type PaymentGatewayResponse struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Icon    string `json:"icon"`
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason,omitempty"`
	// Description is a one-line explanation shown under the option.
	Description string `json:"description,omitempty"`
	// Instructions carries what the customer needs for a manual M-Pesa payment (till, paybill,
	// account reference, pochi) so the checkout can show "Pay KES X to Till 123456, then enter the
	// code".
	Instructions map[string]string `json:"instructions,omitempty"`
	// Placement is set on the manual M-Pesa option only, from the tenant's payment ladder:
	// "standalone" shows it as a checkout option, "ladder" offers it only after an online payment
	// failed or timed out.
	Placement string `json:"placement,omitempty"`
}

// WalletSummaryResponse is the checkout wallet summary; nil when the request is a guest or
// the wallet lookup fails. Mirrors the frontend wallet shape: { balance, currency }.
type WalletSummaryResponse struct {
	Balance  float64 `json:"balance"`
	Currency string  `json:"currency"`
}

// PaymentMethodsAggregateResponse is the checkout payment-methods payload consumed by
// ordering-frontend's getPaymentMethods().
type PaymentMethodsAggregateResponse struct {
	Gateways []PaymentGatewayResponse `json:"gateways"`
	Wallet   *WalletSummaryResponse   `json:"wallet"`
	// PaymentOptions is treasury's payment ladder for the checkout (context ordering); nil when
	// treasury has never answered for this tenant, and the checkout keeps its default order.
	PaymentOptions *treasury.PaymentOptions `json:"payment_options"`
}

// gatewayDisplay maps a treasury gateway type key to its checkout presentation metadata
// (label + icon). Keys correspond to treasury PublicListActiveGateways output.
var gatewayDisplay = map[string]struct {
	Name string
	Icon string
}{
	"paystack": {Name: "Card / Paystack", Icon: "paystack"},
	// PayHero is its own gateway (treasury 2026-10-05): M-Pesa, Airtel, card and more in its modal.
	"payhero": {Name: "PayHero", Icon: "payhero"},
	"mpesa":   {Name: "M-Pesa", Icon: "mpesa"},
	"wallet":  {Name: "Pay with Wallet", Icon: "wallet"},
	"cod":     {Name: "Cash on Delivery", Icon: "cash"},
}

// --- Helper Functions ---

func getUserFromContext(r *http.Request) (*identity.User, uuid.UUID, error) {
	ctx := r.Context()
	if httpware.IsPlatformOwner(ctx) {
		if q := r.URL.Query().Get("tenantId"); q != "" {
			if id, err := uuid.Parse(q); err == nil {
				user, _ := identity.UserFromContext(ctx)
				return user, id, nil
			}
		}
	}
	user, ok := identity.UserFromContext(ctx)
	if !ok {
		return nil, uuid.Nil, errors.New("user not found in context")
	}
	tenantID, err := uuid.Parse(user.TenantID)
	if err != nil {
		return nil, uuid.Nil, errors.New("invalid tenant ID")
	}
	return user, tenantID, nil
}

// checkoutCaller resolves the store being checked out (the tenant in the URL) and the signed-in
// customer, nil for a guest. A signed-in customer of another tenant gets this store's options.
func checkoutCaller(r *http.Request) (*identity.User, uuid.UUID, error) {
	user, tenantID, err := getUserFromContext(r)
	if id := httpware.GetTenantID(r.Context()); id != "" {
		urlTenant, perr := uuid.Parse(id)
		if perr != nil {
			return nil, uuid.Nil, perr
		}
		if err != nil || tenantID != urlTenant {
			if u, ok := identity.UserFromContext(r.Context()); ok {
				return u, urlTenant, nil
			}
			return nil, urlTenant, nil
		}
		return user, urlTenant, nil
	}
	return user, tenantID, err
}

// --- Endpoint Handlers ---

// ListPaymentMethods returns the checkout payment-methods aggregate: the tenant's enabled
// payment gateways and the signed-in user's wallet summary (null for guests or on lookup
// failure). The shape matches ordering-frontend's getPaymentMethods() so the checkout can render
// "Pay with Wallet" plus the enabled gateways.
// @Summary List checkout payment methods
// @Description Aggregate of enabled gateways, payment ladder and wallet summary for checkout.
// @Tags Payment Methods
// @Produce json
// @Success 200 {object} PaymentMethodsAggregateResponse
// @Router /payment-methods [get]
func (h *PaymentMethodHandler) ListPaymentMethods(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user, tenantID, err := checkoutCaller(r)
	if err != nil {
		handlers.RespondError(w, http.StatusBadRequest, "invalid tenant")
		return
	}

	resp := PaymentMethodsAggregateResponse{Gateways: []PaymentGatewayResponse{}}

	// Enabled gateways for the tenant (best-effort: a treasury hiccup must not break the checkout).
	// treasury may be nil in contexts without the aggregate wired.
	if h.treasury != nil {
		gateways, gwErr := h.treasury.ListEnabledGateways(ctx, tenantID)
		if gwErr != nil {
			h.log.Warn("failed to list enabled gateways", zap.Error(gwErr), zap.String("tenant_id", tenantID.String()))
		} else {
			resp.Gateways = mapEnabledGateways(gateways)
		}
	}

	applyCheckoutPolicy(&resp, r.URL.Query().Get("fulfillment_type"))

	// The tenant's payment ladder (online gateways first, then fallbacks). A treasury hiccup serves
	// the last answer for the tenant; with none the checkout keeps its default order.
	if h.treasury != nil {
		opts, optErr := h.treasury.GetPaymentOptions(ctx, tenantID, "ordering")
		if optErr != nil {
			if last, ok := lastGoodPaymentOptions.Load(tenantID); ok {
				opts = last.(*treasury.PaymentOptions)
			}
			h.log.Warn("failed to get payment options", zap.Error(optErr), zap.String("tenant_id", tenantID.String()), zap.Bool("served_last", opts != nil))
		} else {
			lastGoodPaymentOptions.Store(tenantID, opts)
		}
		resp.PaymentOptions = opts
	}

	// Manual M-Pesa: offered when the outlet has its own Till/Paybill/Pochi configured in POS and
	// has not switched it off. The customer pays from their phone and keys the code in; the
	// outlet verifies it before handing the order over. While an online gateway is live the ladder
	// decides whether it is a checkout option or a fallback after a failed online payment.
	if h.pos != nil {
		if outletID, perr := uuid.Parse(r.URL.Query().Get("outlet_id")); perr == nil {
			if d := h.pos.OutletPaymentDetails(ctx, tenantID, outletID); d != nil && d.ManualMpesaOnline {
				if placement := manualMpesaPlacement(resp.PaymentOptions); placement != "" {
					gw := manualMpesaGateway(d)
					gw.Placement = placement
					resp.Gateways = append(resp.Gateways, gw)
				}
			}
		}
	}

	// Wallet summary: only for an authenticated user, best-effort. Guests (no user in context)
	// or any lookup error leave wallet null rather than failing the whole response.
	if h.treasury != nil && user != nil {
		bal, balErr := h.treasury.GetUserWalletBalance(ctx, tenantID, user.ID)
		if balErr != nil {
			h.log.Warn("failed to fetch wallet balance", zap.Error(balErr), zap.String("tenant_id", tenantID.String()))
		} else {
			resp.Wallet = &WalletSummaryResponse{
				Balance:  float64(bal.Balance),
				Currency: bal.Currency,
			}
		}
	}

	handlers.RespondJSON(w, http.StatusOK, resp)
}

// mapEnabledGateways converts treasury gateway type keys into the frontend gateway shape,
// attaching display metadata. Unknown keys fall back to the raw key as the name with no icon.
func mapEnabledGateways(keys []treasury.EnabledGateway) []PaymentGatewayResponse {
	out := make([]PaymentGatewayResponse, 0, len(keys))
	for _, k := range keys {
		key := string(k)
		gw := PaymentGatewayResponse{Type: key, Enabled: true}
		if disp, ok := gatewayDisplay[key]; ok {
			gw.Name = disp.Name
			gw.Icon = disp.Icon
		} else {
			gw.Name = key
		}
		out = append(out, gw)
	}
	return out
}

// applyCheckoutPolicy words the cash option for how the order is fulfilled: paid at the counter
// on collection, or to the rider on delivery, in cash or by M-Pesa either way.
func applyCheckoutPolicy(resp *PaymentMethodsAggregateResponse, fulfillmentType string) {
	for i := range resp.Gateways {
		if resp.Gateways[i].Type != "cod" {
			continue
		}
		if fulfillmentType == "pickup" {
			resp.Gateways[i].Name = "Pay at the counter"
			resp.Gateways[i].Description = "Pay in cash or M-Pesa when you collect your order."
		} else {
			resp.Gateways[i].Name = "Pay on delivery"
			resp.Gateways[i].Description = "Pay the rider in cash or M-Pesa when your order arrives."
		}
	}
}

// lastGoodPaymentOptions holds the last treasury ladder per tenant, served while treasury is
// unreachable. Bounded by the number of tenants, so it needs no eviction.
var lastGoodPaymentOptions sync.Map

// manualMpesaPlacement says where the manual M-Pesa option goes: "standalone" (no online gateway,
// the tenant allows it, or the ladder is unknown), "ladder" (only after an online payment failed
// or timed out) or "" (an online gateway is live and the tenant left the code out of its ladder).
func manualMpesaPlacement(opts *treasury.PaymentOptions) string {
	if opts == nil || opts.Source == "unknown" || len(opts.Primary) == 0 || slices.Contains(opts.Standalone, "mpesa_manual") {
		return "standalone"
	}
	if slices.Contains(opts.Ladder, "mpesa_manual") {
		return "ladder"
	}
	return ""
}

// manualMpesaGateway builds the manual M-Pesa option from the outlet's own collection numbers.
func manualMpesaGateway(d *posdiscounts.OutletPaymentDetails) PaymentGatewayResponse {
	instr := map[string]string{}
	if d.MpesaTill != "" {
		instr["till"] = d.MpesaTill
	}
	if d.MpesaPaybill != "" {
		instr["paybill"] = d.MpesaPaybill
		if d.MpesaAccountRef != "" {
			instr["account_reference"] = d.MpesaAccountRef
		}
	}
	if d.MpesaPochi != "" {
		instr["pochi"] = d.MpesaPochi
	}
	return PaymentGatewayResponse{
		Type:         "mpesa_manual",
		Name:         "M-Pesa (pay to our number)",
		Icon:         "mpesa",
		Enabled:      true,
		Description:  "Pay from your phone, then enter the M-Pesa code. We confirm it before handing over your order.",
		Instructions: instr,
	}
}
