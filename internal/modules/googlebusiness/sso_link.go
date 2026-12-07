package googlebusiness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/ent"
)

// The tenant's Google review link also lives in SSO (auth-api tenant metadata google_review_url,
// owner 7 December 2026): one link that the Vera chat widget, Hadia and ordering all use. When a
// tenant connects a Business Profile location, ordering fills that link too, and auth-api keeps a
// link a person pasted instead. When ordering has no link of its own, it shows SSO's.

// SSOLink pushes and reads the SSO review link.
type SSOLink struct {
	client  *ent.Client
	cache   *sharedcache.Aside
	authURL string
	apiKey  string
	http    *http.Client
	log     *zap.Logger
}

// NewSSOLink builds the helper. Without an auth URL or service key it only reads (or does nothing).
func NewSSOLink(client *ent.Client, cache *sharedcache.Aside, authURL, apiKey string, log *zap.Logger) *SSOLink {
	return &SSOLink{client: client, cache: cache, authURL: strings.TrimRight(authURL, "/"), apiKey: apiKey,
		http: &http.Client{Timeout: 5 * time.Second}, log: log.Named("google.sso")}
}

// Push sends the link from a connected location to auth-api. Best effort: three tries with
// backoff and jitter on a network error or 5xx, then a warning; a 4xx is not retried.
func (l *SSOLink) Push(ctx context.Context, tenantID uuid.UUID, reviewURL string) {
	if l == nil || l.authURL == "" || l.apiKey == "" || reviewURL == "" {
		return
	}
	t, err := l.client.Tenant.Get(ctx, tenantID)
	if err != nil || t.Slug == "" {
		l.log.Warn("review link not sent to SSO: tenant unknown", zap.String("tenant_id", tenantID.String()))
		return
	}
	body, _ := json.Marshal(map[string]string{"url": reviewURL})
	endpoint := l.authURL + "/api/v1/s2s/" + url.PathEscape(t.Slug) + "/google-review"
	var last error
	for attempt := 1; attempt <= 3; attempt++ {
		status, err := l.put(ctx, endpoint, body)
		switch {
		case err == nil && status < 300:
			return
		case err == nil && status < 500:
			l.log.Warn("SSO refused the review link", zap.String("tenant", t.Slug), zap.Int("status", status))
			return
		case err != nil:
			last = err
		default:
			last = fmt.Errorf("HTTP %d", status)
		}
		if attempt < 3 {
			wait := time.Duration(attempt*attempt) * 300 * time.Millisecond
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait + time.Duration(rand.Int64N(int64(wait/2)+1))):
			}
		}
	}
	l.log.Warn("review link not sent to SSO after 3 tries", zap.String("tenant", t.Slug), zap.Error(last))
}

func (l *SSOLink) put(ctx context.Context, endpoint string, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", l.apiKey)
	resp, err := l.http.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// Lookup reads SSO's link for the tenant through the shared tenant cache, "" when none.
func (l *SSOLink) Lookup(ctx context.Context, tenantID uuid.UUID) string {
	if l == nil || l.cache == nil || l.authURL == "" {
		return ""
	}
	t, err := l.client.Tenant.Get(ctx, tenantID)
	if err != nil || t.Slug == "" {
		return ""
	}
	d, err := sharedcache.GetTenantDetails(ctx, l.cache, l.authURL, t.Slug, sharedcache.DefaultTenantTTL)
	if err != nil {
		return ""
	}
	link, _ := d.Metadata[ReviewURLConfigKey].(string)
	if u, _, err := NormalizeReviewLink(link); err == nil {
		return u // only an https Google link ever reaches a customer
	}
	return ""
}

// ResolveReviewURL is the link customers see: ordering's own, else SSO's.
func ResolveReviewURL(ctx context.Context, client *ent.Client, sso *SSOLink, tenantID uuid.UUID) string {
	if own := LookupReviewURL(ctx, client, tenantID); own != "" {
		return own
	}
	return sso.Lookup(ctx, tenantID)
}
