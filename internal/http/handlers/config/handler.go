package config

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	cache "github.com/Bengo-Hub/cache"
	"github.com/bengobox/ordering-backend/internal/ent"
	"github.com/bengobox/ordering-backend/internal/ent/predicate"
	"github.com/bengobox/ordering-backend/internal/ent/serviceconfig"
	"github.com/bengobox/ordering-backend/internal/ent/tenant"
	"github.com/bengobox/ordering-backend/internal/http/handlers"
	"github.com/bengobox/ordering-backend/internal/modules/ordering"
)

// Handler serves public tenant/brand config (no auth required).
type Handler struct {
	log     *zap.Logger
	db      *ent.Client
	cache   *cache.Aside
	authURL string
}

// New constructs a config handler.
// cache and authURL enable loading tenant branding from the shared Redis cache
// (populated by auth-api). Pass nil cache to disable branding enrichment.
func New(log *zap.Logger, db *ent.Client, c *cache.Aside, authURL string) *Handler {
	return &Handler{log: log.Named("config.Handler"), db: db, cache: c, authURL: authURL}
}

// PublicConfigResponse is the public tenant/brand config returned by GET /config.
// This is the single source of truth ordering-frontend uses for ALL tenant display
// concerns (name, logo, colors, and use_case-driven layout selection) — see
// useOrderingConfig/useBrandConfig, which replaced a second, independently-broken
// tenant fetch (shared-ui-lib's TenantBrandingProvider, mounted above the org-slug
// route segment so its slug context was permanently empty).
type PublicConfigResponse struct {
	Name           string            `json:"name"`
	ShortName      string            `json:"short_name"`
	LogoURL        string            `json:"logo_url,omitempty"`
	PrimaryColor   string            `json:"primary_color,omitempty"`
	SecondaryColor string            `json:"secondary_color,omitempty"`
	SupportEmail   string            `json:"support_email,omitempty"`
	SupportPhone   string            `json:"support_phone,omitempty"`
	Tagline        string            `json:"tagline,omitempty"`
	BrandPalette   map[string]string `json:"brand_palette,omitempty"`
	Features       map[string]bool   `json:"features,omitempty"`
	// UseCase/UseCases drive the storefront's per-vertical layout (hospitality vs
	// retail vs services, etc.) — see normalizeOrderingUseCase on the frontend.
	UseCase  string   `json:"use_case,omitempty"`
	UseCases []string `json:"use_cases,omitempty"`
	// App* is the tenant's own name and icon for the ordering app (auth-api
	// tenant metadata service_branding.ordering), e.g. urban-loft's "Urban
	// Eats". Name stays the business name shown on the storefront; the app
	// name drives the browser title, installed PWA label and icon.
	AppName       string `json:"app_name,omitempty"`
	AppShortName  string `json:"app_short_name,omitempty"`
	AppIconURL    string `json:"app_icon_url,omitempty"`
	AppThemeColor string `json:"app_theme_color,omitempty"`
	// PlaceholderNames are the names a guest may not check out under ("customer", "test"),
	// lower case. The storefront checks them inline; guest checkout checks them again.
	PlaceholderNames []string `json:"placeholder_names,omitempty"`
	// TermsURL and PrivacyURL are the policies the checkout line points at: the business's own
	// (auth-api tenant metadata terms_url / privacy_url) first, Codevertex's general ones as the
	// fallback. PolicyOwner says whose they are ("tenant" when the business set either link).
	TermsURL    string `json:"terms_url"`
	PrivacyURL  string `json:"privacy_url"`
	PolicyOwner string `json:"policy_owner"`
}

// Codevertex's general policies, the fallback when a business has none of its own. The privacy
// page is /privacy, not /privacy-policy (which redirects to the account dashboard).
const (
	defaultTermsURL   = "https://accounts.codevertexafrica.com/terms-of-service"
	defaultPrivacyURL = "https://accounts.codevertexafrica.com/privacy"
)

// applyPolicies fills the checkout policy links from tenant metadata, falling back per document
// to Codevertex's. Only https links count as the business's own.
func applyPolicies(resp *PublicConfigResponse, metadata map[string]any) {
	own := func(key string) string {
		s, _ := metadata[key].(string)
		s = strings.TrimSpace(s)
		if !strings.HasPrefix(s, "https://") {
			return ""
		}
		return s
	}
	resp.TermsURL, resp.PrivacyURL, resp.PolicyOwner = own("terms_url"), own("privacy_url"), "tenant"
	if resp.TermsURL == "" && resp.PrivacyURL == "" {
		resp.PolicyOwner = "codevertex"
	}
	if resp.TermsURL == "" {
		resp.TermsURL = defaultTermsURL
	}
	if resp.PrivacyURL == "" {
		resp.PrivacyURL = defaultPrivacyURL
	}
}

// placeholderNames reads the tenant's orders.guest_placeholder_names, then the platform
// default, then the built-in list.
func (h *Handler) placeholderNames(ctx context.Context, tenantID uuid.UUID) []string {
	for _, scope := range []predicate.ServiceConfig{serviceconfig.TenantID(tenantID), serviceconfig.TenantIDIsNil()} {
		cfg, err := h.db.ServiceConfig.Query().
			Where(serviceconfig.ConfigKey(ordering.ConfigKeyGuestPlaceholderNames), scope).
			First(ctx)
		if err == nil {
			if names := ordering.ParsePlaceholderNames(cfg.ConfigValue); len(names) > 0 {
				return names
			}
		}
	}
	return ordering.DefaultGuestPlaceholderNames
}

// serviceBrandingKey is this app's entry in tenant metadata service_branding.
const serviceBrandingKey = "ordering"

// applyServiceBranding copies the tenant's ordering-app naming onto resp.
func applyServiceBranding(resp *PublicConfigResponse, metadata map[string]any) {
	all, ok := metadata["service_branding"].(map[string]any)
	if !ok {
		return
	}
	entry, ok := all[serviceBrandingKey].(map[string]any)
	if !ok {
		return
	}
	str := func(key string) string {
		s, _ := entry[key].(string)
		return s
	}
	resp.AppName = str("name")
	resp.AppShortName = str("short_name")
	resp.AppIconURL = str("icon_url")
	resp.AppThemeColor = str("theme_color")
	if tagline := str("tagline"); tagline != "" {
		resp.Tagline = tagline
	}
}

// GetConfig returns public tenant display name and brand (logo, colors) for the tenant in the URL.
// Public endpoint: no authentication required.
// @Summary Get tenant public config (brand)
// @Description Returns tenant display name and optional brand (logo_url, primary_color, secondary_color) for theming
// @Tags Config
// @Produce json
// @Param tenant path string true "Tenant slug (e.g. urban-loft)"
// @Success 200 {object} config.PublicConfigResponse
// @Failure 404 {object} handlers.ErrorResponse
// @Router /config [get]
func (h *Handler) GetConfig(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "tenant")
	if slug == "" {
		handlers.RespondError(w, http.StatusBadRequest, "tenant slug required")
		return
	}

	ctx := r.Context()
	t, err := h.db.Tenant.Query().
		Where(tenant.SlugEQ(slug)).
		WithSettings().
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			handlers.RespondError(w, http.StatusNotFound, "tenant not found")
			return
		}
		h.log.Error("get tenant config", zap.String("slug", slug), zap.Error(err))
		handlers.RespondError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	resp := PublicConfigResponse{Name: t.Name}
	if resp.Name == "" {
		resp.Name = t.Slug
	}
	applyPolicies(&resp, nil) // Codevertex's until the tenant's own are read below

	// Enrich with branding from Redis-cached auth-api tenant data.
	if h.cache != nil && h.authURL != "" {
		details, err := cache.GetTenantDetails(ctx, h.cache, h.authURL, slug, cache.DefaultTenantTTL)
		if err != nil {
			h.log.Debug("tenant branding cache miss", zap.String("slug", slug), zap.Error(err))
		} else {
			branding := cache.GetTenantBranding(details)
			resp.LogoURL = branding.LogoURL
			resp.PrimaryColor = branding.PrimaryColor
			resp.SecondaryColor = branding.SecondaryColor
			resp.SupportEmail = branding.Email
			resp.SupportPhone = branding.Phone
			if branding.Name != "" {
				resp.Name = branding.Name
			}
			resp.UseCase = details.UseCase
			resp.UseCases = details.UseCases
			if tagline, ok := details.Metadata["tagline"].(string); ok {
				resp.Tagline = tagline
			}
			applyServiceBranding(&resp, details.Metadata)
			applyPolicies(&resp, details.Metadata)
			// Populate brand_palette from all brand colors
			if details.BrandColors != nil {
				resp.BrandPalette = make(map[string]string)
				for k, v := range details.BrandColors {
					if s, ok := v.(string); ok {
						resp.BrandPalette[k] = s
					}
				}
			}
		}
	}

	// Ordering-specific features from settings (service-owned data)
	if t.Edges.Settings != nil {
		st := t.Edges.Settings
		if st.Features != nil {
			resp.Features = make(map[string]bool)
			for k, v := range st.Features {
				if b, ok := v.(bool); ok {
					resp.Features[k] = b
				}
			}
		}
	}

	resp.PlaceholderNames = h.placeholderNames(ctx, t.ID)

	defaultShortName(&resp)
	handlers.RespondJSON(w, http.StatusOK, resp)
}

// defaultShortName fills short_name from the display name once auth-api's branding is applied.
// The storefront shows short_name as its headline, so it is never the URL slug.
func defaultShortName(resp *PublicConfigResponse) {
	if resp.ShortName == "" {
		resp.ShortName = resp.Name
	}
}
