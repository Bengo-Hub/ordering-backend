package ordering

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/platform/marketflow"
)

// metaCheckoutConsent is the order metadata key holding what the customer accepted at checkout.
const metaCheckoutConsent = "checkout_consent"

// consentURLMax matches MarketFlow's limit on a metadata value.
const consentURLMax = 200

// crmLinkTimeout bounds one CRM upsert during checkout.
const crmLinkTimeout = 3 * time.Second

// cleanConsent checks the storefront's consent line. A link must be https and short enough to
// keep; the owner is "tenant" or "codevertex". It returns nil when nothing usable was sent, so no
// consent is recorded and no subscription changes.
func cleanConsent(c *CheckoutConsent) *CheckoutConsent {
	if c == nil {
		return nil
	}
	link := func(raw string) string {
		raw = strings.TrimSpace(raw)
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || len(raw) > consentURLMax {
			return ""
		}
		return raw
	}
	out := CheckoutConsent{
		TermsURL:    link(c.TermsURL),
		PrivacyURL:  link(c.PrivacyURL),
		PolicyOwner: strings.ToLower(strings.TrimSpace(c.PolicyOwner)),
		Version:     strings.TrimSpace(c.Version),
	}
	if out.TermsURL == "" && out.PrivacyURL == "" {
		return nil
	}
	if out.PolicyOwner != "tenant" && out.PolicyOwner != "codevertex" {
		out.PolicyOwner = "tenant"
	}
	if len(out.Version) > 40 {
		out.Version = out.Version[:40]
	}
	return &out
}

// consentMetadata is the record kept on the order.
func consentMetadata(c *CheckoutConsent, at time.Time) map[string]interface{} {
	return map[string]interface{}{
		"accepted_at":  at.UTC().Format(time.RFC3339),
		"terms_url":    c.TermsURL,
		"privacy_url":  c.PrivacyURL,
		"policy_owner": c.PolicyOwner,
		"version":      c.Version,
		"source":       "ordering_checkout",
	}
}

// orderConsent reads the consent recorded on the order back for the CRM upsert; nil when none.
func orderConsent(order *Order) *marketflow.Consent {
	if order == nil || order.Metadata == nil {
		return nil
	}
	m, ok := order.Metadata[metaCheckoutConsent].(map[string]interface{})
	if !ok {
		return nil
	}
	str := func(k string) string { s, _ := m[k].(string); return s }
	at, err := time.Parse(time.RFC3339, str("accepted_at"))
	if err != nil {
		return nil
	}
	return &marketflow.Consent{
		TermsURL:    str("terms_url"),
		PrivacyURL:  str("privacy_url"),
		PolicyOwner: str("policy_owner"),
		Version:     str("version"),
		AcceptedAt:  at,
	}
}

// linkCustomer runs right after an order is created, before order.created is published: it keeps
// the consent the customer gave on the order and links the order to the customer's CRM contact,
// passing that consent on. The CRM link must exist before the event goes out, so the "order
// received" notice can find a signed-in customer's phone in the CRM. Best effort: a CRM outage
// never blocks the order (BuildCheckoutResult tries the link again).
func (s *OrderService) linkCustomer(ctx context.Context, order *Order, consent *CheckoutConsent) {
	if c := cleanConsent(consent); c != nil {
		if err := s.stampOrderMetadata(ctx, order, map[string]interface{}{metaCheckoutConsent: consentMetadata(c, time.Now())}); err != nil {
			s.logger.Warn("could not record checkout consent on the order",
				zap.String("order_id", order.ID.String()), zap.Error(err))
		}
	}
	ci := s.orderContactInfo(ctx, order)
	s.linkCRMContact(ctx, order, ci.Email, ci.Phone)
}

// customerBirthday is a signed-in customer's SSO birthday ("DD/MM" or "DD/MM/YYYY"), "" for a
// guest or when the profile has none. Sending "" never clears a birthday the CRM already holds.
func (s *OrderService) customerBirthday(ctx context.Context, order *Order) string {
	if order.CustomerID == nil {
		return ""
	}
	c := order.contact
	if c == nil {
		var err error
		if c, err = s.repo.FindUserByID(ctx, *order.CustomerID); err != nil || c == nil {
			return ""
		}
	}
	return c.Birthday
}

// linkCRMContact upserts the buyer into the CRM (single source of truth, per
// CROSS-SERVICE-DATA-OWNERSHIP.md) with the consent recorded on the order, and keeps the returned
// crm_contact_id on the order. No-op when the order is already linked, the CRM is not configured or
// there is no phone or email.
func (s *OrderService) linkCRMContact(ctx context.Context, order *Order, customerEmail, customerPhone string) {
	if order.CrmContactID != nil || !s.crmClient.Enabled() || (customerPhone == "" && customerEmail == "") {
		return
	}
	name := order.CustomerName
	if name == "" {
		s.enrichOrderContact(ctx, order)
		name = order.CustomerName
	}
	// Checkout waits on this call (at creation and again in BuildCheckoutResult when the first
	// failed), so a slow CRM holds the customer for at most crmLinkTimeout each time.
	cctx, cancel := context.WithTimeout(ctx, crmLinkTimeout)
	defer cancel()
	cid := s.crmClient.UpsertContact(cctx, order.TenantID, customerPhone, customerEmail, name, marketflow.UpsertExtras{
		Consent:  orderConsent(order),
		Birthday: s.customerBirthday(ctx, order),
	})
	if cid == uuid.Nil {
		return
	}
	order.CrmContactID = &cid
	if err := s.repo.UpdateOrder(ctx, order); err != nil {
		s.logger.Warn("failed to persist crm_contact_id on order",
			zap.String("order_id", order.ID.String()), zap.Error(err))
	}
}
