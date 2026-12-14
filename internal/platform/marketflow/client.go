package marketflow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Client is an S2S client for the MarketFlow CRM API. The CRM is the single source of truth for
// customer contact data (per shared-docs CROSS-SERVICE-DATA-OWNERSHIP.md); ordering stores only the
// returned crm_contact_id reference on the order, never customer PII.
type Client struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
	log        *zap.Logger
}

// NewClient creates a MarketFlow S2S client. baseURL is MARKETFLOW_API_URL; apiKey is the shared
// INTERNAL_SERVICE_KEY. When baseURL is empty the client is disabled (Enabled() == false) and all
// calls are graceful no-ops.
func NewClient(baseURL, apiKey string, log *zap.Logger) *Client {
	return &Client{
		baseURL:    baseURL,
		apiKey:     apiKey,
		httpClient: &http.Client{Timeout: 8 * time.Second},
		log:        log.Named("marketflow-client"),
	}
}

// Enabled reports whether the client is configured (base URL set).
func (c *Client) Enabled() bool { return c != nil && c.baseURL != "" }

type upsertContactRequest struct {
	TenantID  string `json:"tenant_id"`
	Phone     string `json:"phone,omitempty"`
	Email     string `json:"email,omitempty"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	// Consent fields, sent only when the customer accepted the terms at checkout. MarketFlow
	// records consent_source "ordering_consent" and never switches a channel back on for someone
	// who opted out of it.
	Source          string            `json:"source,omitempty"`
	SubscribedEmail *bool             `json:"subscribed_email,omitempty"`
	SubscribedSMS   *bool             `json:"subscribed_sms,omitempty"`
	ConsentAt       string            `json:"consent_at,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	Birthday        string            `json:"birthday,omitempty"`
}

// Consent is what the customer agreed to by placing the order: the business's terms and privacy
// policy (or Codevertex's when the business has none), which also turns on order notices and
// offers by email, SMS and WhatsApp. They can opt out at any time.
type Consent struct {
	TermsURL    string
	PrivacyURL  string
	PolicyOwner string // "tenant" or "codevertex"
	Version     string // optional document version
	AcceptedAt  time.Time
}

// metadata is the consent record kept on the CRM contact (short strings, see MarketFlow's
// upsertMeta limits: 10 keys, 200 characters).
func (c Consent) metadata() map[string]string {
	m := map[string]string{
		"terms_accepted_at":  c.AcceptedAt.UTC().Format(time.RFC3339),
		"terms_source":       "ordering_checkout",
		"terms_policy_owner": c.PolicyOwner,
	}
	if c.TermsURL != "" {
		m["terms_url"] = c.TermsURL
	}
	if c.PrivacyURL != "" {
		m["privacy_url"] = c.PrivacyURL
	}
	if c.Version != "" {
		m["terms_version"] = c.Version
	}
	return m
}

type upsertContactResponse struct {
	ID string `json:"id"`
}

// UpsertContact creates or returns the existing MarketFlow contact, keyed by phone and/or email
// (the CRM's per-tenant unique keys). Sending both covers guests (phone) and authenticated/SSO
// customers (often email-only). Returns uuid.Nil on any error or when disabled — callers must treat
// the link as optional and never block the order on it.
//
// extra.Consent is nil when the customer saw no terms line (an older storefront): the contact's
// subscriptions are then left as they are. extra.Birthday ("DD/MM" or "DD/MM/YYYY") only fills a
// contact that has none; MarketFlow never replaces or clears one.
func (c *Client) UpsertContact(ctx context.Context, tenantID uuid.UUID, phone, email, fullName string, extra UpsertExtras) uuid.UUID {
	if !c.Enabled() || (phone == "" && email == "") {
		return uuid.Nil
	}

	firstName, lastName := splitName(fullName)
	body := upsertContactRequest{
		TenantID:  tenantID.String(),
		Phone:     phone,
		Email:     email,
		FirstName: firstName,
		LastName:  lastName,
		Birthday:  extra.Birthday,
	}
	if consent := extra.Consent; consent != nil {
		on := true
		body.Source = "ordering"
		body.SubscribedEmail, body.SubscribedSMS = &on, &on
		body.ConsentAt = consent.AcceptedAt.UTC().Format(time.RFC3339)
		body.Metadata = consent.metadata()
	}

	id, status := c.upsertWithRetry(ctx, body)
	if status == http.StatusBadRequest && body.Birthday != "" {
		// A birthday MarketFlow refuses (31/02) must not cost the order its CRM link.
		c.log.Warn("marketflow: upsert refused with the birthday, sending without it")
		body.Birthday = ""
		id, _ = c.upsertWithRetry(ctx, body)
	}
	return id
}

// UpsertExtras are the optional parts of an upsert.
type UpsertExtras struct {
	Consent  *Consent
	Birthday string
}

// upsertAttempts bounds the tries for one upsert; a network error or a 5xx is retried after a
// short wait with jitter, anything else is final. The caller's context still caps the total.
const upsertAttempts = 2

// upsertWithRetry posts the upsert. It returns the contact id (uuid.Nil on failure) and the last
// HTTP status (0 when no response came back).
func (c *Client) upsertWithRetry(ctx context.Context, body upsertContactRequest) (uuid.UUID, int) {
	payload, _ := json.Marshal(body)
	status := 0
	for attempt := 1; attempt <= upsertAttempts; attempt++ {
		var id uuid.UUID
		id, status = c.upsertOnce(ctx, payload)
		if id != uuid.Nil || (status != 0 && status < 500) || attempt == upsertAttempts {
			return id, status
		}
		wait := 200*time.Millisecond + time.Duration(rand.Int64N(int64(200*time.Millisecond)))
		select {
		case <-ctx.Done():
			return uuid.Nil, status
		case <-time.After(wait):
		}
	}
	return uuid.Nil, status
}

func (c *Client) upsertOnce(ctx context.Context, payload []byte) (uuid.UUID, int) {
	url := fmt.Sprintf("%s/api/v1/internal/contacts/upsert", c.baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		c.log.Warn("marketflow: build upsert request failed", zap.Error(err))
		return uuid.Nil, http.StatusBadRequest
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.log.Warn("marketflow: upsert contact request failed", zap.Error(err))
		return uuid.Nil, 0
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		c.log.Warn("marketflow: upsert contact unexpected status", zap.Int("status", resp.StatusCode))
		return uuid.Nil, resp.StatusCode
	}

	var result upsertContactResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		c.log.Warn("marketflow: decode upsert response failed", zap.Error(err))
		return uuid.Nil, resp.StatusCode
	}
	id, err := uuid.Parse(result.ID)
	if err != nil {
		return uuid.Nil, resp.StatusCode
	}
	return id, resp.StatusCode
}

// splitName splits "First Last" into (firstName, lastName); a single word is the first name.
func splitName(fullName string) (string, string) {
	for i, ch := range fullName {
		if ch == ' ' {
			return fullName[:i], fullName[i+1:]
		}
	}
	return fullName, ""
}
