package events

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// An order event published under WithCRMContact carries crm_contact_id, so notifications-api can
// find the customer's phone in the CRM when the order has none.
func TestStampCRMContact(t *testing.T) {
	id := uuid.New()
	evt := NewEvent("ordering.order.created", uuid.New(), uuid.New(), map[string]interface{}{"order_id": "o1"})
	stampCRMContact(WithCRMContact(context.Background(), &id), evt)
	if got := evt.Payload["crm_contact_id"]; got != id.String() {
		t.Fatalf("crm_contact_id = %v, want %s", got, id)
	}

	// A payload that already names a contact keeps it.
	other := "already-set"
	evt2 := NewEvent("ordering.order.created", uuid.New(), uuid.New(), map[string]interface{}{"crm_contact_id": other})
	stampCRMContact(WithCRMContact(context.Background(), &id), evt2)
	if evt2.Payload["crm_contact_id"] != other {
		t.Fatalf("an existing crm_contact_id was replaced")
	}

	// No link, nothing added.
	evt3 := NewEvent("ordering.order.created", uuid.New(), uuid.New(), map[string]interface{}{})
	stampCRMContact(WithCRMContact(context.Background(), nil), evt3)
	nilID := uuid.Nil
	stampCRMContact(WithCRMContact(context.Background(), &nilID), evt3)
	if _, ok := evt3.Payload["crm_contact_id"]; ok {
		t.Fatal("crm_contact_id added without a link")
	}
}
