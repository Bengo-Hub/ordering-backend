package catalog

import (
	"context"
	"testing"

	sharedevents "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// A change to the choices on a dish has no SKU. It is done with at once; any other message without
// one stays an error.
func TestChoiceChangeIsNotAnError(t *testing.T) {
	h := &StockEventHandler{logger: zap.NewNop()}
	send := func(reason string) error {
		return h.handleItemUpdated(context.Background(), &sharedevents.Event{
			TenantID: uuid.New(),
			Payload:  map[string]any{"item_id": uuid.NewString(), "reason": reason},
		})
	}
	if err := send("modifier_option_updated"); err != nil {
		t.Fatalf("a choice change must be accepted: %v", err)
	}
	if err := send(""); err == nil {
		t.Fatal("a message without a SKU and without a reason must stay an error")
	}
}
