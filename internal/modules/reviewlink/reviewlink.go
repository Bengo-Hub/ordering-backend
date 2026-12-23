// Package reviewlink finds the tenant's "Review us on Google" link that order pages and order
// messages show. The Business Profile connection itself lives in MarketFlow (owner, 20 December
// 2026); MarketFlow writes the connected location's link to auth-api, so ordering only reads it.
package reviewlink

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/ent"
	"github.com/bengobox/ordering-backend/internal/ent/serviceconfig"
)

// ConfigKey is the key of the link in ordering's tenant service config and in auth-api's tenant
// metadata.
const ConfigKey = "google_review_url"

// writeReviewBase is Google's standard write-a-review link for a Place ID.
const writeReviewBase = "https://search.google.com/local/writereview"

// ErrInvalid is returned when a value is neither a Place ID nor a Google link.
var ErrInvalid = errors.New("enter a Google review link or a Place ID")

// placeIDPattern matches a Google Place ID: 20 to 250 letters, digits, underscores and dashes.
var placeIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{20,250}$`)

// googleHosts are the hosts a review link may point at: Google Search and Maps, and the short
// links a Business Profile hands out ("Ask for reviews").
var googleHosts = map[string]bool{
	"search.google.com": true,
	"www.google.com":    true,
	"google.com":        true,
	"maps.google.com":   true,
	"g.page":            true,
	"maps.app.goo.gl":   true,
	"goo.gl":            true,
	"g.co":              true,
}

// WriteReviewURL builds the write-a-review link for a Place ID.
func WriteReviewURL(placeID string) string {
	return writeReviewBase + "?placeid=" + url.QueryEscape(placeID)
}

// Normalize turns a Place ID or a review link into the link customers open, with the Place ID when
// one is known. Only https links on Google hosts pass, so the button never sends a customer
// anywhere else.
func Normalize(input string) (reviewURL, placeID string, err error) {
	in := strings.TrimSpace(input)
	if in == "" {
		return "", "", ErrInvalid
	}
	if !strings.Contains(in, "/") && !strings.Contains(in, ".") {
		if placeIDPattern.MatchString(in) {
			return WriteReviewURL(in), in, nil
		}
		return "", "", ErrInvalid
	}
	if !strings.Contains(in, "://") {
		in = "https://" + in
	}
	u, perr := url.Parse(in)
	if perr != nil || u.Host == "" {
		return "", "", ErrInvalid
	}
	host := strings.ToLower(u.Hostname())
	if !googleHosts[host] && !strings.HasSuffix(host, ".google.com") {
		return "", "", ErrInvalid
	}
	if u.Scheme == "http" {
		u.Scheme = "https"
	}
	if u.Scheme != "https" || u.User != nil {
		return "", "", ErrInvalid
	}
	q := u.Query()
	for _, k := range []string{"placeid", "place_id"} {
		if v := strings.TrimSpace(q.Get(k)); placeIDPattern.MatchString(v) {
			return WriteReviewURL(v), v, nil
		}
	}
	return u.String(), "", nil
}

// Lookup reads the tenant's own link from ordering's service config, "" when it has none. There is
// no platform-wide default: a shared link would send every tenant's customers to one business.
func Lookup(ctx context.Context, client *ent.Client, tenantID uuid.UUID) string {
	if client == nil || tenantID == uuid.Nil {
		return ""
	}
	cfg, err := client.ServiceConfig.Query().
		Where(serviceconfig.ConfigKey(ConfigKey), serviceconfig.TenantID(tenantID)).
		First(ctx)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(cfg.ConfigValue)
}

// SSO reads the link auth-api keeps on the tenant (one link that the chat widget, Hadia, MarketFlow
// and ordering share, owner 7 December 2026) through the shared tenant cache.
type SSO struct {
	client  *ent.Client
	cache   *sharedcache.Aside
	authURL string
	log     *zap.Logger
}

// NewSSO builds the reader; without a cache or an auth URL it finds nothing.
func NewSSO(client *ent.Client, cache *sharedcache.Aside, authURL string, log *zap.Logger) *SSO {
	return &SSO{client: client, cache: cache, authURL: strings.TrimRight(authURL, "/"), log: log.Named("reviewlink.sso")}
}

// Lookup returns auth-api's link for the tenant, "" when none or when it is not a Google link.
func (s *SSO) Lookup(ctx context.Context, tenantID uuid.UUID) string {
	if s == nil || s.cache == nil || s.authURL == "" || s.client == nil {
		return ""
	}
	t, err := s.client.Tenant.Get(ctx, tenantID)
	if err != nil || t.Slug == "" {
		return ""
	}
	d, err := sharedcache.GetTenantDetails(ctx, s.cache, s.authURL, t.Slug, sharedcache.DefaultTenantTTL)
	if err != nil {
		return ""
	}
	link, _ := d.Metadata[ConfigKey].(string)
	if u, _, err := Normalize(link); err == nil {
		return u
	}
	return ""
}

// Resolve is the link customers see: ordering's own, else auth-api's. It never fails: no link
// means no review button.
func Resolve(ctx context.Context, client *ent.Client, sso *SSO, tenantID uuid.UUID) string {
	if own := Lookup(ctx, client, tenantID); own != "" {
		return own
	}
	return sso.Lookup(ctx, tenantID)
}
