package ordering

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/ordering-backend/internal/ent"
	"github.com/bengobox/ordering-backend/internal/ent/order"
	"github.com/bengobox/ordering-backend/internal/ent/orderitem"
)

// ApplyItemChange saves a change of an order's items in one transaction: the new totals and
// metadata, and the lines (kept ones with their new quantities, everything else removed, added ones
// created under the ids they carry). The stock reservation is cleared, because it still holds the
// old lines; SetOrderReservation puts the new one on. It returns false and writes nothing when the
// order was touched since readAt or has left the outlet.
func (r *EntRepository) ApplyItemChange(ctx context.Context, o *Order, readAt time.Time, kept, added []OrderItem) (applied bool, err error) {
	tx, err := r.client.Tx(ctx)
	if err != nil {
		return false, fmt.Errorf("item change: begin: %w", err)
	}
	defer func() {
		if !applied {
			_ = tx.Rollback()
		}
	}()

	n, err := tx.Order.Update().
		Where(order.ID(o.ID), order.TenantID(o.TenantID), order.UpdatedAt(readAt),
			order.StatusIn(order.StatusConfirmed, order.StatusPreparing, order.StatusReady)).
		SetSubtotal(o.Subtotal).SetDiscountTotal(o.DiscountTotal).SetTaxTotal(o.TaxTotal).
		SetServiceFee(o.ServiceFee).SetGrandTotal(o.GrandTotal).
		SetLoyaltyPointsEarned(o.LoyaltyPointsEarned).
		SetMetadata(o.Metadata).ClearReservationID().
		Save(ctx)
	if err != nil {
		return false, fmt.Errorf("item change: order: %w", err)
	}
	if n == 0 {
		return false, nil
	}

	gone := tx.OrderItem.Delete().Where(orderitem.OrderID(o.ID))
	if len(kept) > 0 {
		ids := make([]uuid.UUID, 0, len(kept))
		for _, it := range kept {
			ids = append(ids, it.ID)
		}
		gone = gone.Where(orderitem.IDNotIn(ids...))
	}
	if _, err = gone.Exec(ctx); err != nil {
		return false, fmt.Errorf("item change: remove lines: %w", err)
	}
	for _, it := range kept {
		if err = tx.OrderItem.UpdateOneID(it.ID).SetQuantity(it.Quantity).SetTotalPrice(it.TotalPrice).Exec(ctx); err != nil {
			return false, fmt.Errorf("item change: update line: %w", err)
		}
	}
	for i := range added {
		if err = newOrderItem(tx.OrderItem, &added[i]).SetID(added[i].ID).Exec(ctx); err != nil {
			return false, fmt.Errorf("item change: add line: %w", err)
		}
	}
	if err = tx.Commit(); err != nil {
		return false, fmt.Errorf("item change: commit: %w", err)
	}
	return true, nil
}

// newOrderItem is the insert of one order line.
func newOrderItem(items *ent.OrderItemClient, item *OrderItem) *ent.OrderItemCreate {
	b := items.Create().
		SetOrderID(item.OrderID).
		SetInventorySku(item.InventorySKU).
		SetNameSnapshot(item.NameSnapshot).
		SetQuantity(item.Quantity).
		SetUnitPrice(item.UnitPrice).
		SetTotalPrice(item.TotalPrice).
		SetNotes(item.Notes).
		SetNillableVariantID(item.VariantID)
	if item.Metadata != nil {
		b.SetMetadata(item.Metadata)
	}
	return b
}

// SetOrderReservation puts a stock reservation on an order that has none and is not handed over or
// cancelled. It returns false when the order has moved on; the caller then releases the reservation.
func (r *EntRepository) SetOrderReservation(ctx context.Context, tenantID, orderID, reservationID uuid.UUID) (bool, error) {
	n, err := r.client.Order.Update().
		Where(order.ID(orderID), order.TenantID(tenantID), order.ReservationIDIsNil(),
			order.StatusIn(order.StatusConfirmed, order.StatusPreparing, order.StatusReady, order.StatusOutForDelivery)).
		SetReservationID(reservationID).
		Save(ctx)
	return n > 0, err
}
