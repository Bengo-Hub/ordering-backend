package googlebusiness

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/ordering-backend/internal/ent/serviceconfig"
	enttenant "github.com/bengobox/ordering-backend/internal/ent/tenant"
)

// The one-off handover to MarketFlow (owner, 20 December 2026: MarketFlow owns the Business
// Profile connection). MarketFlow's gbp-import command reads this once over the internal network
// with the service key, stores each connection under its own encryption and nobody reconnects.
// The copied refresh tokens were issued to ordering's Google client, so the client goes along.
// This file goes with the rest of the module once the import has run (by 10 January 2027).

// ExportClient is the platform Google client the tokens were issued to.
type ExportClient struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RedirectURL  string `json:"redirect_url"`
}

// ExportConnection is one tenant's connection with its tokens in plain text.
type ExportConnection struct {
	TenantID     uuid.UUID  `json:"tenant_id"`
	TenantSlug   string     `json:"tenant_slug"`
	OutletID     *uuid.UUID `json:"outlet_id,omitempty"`
	AccountID    string     `json:"account_id"`
	LocationID   string     `json:"location_id"` // accounts/{a}/locations/{l}, "" before a location was chosen
	PlaceID      string     `json:"place_id"`
	LocationName string     `json:"location_name"`
	Status       string     `json:"status"`
	ConnectedBy  string     `json:"connected_by"`
	ConnectedAt  *time.Time `json:"connected_at,omitempty"`
	AccessToken  string     `json:"access_token"`
	RefreshToken string     `json:"refresh_token"`
	Expiry       time.Time  `json:"expiry"`
	Scope        string     `json:"scope"`
	ReviewURL    string     `json:"review_url"`
}

// ExportReviewLink is a review link a business pasted in ordering (no connection needed).
type ExportReviewLink struct {
	TenantID   uuid.UUID `json:"tenant_id"`
	TenantSlug string    `json:"tenant_slug"`
	ReviewURL  string    `json:"review_url"`
}

// Export is the whole handover.
type Export struct {
	Client      ExportClient       `json:"client"`
	Connections []ExportConnection `json:"connections"`
	ReviewLinks []ExportReviewLink `json:"review_links"`
	// Skipped names connections whose tokens could not be read, so they are reconnected by hand.
	Skipped []string `json:"skipped"`
}

// Export reads every connection and pasted review link. A connection whose tokens cannot be
// decrypted is named in Skipped rather than failing the whole export.
func (s *Service) Export(ctx context.Context) (Export, error) {
	c := s.oauthClient()
	out := Export{Client: ExportClient{ClientID: c.ClientID, ClientSecret: c.ClientSecret, RedirectURL: c.RedirectURL},
		Connections: []ExportConnection{}, ReviewLinks: []ExportReviewLink{}, Skipped: []string{}}
	rows, err := s.client.GoogleBusinessConnection.Query().All(ctx)
	if err != nil {
		return out, fmt.Errorf("read connections: %w", err)
	}
	slugs := map[uuid.UUID]string{}
	slugOf := func(id uuid.UUID) string {
		if v, ok := slugs[id]; ok {
			return v
		}
		t, err := s.client.Tenant.Query().Where(enttenant.ID(id)).Only(ctx)
		if err != nil {
			slugs[id] = ""
			return ""
		}
		slugs[id] = t.Slug
		return t.Slug
	}
	for _, r := range rows {
		if strings.TrimSpace(r.EncryptedTokens) == "" {
			continue
		}
		tok, err := s.decodeToken(ctx, r.EncryptedTokens)
		if err != nil || tok.RefreshToken == "" {
			out.Skipped = append(out.Skipped, r.TenantID.String())
			continue
		}
		out.Connections = append(out.Connections, ExportConnection{
			TenantID: r.TenantID, TenantSlug: slugOf(r.TenantID), OutletID: r.OutletID,
			AccountID: r.AccountID, LocationID: joinLocationName(r.AccountID, r.LocationID), PlaceID: r.PlaceID,
			LocationName: r.LocationName, Status: r.Status, ConnectedBy: r.ConnectedBy, ConnectedAt: r.ConnectedAt,
			AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, Expiry: tok.Expiry, Scope: tok.Scope,
			ReviewURL: LookupReviewURL(ctx, s.client, r.TenantID),
		})
	}
	links, err := s.client.ServiceConfig.Query().Where(serviceconfig.ConfigKey(ReviewURLConfigKey),
		serviceconfig.TenantIDNotNil(), serviceconfig.Description(reviewURLPasted)).All(ctx)
	if err != nil {
		return out, fmt.Errorf("read review links: %w", err)
	}
	for _, l := range links {
		if l.TenantID == nil || strings.TrimSpace(l.ConfigValue) == "" {
			continue
		}
		out.ReviewLinks = append(out.ReviewLinks, ExportReviewLink{TenantID: *l.TenantID, TenantSlug: slugOf(*l.TenantID),
			ReviewURL: strings.TrimSpace(l.ConfigValue)})
	}
	return out, nil
}
