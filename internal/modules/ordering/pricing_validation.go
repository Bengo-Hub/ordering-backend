package ordering

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/modules/catalog"
	"github.com/bengobox/ordering-backend/internal/platform/posdiscounts"
)

// validateAndPriceItems re-derives each line's authoritative unit price from the catalog
// (never trusts the client-submitted unitPrice/totalPrice/modifier price_adjustment values),
// closing a price-tampering gap: a crafted checkout request could otherwise submit an
// arbitrary price for any item or modifier selection and be charged/recorded exactly that.
//
// For each item: looks up the real catalog item by SKU (the same lookup the storefront's own
// catalog API uses, so a legitimate client's numbers always match exactly — no surprise
// mismatches), matches each submitted modifier selection against the item's real modifier
// options (dropping any that don't exist — e.g. a stale cart after a menu change), applies any
// currently-active pos-api deal to the base price (see applyActiveDealDiscount — this is the
// 2026-09-06 fix for a real bug: the storefront's "Top Deals" grid could show a discounted price
// that checkout then silently overcharged, since this function used to consult only the plain
// catalog price), and recomputes unitPrice = discountedBasePrice + sum(validated modifier
// price_adjustment), totalPrice = unitPrice * quantity.
//
// Fails closed: if catalogSvc isn't wired (e.g. a test harness) items pass through unchanged;
// if a specific SKU can't be resolved, the whole checkout is rejected with
// ErrCatalogItemUnavailable rather than silently trusting the client's price for that line —
// checkout already requires inventory-api to be reachable (stock reservation fails fast on it),
// so this doesn't introduce a new availability dependency. The deal lookup itself is best-effort
// (same posture as ListDeals/ListBanners elsewhere in this package) — a promotions-service
// hiccup falls back to the plain catalog price rather than blocking checkout.
func (s *OrderService) validateAndPriceItems(ctx context.Context, tenantSlug string, tenantID uuid.UUID, items []CreateOrderItemInput, customerKey string) ([]CreateOrderItemInput, error) {
	return s.priceItems(ctx, tenantSlug, tenantID, items, customerKey, true)
}

// priceItems is validateAndPriceItems with a choice to leave deal redemptions alone, for a preview
// that must not use up the customer's share of a limited deal.
func (s *OrderService) priceItems(ctx context.Context, tenantSlug string, tenantID uuid.UUID, items []CreateOrderItemInput, customerKey string, reserveDeals bool) ([]CreateOrderItemInput, error) {
	if s.catalogSvc == nil {
		return items, nil
	}
	deals := s.activeDeals(ctx, tenantID)
	// One reservation-batch anchor per checkout attempt: distinct deals within the SAME checkout
	// each get their own idempotency key (promotion+lineIndex) so a retried checkout doesn't
	// double-reserve, but two DIFFERENT checkout attempts (a genuine retry) each mint a fresh
	// anchor — a documented, accepted trade-off (see ReserveRedemption's doc comment) rather than
	// threading a caller-supplied idempotency key through every checkout entry point.
	batchID := uuid.NewString()
	out := make([]CreateOrderItemInput, len(items))
	for i, it := range items {
		out[i] = it
		if it.InventorySKU == "" {
			continue
		}
		variantID, variantSKU := requestedVariant(it.Metadata)
		item, err := resolveCatalogLine(ctx, s.catalogSvc, tenantSlug, tenantID, it.InventorySKU, variantID, variantSKU)
		if err != nil {
			s.logger.Warn("price validation: item lookup failed",
				zap.String("sku", it.InventorySKU), zap.Error(err))
			return nil, err
		}
		// A variant line carries the variant's SKU from here on, even when the client sent the
		// parent SKU plus a variant id: stock is reserved and deducted by this SKU.
		out[i].InventorySKU = item.InventorySKU

		validatedModifiers := make([]CartItemModifier, 0, len(it.Modifiers))
		modifierTotal := 0.0
		for _, m := range it.Modifiers {
			choice, ok := catalogChoice(item.ModifierGroups, m.GroupID, m.OptionID)
			if !ok {
				s.logger.Warn("price validation: unknown modifier option, dropping",
					zap.String("sku", it.InventorySKU), zap.String("optionId", m.OptionID.String()))
				continue
			}
			validatedModifiers = append(validatedModifiers, choice)
			modifierTotal += choice.PriceAdjustment
		}

		basePrice, dealID := applyActiveDealDiscount(item, deals)
		if dealID != "" && reserveDeals {
			// Real, order-creation-time cap enforcement: a deal with usage_limit/
			// max_units_per_customer configured can reject this reservation once sold out or
			// once this customer has already redeemed their share — falls back to the regular
			// (undiscounted) price for just this line rather than blocking the whole checkout.
			orderID := fmt.Sprintf("%s:%d", batchID, i)
			reserved, _, rErr := s.reserveDealRedemption(ctx, tenantID, dealID, customerKey, orderID, float64(it.Quantity))
			if rErr != nil {
				s.logger.Warn("price validation: deal reservation check failed, honoring discount best-effort",
					zap.String("sku", it.InventorySKU), zap.String("dealId", dealID), zap.Error(rErr))
			} else if !reserved {
				basePrice = item.BasePrice
			}
		}
		out[i].Modifiers = validatedModifiers
		out[i].UnitPrice = basePrice + modifierTotal
		out[i].TotalPrice = out[i].UnitPrice * float64(it.Quantity)
		// Server-authoritative name, same posture as price: a client that omits it (or sends a
		// stale one from before a menu rename) previously left OrderItem.NameSnapshot empty.
		// That alone is a data-quality problem (an order/receipt showing a blank line item), but
		// it also broke a downstream consumer outright — pos-api's ConfirmedOrderConsumer copies
		// this name straight into POSOrderLine.name, which has its own NotEmpty validator, so an
		// order with an unnamed item permanently failed to create its POS record (retried via
		// NATS redelivery, never succeeded) and never reached the online-order queue at all.
		out[i].Name = item.Name
		out[i].Metadata = withCatalogSnapshot(it.Metadata, item)
	}
	return out, nil
}

// withCatalogSnapshot copies the line metadata and stamps the catalog facts the outlet needs
// downstream, taken from the server-side catalog lookup rather than the client: the category
// (pos-api routes KDS tickets and kitchen chits by it), the inventory item id and type (a SERVICE
// line becomes a POS appointment instead of a kitchen ticket) and, when the catalog carries one,
// the service duration. Keys the client already set win for booking fields the storefront owns
// (appointment date/time/staff), but category and item identity always come from the catalog.
func withCatalogSnapshot(metadata map[string]interface{}, item *catalog.MergedCatalogItem) map[string]interface{} {
	out := make(map[string]interface{}, len(metadata)+4)
	for k, v := range metadata {
		out[k] = v
	}
	if item.CategoryName != "" {
		out["category"] = item.CategoryName
	}
	if item.InventoryID != uuid.Nil {
		out["inventory_item_id"] = item.InventoryID.String()
	}
	if item.Type != "" {
		out["item_type"] = item.Type
	}
	if _, set := out["duration_minutes"]; !set && item.Metadata != nil {
		if d, ok := item.Metadata["duration_minutes"]; ok {
			out["duration_minutes"] = d
		}
	}
	// Variant facts always come from the catalog: client values are dropped first so a line that
	// did not resolve to a variant cannot carry a made-up one.
	for _, k := range variantMetadataKeys {
		delete(out, k)
	}
	if v := item.Variant; v != nil {
		out[metaVariantID] = v.ID.String()
		out[metaVariantSKU] = v.SKU
		out[metaVariantName] = item.Name
		attrs := make(map[string]interface{}, len(v.Attributes))
		for k, val := range v.Attributes {
			attrs[k] = val
		}
		out[metaVariantAttributes] = attrs
		out[metaParentSKU] = item.ParentSKU
	}
	return out
}

// Per-line metadata keys stamped for a variant line (server side, from the catalog).
const (
	metaVariantID         = "variant_id"
	metaVariantSKU        = "variant_sku"
	metaVariantName       = "variant_name"
	metaVariantAttributes = "variant_attributes"
	metaParentSKU         = "parent_sku"
)

var variantMetadataKeys = []string{metaVariantID, metaVariantSKU, metaVariantName, metaVariantAttributes, metaParentSKU}

// requestedVariant reads the variant a client asked for on a line (variant_id and/or
// variant_sku in the line metadata). Both are only hints used to find the variant; the stamped
// values always come from the catalog.
func requestedVariant(metadata map[string]interface{}) (*uuid.UUID, string) {
	if metadata == nil {
		return nil, ""
	}
	var id *uuid.UUID
	if raw, _ := metadata[metaVariantID].(string); raw != "" {
		if parsed, err := uuid.Parse(raw); err == nil {
			id = &parsed
		}
	}
	sku, _ := metadata[metaVariantSKU].(string)
	return id, strings.TrimSpace(sku)
}

// variantIDFromMetadata returns the server-stamped variant id of a line (the child inventory
// item id), or nil for a plain item line.
func variantIDFromMetadata(metadata map[string]interface{}) *uuid.UUID {
	raw, _ := metadata[metaVariantID].(string)
	if raw == "" {
		return nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return nil
	}
	return &id
}

// resolveCatalogLine resolves a cart or checkout line to its catalog item. The line SKU may be a
// plain item, a variant SKU, or the parent SKU together with a requested variant (id or SKU); the
// last case is re-resolved by the variant's own SKU. A requested variant that does not exist,
// does not match the resolved one, or is not orderable fails with ErrVariantUnavailable; any
// other lookup failure is ErrCatalogItemUnavailable.
func resolveCatalogLine(ctx context.Context, lookup catalogLookup, tenantSlug string, tenantID uuid.UUID, sku string, variantID *uuid.UUID, variantSKU string) (*catalog.MergedCatalogItem, error) {
	item, err := lookup.GetItem(ctx, tenantSlug, tenantID, sku, nil)
	if err != nil || item == nil {
		return nil, ErrCatalogItemUnavailable
	}
	if item.Variant == nil && (variantID != nil || variantSKU != "") {
		var target string
		for _, v := range item.Variants {
			if (variantID != nil && v.ID == *variantID) || (variantSKU != "" && strings.EqualFold(strings.TrimSpace(v.SKU), variantSKU)) {
				target = v.SKU
				break
			}
		}
		if target == "" {
			return nil, ErrVariantUnavailable
		}
		item, err = lookup.GetItem(ctx, tenantSlug, tenantID, target, nil)
		if err != nil || item == nil || item.Variant == nil {
			return nil, ErrVariantUnavailable
		}
	}
	if item.Variant != nil {
		if variantID != nil && *variantID != item.Variant.ID {
			return nil, ErrVariantUnavailable
		}
		if !item.IsAvailable {
			return nil, ErrVariantUnavailable
		}
	}
	return item, nil
}

// reserveDealRedemption calls pos-api's S2S reserve endpoint for one matched deal. Best-effort:
// a lookup/transport failure returns reserved=true (fail OPEN, same posture as ConsumerHasFeature
// elsewhere in this codebase) so a promotions-service hiccup never blocks or silently overcharges
// a real checkout — the cap is a nice-to-have integrity guard, not a hard dependency.
func (s *OrderService) reserveDealRedemption(ctx context.Context, tenantID uuid.UUID, dealID, customerKey, orderID string, quantity float64) (bool, string, error) {
	if s.promoSvc == nil || s.promoSvc.discountsClient == nil {
		return true, "", nil
	}
	reserved, reason, err := s.promoSvc.discountsClient.ReserveRedemption(ctx, tenantID, dealID, customerKey, orderID, quantity)
	if err != nil {
		return true, "", err
	}
	return reserved, reason, nil
}

// activeDeals fetches the tenant's active, in-window pos-api deals for checkout-time discount
// matching. Best-effort: returns nil (no discount applied to anything) if the discounts client
// isn't wired or the lookup fails — never blocks checkout.
func (s *OrderService) activeDeals(ctx context.Context, tenantID uuid.UUID) []posdiscounts.Discount {
	if s.promoSvc == nil || s.promoSvc.discountsClient == nil {
		return nil
	}
	return s.promoSvc.discountsClient.ListDeals(ctx, tenantID)
}

// applyActiveDealDiscount returns item's checkout-time base price after applying the best
// matching active deal (plus that deal's promotion id, "" if none matched), or item.BasePrice
// unchanged if none match. This is the server-side mirror of ordering-frontend's promo-deals.ts
// (resolveDealItems + applyDeal) — kept in lockstep deliberately so the price shown on the
// storefront's deals grid is EXACTLY what checkout charges. BOGO and "all"-scope deals are
// skipped, same as the frontend: BOGO doesn't reduce to a single per-unit price, and "all"-scope
// deals are banner-appropriate, not a per-item concern. The returned dealID lets the caller
// enforce that deal's usage_limit/max_units_per_customer cap (see reserveDealRedemption).
func applyActiveDealDiscount(item *catalog.MergedCatalogItem, deals []posdiscounts.Discount) (price float64, dealID string) {
	price = item.BasePrice
	for _, deal := range deals {
		rule := deal.Rule
		if rule == nil || rule.ScopeType == "all" || rule.DiscountType == "bogo" {
			continue
		}
		matches := false
		switch rule.ScopeType {
		case "item":
			// A variant line matches a rule on its own SKU or on its parent's SKU, so a deal set up
			// on "T-shirt" covers every size and colour.
			for _, id := range rule.ScopeIDs {
				if id == item.InventorySKU || id == item.InventoryID.String() || (item.ParentSKU != "" && id == item.ParentSKU) {
					matches = true
					break
				}
			}
		case "category":
			for _, id := range rule.ScopeIDs {
				if id == item.CategoryName {
					matches = true
					break
				}
			}
		}
		if !matches {
			continue
		}
		switch rule.DiscountType {
		case "percentage":
			discount := price * (rule.DiscountValue / 100)
			if rule.MaxDiscount > 0 && discount > rule.MaxDiscount {
				discount = rule.MaxDiscount
			}
			price -= discount
		case "fixed_amount":
			price -= rule.DiscountValue
		case "fixed_price":
			price = rule.DiscountValue
		}
		if price < 0 {
			price = 0
		}
		dealID = deal.ID
		break // first matching deal wins, same as the frontend (one badge per item)
	}
	return price, dealID
}

// catalogChoice looks up a submitted (groupID, optionID) pair against an item's real modifier
// groups and returns the choice as the catalog knows it: names, kind and price never come from the
// client. ok is false when there is no match (deleted option, tampered id, etc.).
func catalogChoice(groups []catalog.CatalogModifierGroup, groupID, optionID uuid.UUID) (choice CartItemModifier, ok bool) {
	gid, oid := groupID.String(), optionID.String()
	for _, g := range groups {
		if g.ID != gid {
			continue
		}
		for _, o := range g.Options {
			if o.ID == oid {
				return CartItemModifier{
					GroupID:         groupID,
					GroupName:       g.Name,
					Kind:            g.Kind,
					LineLabel:       g.LineLabel,
					OptionID:        optionID,
					OptionName:      o.Name,
					PriceAdjustment: o.PriceAdjustment,
				}, true
			}
		}
	}
	return CartItemModifier{}, false
}
