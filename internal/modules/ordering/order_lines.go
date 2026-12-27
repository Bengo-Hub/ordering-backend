package ordering

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// orderLineFromInput is the order line for a priced checkout item (validateAndPriceItems stamps
// the variant and catalog facts it carries).
func orderLineFromInput(orderID uuid.UUID, it CreateOrderItemInput) OrderItem {
	return OrderItem{
		OrderID:      orderID,
		InventorySKU: it.InventorySKU,
		VariantID:    variantIDFromMetadata(it.Metadata),
		NameSnapshot: it.Name,
		Quantity:     it.Quantity,
		UnitPrice:    it.UnitPrice,
		TotalPrice:   it.TotalPrice,
		Metadata:     withModifiersMetadata(it.Metadata, it.Modifiers),
	}
}

func orderLinesFromInputs(orderID uuid.UUID, items []CreateOrderItemInput) []OrderItem {
	out := make([]OrderItem, 0, len(items))
	for _, it := range items {
		out = append(out, orderLineFromInput(orderID, it))
	}
	return out
}

// saveOrderLines stores a new order's lines. A line that cannot be saved used to be logged and
// skipped, so the customer paid for an item the kitchen never saw. Now the new order is taken back,
// its stock hold released, and checkout fails before any payment is asked for.
func (s *OrderService) saveOrderLines(ctx context.Context, order *Order, lines []OrderItem) error {
	for i := range lines {
		err := s.repo.CreateOrderItem(ctx, &lines[i])
		if err == nil {
			continue
		}
		s.logger.Error("order line not saved, taking the order back",
			zap.String("order_id", order.ID.String()), zap.String("sku", lines[i].InventorySKU), zap.Error(err))
		s.releaseReservationOnError(ctx, order.TenantID, order.ReservationID)
		if dErr := s.repo.DeleteOrder(context.WithoutCancel(ctx), order.TenantID, order.ID); dErr != nil {
			s.logger.Error("incomplete order not removed", zap.String("order_id", order.ID.String()), zap.Error(dErr))
		}
		return fmt.Errorf("%w: %s could not be added to the order", ErrCheckoutFailed, lines[i].NameSnapshot)
	}
	return nil
}
