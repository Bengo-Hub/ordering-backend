package ordering

import (
	"testing"
	"time"
)

// Only https links are kept; an unknown owner reads as the business's own policy; nothing usable
// means no consent at all (so no subscription changes).
func TestCleanConsent(t *testing.T) {
	if cleanConsent(nil) != nil {
		t.Fatal("nil must stay nil")
	}
	if cleanConsent(&CheckoutConsent{TermsURL: "http://shop.example/terms", PrivacyURL: "javascript:alert(1)"}) != nil {
		t.Fatal("no https link: want no consent")
	}
	got := cleanConsent(&CheckoutConsent{
		TermsURL:    " https://shop.example/terms ",
		PrivacyURL:  "https://shop.example/privacy",
		PolicyOwner: "someone-else",
	})
	if got == nil || got.TermsURL != "https://shop.example/terms" || got.PolicyOwner != "tenant" {
		t.Fatalf("got %+v", got)
	}
	fallback := cleanConsent(&CheckoutConsent{PrivacyURL: "https://accounts.codevertexafrica.com/privacy", PolicyOwner: "Codevertex"})
	if fallback == nil || fallback.PolicyOwner != "codevertex" || fallback.TermsURL != "" {
		t.Fatalf("got %+v", fallback)
	}
}

// The consent kept on the order is what the CRM upsert sends, accepted time included.
func TestOrderConsentRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)
	c := cleanConsent(&CheckoutConsent{TermsURL: "https://shop.example/terms", PrivacyURL: "https://shop.example/privacy", PolicyOwner: "tenant", Version: "2026-12"})
	order := &Order{Metadata: map[string]interface{}{metaCheckoutConsent: consentMetadata(c, at)}}
	got := orderConsent(order)
	if got == nil || !got.AcceptedAt.Equal(at) || got.PrivacyURL != c.PrivacyURL || got.Version != "2026-12" || got.PolicyOwner != "tenant" {
		t.Fatalf("got %+v", got)
	}
	if orderConsent(&Order{}) != nil {
		t.Fatal("an order without consent must give nil")
	}
}
