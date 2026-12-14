package marketflow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

func upsertServer(t *testing.T, got *map[string]any) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(got)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": uuid.NewString()})
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "key", zap.NewNop())
}

// With consent the upsert switches email and SMS/WhatsApp on under source "ordering" and keeps
// the terms record in metadata; MarketFlow decides whether an earlier opt-out blocks it.
func TestUpsertContactSendsConsent(t *testing.T) {
	var body map[string]any
	c := upsertServer(t, &body)
	at := time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)
	id := c.UpsertContact(context.Background(), uuid.New(), "+254712345678", "", "Amina Wanjiru", UpsertExtras{Consent: &Consent{
		TermsURL: "https://shop.example/terms", PrivacyURL: "https://shop.example/privacy", PolicyOwner: "tenant", AcceptedAt: at,
	}})
	if id == uuid.Nil {
		t.Fatal("want a contact id")
	}
	if body["source"] != "ordering" || body["subscribed_email"] != true || body["subscribed_sms"] != true || body["consent_at"] != "2026-12-14T09:30:00Z" {
		t.Fatalf("body %v", body)
	}
	meta, _ := body["metadata"].(map[string]any)
	if meta["terms_accepted_at"] != "2026-12-14T09:30:00Z" || meta["privacy_url"] != "https://shop.example/privacy" ||
		meta["terms_source"] != "ordering_checkout" || meta["terms_policy_owner"] != "tenant" {
		t.Fatalf("metadata %v", meta)
	}
	if len(meta) > 10 {
		t.Fatalf("%d metadata keys, MarketFlow takes at most 10", len(meta))
	}
}

// Without consent no subscription field is sent, so the contact's choices stay as they are.
func TestUpsertContactWithoutConsentLeavesSubscriptions(t *testing.T) {
	var body map[string]any
	c := upsertServer(t, &body)
	c.UpsertContact(context.Background(), uuid.New(), "", "a@example.com", "A", UpsertExtras{})
	for _, k := range []string{"subscribed_email", "subscribed_sms", "source", "metadata", "consent_at", "birthday"} {
		if _, ok := body[k]; ok {
			t.Fatalf("%s sent without a value: %v", k, body)
		}
	}
}

// The SSO birthday goes with the upsert; one MarketFlow refuses (400) is dropped and the upsert
// sent again without it, so the order keeps its CRM link.
func TestUpsertContactBirthday(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		if b["birthday"] == "31/02" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": uuid.NewString()})
	}))
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, "key", zap.NewNop())

	if id := c.UpsertContact(context.Background(), uuid.New(), "+254712345678", "", "A", UpsertExtras{Birthday: "14/12"}); id == uuid.Nil || bodies[0]["birthday"] != "14/12" {
		t.Fatalf("id %v body %v", id, bodies[0])
	}
	bodies = nil
	if id := c.UpsertContact(context.Background(), uuid.New(), "+254712345678", "", "A", UpsertExtras{Birthday: "31/02"}); id == uuid.Nil {
		t.Fatal("a refused birthday must not lose the link")
	}
	if len(bodies) != 2 || bodies[1]["birthday"] != nil {
		t.Fatalf("want a second upsert without the birthday, got %v", bodies)
	}
}

// A 5xx is retried a bounded number of times, then given up.
func TestUpsertContactRetriesServerErrorsBounded(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, "key", zap.NewNop())
	if id := c.UpsertContact(context.Background(), uuid.New(), "+254712345678", "", "A", UpsertExtras{}); id != uuid.Nil {
		t.Fatal("want no id")
	}
	if calls != upsertAttempts {
		t.Fatalf("%d calls, want %d", calls, upsertAttempts)
	}
}
