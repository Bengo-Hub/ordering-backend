package orderinghandler

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/bengobox/ordering-backend/internal/http/handlers"
	"github.com/bengobox/ordering-backend/internal/modules/ordering"
)

// changeItemsRequest is the body of POST /s2s/orders/{orderId}/items/change. The POS asks for the
// change, because that is where a cashier starts it and a manager approves it.
type changeItemsRequest struct {
	Remove []struct {
		LineID   string `json:"line_id"`
		SKU      string `json:"sku"`
		Quantity int    `json:"quantity"`
	} `json:"remove"`
	Add []OrderItemDTO `json:"add"` // prices sent here are ignored; the catalog decides
	// Settlement says how the customer gets the difference when a paid order gets cheaper.
	Settlement    string   `json:"settlement"` // refund or store_credit
	Reason        string   `json:"reason"`
	ActorName     string   `json:"actor_name"`
	ExpectedTotal *float64 `json:"expected_total"`
	Preview       bool     `json:"preview"`
}

// ChangeOrderItems swaps items on an accepted order and settles the difference.
// @Summary Change a placed order's items
// @Description Takes items off and puts others on, then refunds the difference, grants store credit or opens a balance to collect. With preview nothing is saved. Requires an Idempotency-Key unless it is a preview.
// @Tags S2S Orders
// @Accept json
// @Produce json
// @Param orderId path string true "Order ID"
// @Param body body changeItemsRequest true "Items to take off and add"
// @Success 200 {object} ordering.ItemChangeResult
// @Router /s2s/orders/{orderId}/items/change [post]
func (h *OrderHandler) ChangeOrderItems(w http.ResponseWriter, r *http.Request) {
	tenantID, orderID, ok := tenantAndOrder(w, r)
	if !ok {
		return
	}
	var req changeItemsRequest
	if err := decodeJSON(r, &req); err != nil {
		handlers.RespondError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	in := ordering.ItemChangeInput{
		TenantID: tenantID, OrderID: orderID, Key: r.Header.Get("Idempotency-Key"),
		Add: toCreateOrderItemInputs(req.Add), Settle: req.Settlement, Reason: req.Reason,
		ActorName: req.ActorName, ExpectedTotal: req.ExpectedTotal, Preview: req.Preview,
	}
	for _, line := range req.Remove {
		lineID, err := uuid.Parse(line.LineID)
		if err != nil && line.SKU == "" {
			handlers.RespondError(w, http.StatusBadRequest, "each item to remove needs its line_id or sku")
			return
		}
		in.Remove = append(in.Remove, ordering.LineRemoval{LineID: lineID, SKU: line.SKU, Quantity: line.Quantity})
	}
	if user, err := getUserFromContext(r); err == nil && user != nil {
		in.ActorID = &user.ID
	}
	result, err := h.orderService.ChangeOrderItems(r.Context(), in)
	if err != nil {
		h.handleError(w, err)
		return
	}
	handlers.RespondJSON(w, http.StatusOK, result)
}

// OrderBalance returns what the customer still has to pay before the order is handed over.
func (h *OrderHandler) OrderBalance(w http.ResponseWriter, r *http.Request) {
	tenantID, orderID, ok := tenantAndOrder(w, r)
	if !ok {
		return
	}
	balance, err := h.orderService.CheckOrderBalance(r.Context(), tenantID, orderID)
	if err != nil {
		h.handleError(w, err)
		return
	}
	handlers.RespondJSON(w, http.StatusOK, balance)
}

// tenantAndOrder reads the tenant and the order id of a request, answering 400 when either is bad.
func tenantAndOrder(w http.ResponseWriter, r *http.Request) (tenantID, orderID uuid.UUID, ok bool) {
	tenantID, err := getTenantID(r)
	if err != nil {
		handlers.RespondError(w, http.StatusBadRequest, "invalid tenant")
		return uuid.Nil, uuid.Nil, false
	}
	orderID, err = uuid.Parse(chi.URLParam(r, "orderId"))
	if err != nil {
		handlers.RespondError(w, http.StatusBadRequest, "invalid order ID")
		return uuid.Nil, uuid.Nil, false
	}
	return tenantID, orderID, true
}
