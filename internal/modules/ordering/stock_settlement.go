package ordering

import (
	"context"
	"fmt"

	"github.com/Bengo-Hub/httpware"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/platform/inventory"
)

// metaTillOrderID is the id of the till's own copy of the order, sent by pos-api on
// pos.online_order.received.
const metaTillOrderID = "till_order_id"

// settleStock takes a finished order out of stock once and then lets go of its hold.
//
// inventory-api deducts every till sale from pos.sale.finalized, and the outlet's copy of an online
// order is a till sale like any other: right outlet, order number, cashier, and undone by a later
// return or sale edit. So an order the till has is never deducted here. Until 28 December 2026 the
// hold was consumed as well, and every online order left stock twice.
//
// Only an order without a till copy (a shop that sells online without a POS) is deducted from here.
// When that fails the hold stays: the goods are gone, so they must not look available.
func (s *OrderService) settleStock(ctx context.Context, order *Order) {
	if s.inventoryClient == nil {
		return
	}
	if stringMeta(order.Metadata, metaTillOrderID) == "" {
		if err := s.takeStock(ctx, order); err != nil {
			s.logger.Error("stock of a finished order was not taken; correct it by hand",
				zap.String("order_id", order.ID.String()), zap.String("order_number", order.OrderNumber), zap.Error(err))
			return
		}
	}
	s.releaseOrderReservation(ctx, order, "order_finished")
}

// takeStock records the sold lines with inventory-api, which breaks recipes down into ingredients,
// converts units and draws modifiers itself. The idempotency key makes it once per order; the shared
// client retries on it with backoff.
func (s *OrderService) takeStock(ctx context.Context, order *Order) error {
	items := order.Items
	if len(items) == 0 {
		var err error
		if items, err = s.repo.ListOrderItems(ctx, order.ID); err != nil {
			return fmt.Errorf("list order items: %w", err)
		}
	}
	sold := make([]inventory.ConsumptionItem, 0, len(items))
	for _, it := range stockLines(items) {
		if it.InventorySKU == "" || isTicketItem(it.Metadata) {
			continue // a ticket's capacity is counted when it is issued
		}
		sold = append(sold, inventory.ConsumptionItem{
			SKU: it.InventorySKU, Quantity: float64(it.Quantity),
			Modifiers: modifierLinesForCartItem(CartItem{Modifiers: it.Modifiers}),
		})
	}
	if len(sold) == 0 {
		return nil
	}
	tenant, err := s.repo.GetTenantByID(ctx, order.TenantID)
	if err != nil {
		return fmt.Errorf("get tenant: %w", err)
	}
	// Event consumers call this without a tenant in the context.
	ctx = httpware.WithTenantSlug(httpware.WithTenantID(ctx, order.TenantID.String()), tenant.Slug)
	_, err = s.inventoryClient.RecordConsumption(ctx, tenant.Slug, inventory.ConsumptionRequest{
		TenantID: order.TenantID, OrderID: order.ID, OutletID: order.OutletID, OrderNumber: order.OrderNumber,
		Items: sold, Reason: "sale", IdempotencyKey: "ordering-consume-" + order.ID.String(),
	})
	return err
}

// NoteTillCopy records that the outlet's till holds its own copy of the order (settleStock).
func (s *OrderService) NoteTillCopy(ctx context.Context, tenantID, orderID uuid.UUID, tillOrderID string) error {
	return s.repo.MergeOrderMetadata(ctx, tenantID, orderID, map[string]interface{}{metaTillOrderID: tillOrderID})
}
