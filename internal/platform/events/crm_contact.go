package events

import (
	"context"

	"github.com/google/uuid"
)

// crmContactKey carries the order's CRM contact id from the order service to Publish.
type crmContactKey struct{}

// WithCRMContact returns a context whose order events carry crm_contact_id, the MarketFlow
// contact the order is linked to. notifications-api uses it to find the customer's phone or email
// when the order itself has none (a signed-in customer whose account has no phone, 14 Dec 2026).
// A nil or zero id leaves ctx unchanged.
func WithCRMContact(ctx context.Context, id *uuid.UUID) context.Context {
	if id == nil || *id == uuid.Nil {
		return ctx
	}
	return context.WithValue(ctx, crmContactKey{}, id.String())
}

// stampCRMContact adds crm_contact_id from ctx to the event payload unless the payload already
// names one.
func stampCRMContact(ctx context.Context, event *Event) {
	id, _ := ctx.Value(crmContactKey{}).(string)
	if id == "" || event == nil {
		return
	}
	if event.Payload == nil {
		event.Payload = map[string]interface{}{}
	}
	if _, set := event.Payload["crm_contact_id"]; !set {
		event.Payload["crm_contact_id"] = id
	}
}
