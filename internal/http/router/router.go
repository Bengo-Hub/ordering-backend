package router

import (
	"context"
	ratelimit "github.com/Bengo-Hub/shared-ratelimit"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"go.uber.org/zap"

	httpware "github.com/Bengo-Hub/httpware"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/ordering-backend/internal/config"
	handlers "github.com/bengobox/ordering-backend/internal/http/handlers"
	analyticshandler "github.com/bengobox/ordering-backend/internal/http/handlers/analytics"
	cataloghandler "github.com/bengobox/ordering-backend/internal/http/handlers/catalog"
	compliancehandler "github.com/bengobox/ordering-backend/internal/http/handlers/compliance"
	confighandler "github.com/bengobox/ordering-backend/internal/http/handlers/config"
	fulfilmenthandler "github.com/bengobox/ordering-backend/internal/http/handlers/fulfilment"
	googlebusinesshandler "github.com/bengobox/ordering-backend/internal/http/handlers/googlebusiness"
	identityhandler "github.com/bengobox/ordering-backend/internal/http/handlers/identity"
	marketplacehandler "github.com/bengobox/ordering-backend/internal/http/handlers/marketplace"
	notificationshandler "github.com/bengobox/ordering-backend/internal/http/handlers/notifications"
	orderinghandler "github.com/bengobox/ordering-backend/internal/http/handlers/ordering"
	paymentshandler "github.com/bengobox/ordering-backend/internal/http/handlers/payments"
	promobannerhandler "github.com/bengobox/ordering-backend/internal/http/handlers/promobanner"
	slahandler "github.com/bengobox/ordering-backend/internal/http/handlers/sla"
	ordermw "github.com/bengobox/ordering-backend/internal/http/middleware"
	"github.com/bengobox/ordering-backend/internal/modules/audit"
	"github.com/bengobox/ordering-backend/internal/modules/identity"
	"github.com/bengobox/ordering-backend/internal/modules/security"
	"github.com/bengobox/ordering-backend/internal/modules/tenant"
	"github.com/bengobox/ordering-backend/internal/platform/subscriptions"
	"github.com/google/uuid"
)

// New constructs the chi router with global middleware and base routes.
// mediaFiles, when set, is objectstore's /media handler (local files in development, redirects to
// the media domain for keys with object storage).
func New(
	log *zap.Logger,
	healthHandler *handlers.HealthHandler,
	mediaFiles http.Handler,
	configHandler *confighandler.Handler,
	identityHandler *identityhandler.Handler,
	catalogHandler *cataloghandler.Handler,
	cartHandler *orderinghandler.CartHandler,
	orderHandler *orderinghandler.OrderHandler,
	promoHandler *orderinghandler.PromoHandler,
	loyaltyHandler *orderinghandler.LoyaltyHandler,
	addressHandler *orderinghandler.AddressHandler,
	groupOrderHandler *orderinghandler.GroupOrderHandler,
	paymentHandler *paymentshandler.PaymentHandler,
	paymentMethodHandler *paymentshandler.PaymentMethodHandler,
	paymentWebhookHandler *paymentshandler.WebhookHandler,
	fulfilmentTaskHandler *fulfilmenthandler.TaskHandler,
	fulfilmentWebhookHandler *fulfilmenthandler.WebhookHandler,
	notificationsHandler *notificationshandler.Handler,
	slaHandler *slahandler.Handler,
	analyticsHandler *analyticshandler.Handler,
	complianceHandler *compliancehandler.Handler,
	authenticator *identityhandler.Authenticator,
	authMiddleware *authclient.AuthMiddleware,
	rateLimiter *ratelimit.Limiter,
	auditLogger *audit.Logger,
	securityConfig config.SecurityConfig,
	allowedOrigins []string,
	mediaHandler *handlers.MediaHandler,
	rbacHandler *handlers.RBACHandler,
	tenantSyncer *tenant.Syncer,
	serviceConfigHandler *confighandler.ServiceConfigHandler,
	useCaseHandler *confighandler.UseCaseHandler,
	googleBusinessHandler *googlebusinesshandler.Handler,
	encryptionKeyHandler *confighandler.EncryptionKeyHandler,
	bannerHandler *promobannerhandler.Handler,
	marketplaceHandler *marketplacehandler.Handler,
	tenantExport http.Handler,
	crmLinks http.Handler,
	googleS2S http.Handler,
) http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	// Never chi RealIP: it trusts client-sent True-Client-IP/X-Forwarded-For.
	r.Use(ratelimit.TrustedRealIP)
	r.Use(middleware.Heartbeat("/readyz"))
	r.Use(httpware.RequestID)
	r.Use(httpware.Logging(log))
	r.Use(httpware.Recover(log))

	// Security headers middleware (OWASP compliance)
	if securityConfig.SecurityHeadersEnabled {
		r.Use(security.SecurityHeaders())
	}

	// Request size limiting middleware
	if securityConfig.MaxRequestBodySize > 0 {
		r.Use(security.RequestSizeLimit(securityConfig.MaxRequestBodySize))
	}

	// Input validation middleware (SQL injection, XSS protection)
	if securityConfig.InputValidationEnabled {
		r.Use(security.InputValidation())
	}

	// Content-Type validation for API requests (exempt media upload which uses multipart/form-data)
	r.Use(security.ContentTypeValidationWithExclusions(
		[]string{"/api/v1/media/upload"},
		"application/json",
	))

	// CORS must be applied BEFORE rate limiter so 429 responses include CORS headers
	r.Use(httpware.CORS(httpware.StandardCORS(allowedOrigins)))

	// Global rate limiting by IP (if rate limiter is configured)
	if rateLimiter != nil && securityConfig.RateLimitEnabled {
		r.Use(rateLimiter.MiddlewareWith(ratelimit.IPKey, ratelimit.Options{Name: "ip", Limit: securityConfig.RateLimitRequestsPerMin, Window: time.Minute}))
	}

	// System endpoints (no tenant, no auth)
	r.Get("/healthz", healthHandler.Liveness)
	r.Get("/metrics", healthHandler.Metrics)
	// Tenant export for auth-api's SSO tenant backups; the handler checks INTERNAL_SERVICE_KEY
	// itself (httpware/tenantexport, Options.InternalKey).
	if tenantExport != nil {
		r.Get("/api/v1/s2s/tenant-export", tenantExport.ServeHTTP)
	}
	// Erasure link check for marketflow: the handler is already behind the shared service key.
	// A static prefix, so it wins over the /api/v1/{tenant} routes.
	if crmLinks != nil {
		r.Get("/api/v1/s2s/{tenant}/crm-links/{contactID}", crmLinks.ServeHTTP)
	}
	// The Business Profile for MarketFlow (status, reviews, replies); already behind the
	// service key. Ordering keeps the Google tokens.
	if googleS2S != nil {
		r.Mount("/api/v1/s2s/{tenant}/google", googleS2S)
	}
	r.Get("/v1/docs/*", handlers.SwaggerUI)

	// Image upload: a signed-in user of a tenant only (it was open to anonymous callers before).
	if mediaHandler != nil && authMiddleware != nil {
		r.With(authMiddleware.RequireAuth).Post("/api/v1/media/upload", mediaHandler.Upload)
	}

	// /media: files of local development; with object storage, keys redirect to the media domain.
	if mediaFiles != nil {
		r.Handle("/media/*", http.StripPrefix("/media", mediaFiles))
	}

	// Redirect root path to Swagger documentation
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/v1/docs/", http.StatusMovedPermanently)
	})

	// TenantV2 config: chained extraction from JWT -> headers -> URL param
	tenantCfg := httpware.TenantConfig{
		ClaimsExtractor: func(ctx context.Context) (tenantID, tenantSlug string, isPlatformOwner bool, ok bool) {
			claims, found := authclient.ClaimsFromContext(ctx)
			if !found {
				return "", "", false, false
			}
			return claims.TenantID, claims.GetTenantSlug(), claims.IsPlatformOwner, true
		},
		URLParamFunc: chi.URLParam,
		Required:     true,
	}

	// Domain routes will be mounted on /api/v1/{tenant}.
	r.Route("/api", func(api chi.Router) {
		api.Route("/v1", func(v1 chi.Router) {
			// Apply path-based rate limiting for sensitive endpoints
			if rateLimiter != nil && securityConfig.RateLimitEnabled {
				authLimit := rateLimiter.MiddlewareWith(ratelimit.IPKey, ratelimit.Options{Name: "auth", Limit: securityConfig.RateLimitAuthPerMin, Window: time.Minute})
				paymentLimit := rateLimiter.MiddlewareWith(ratelimit.IPKey, ratelimit.Options{Name: "payments", Limit: securityConfig.RateLimitPaymentPerMin, Window: time.Minute})
				v1.Use(func(next http.Handler) http.Handler {
					authNext, paymentNext := authLimit(next), paymentLimit(next)
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						// Stricter rate limiting for auth endpoints, and for a guest's account
						// request (it sends sign-up codes and takes a password).
						if strings.HasPrefix(r.URL.Path, "/api/v1/") &&
							(strings.Contains(r.URL.Path, "/auth/") || strings.HasSuffix(r.URL.Path, "/guest/account")) {
							authNext.ServeHTTP(w, r)
							return
						}
						// Stricter rate limiting for payment endpoints
						if strings.HasPrefix(r.URL.Path, "/api/v1/") && strings.Contains(r.URL.Path, "/payments/") {
							paymentNext.ServeHTTP(w, r)
							return
						}
						next.ServeHTTP(w, r)
					})
				})
			}

			// Serve OpenAPI spec (public, no auth required, outside tenant scope)
			v1.Get("/openapi.json", handlers.OpenAPIJSON)
			v1.Get("/status", healthHandler.Status)

			// Platform-level marketplace directory (no tenant slug — lists ACROSS
			// tenants for the root landing page). Deliberately outside /{tenant} so it
			// bypasses TenantV2/tenant-sync/auth-skip-wrapper/SubscriptionGate, none of
			// which make sense for a route with no single tenant in scope.
			if marketplaceHandler != nil {
				v1.Get("/marketplace/tenants", marketplaceHandler.ListTenants)
				v1.Get("/marketplace/deals", marketplaceHandler.ListDeals)
			}

			// Google Business Profile OAuth callback (public). Google needs one fixed redirect
			// URI for every tenant, so this sits outside /{tenant}; the signed state names the
			// tenant. Register https://<ordering api host>/api/v1/integrations/google/callback
			// on the Google OAuth client and as GOOGLE_OAUTH_REDIRECT_URL.
			if googleBusinessHandler != nil {
				googleBusinessHandler.RegisterPublicCallback(v1)
			}

			// Tenant-scoped routes
			v1.Route("/{tenant}", func(tenant chi.Router) {
				// The URL names the tenant on every /{tenant} route. Client tenant headers are dropped
				// so a stale X-Tenant-ID (the storefront keeps the last tenant in localStorage) can
				// never scope a request to another tenant than the one in the path.
				tenant.Use(func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						r.Header.Del(httpware.HeaderTenantID)
						r.Header.Del(httpware.HeaderTenantSlug)
						next.ServeHTTP(w, r)
					})
				})

				// Apply auth-service middleware first. Skip only for truly public routes (not /auth/me or
				// /auth/logout). It stores the JWT claims in context: RequirePermissions needs them, and so
				// do TenantV2 and the mismatch check below, which refuse a token used for another tenant
				// only when they can see its claims.
				if authMiddleware != nil {
					tenant.Use(func(next http.Handler) http.Handler {
						return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							path := r.URL.Path
							// Skip auth for public routes: webhooks, tenant config, outlets,
							// catalog GET (public browsing), guest cart, guest checkout, and delivery zones.
							// Do NOT skip /auth/ -- GET /auth/me and POST /auth/logout require a valid JWT.
							// Do NOT skip catalog mutations (POST/PUT/DELETE) -- they need claims for permission checks.
							isPublicCatalog := strings.Contains(path, "/catalog") &&
								!strings.Contains(path, "/catalog/admin") &&
								r.Method == http.MethodGet
							// Public Google endpoints: the OAuth callback (Google redirects here,
							// state-signed) and the review-url deep-link lookup. Admin Google
							// endpoints live under /admin/integrations/google and DO require auth.
							isPublicGoogle := strings.Contains(path, "/integrations/google/callback") ||
								strings.Contains(path, "/integrations/google/review-url")
							// The checkout's payment options (GET /payment-methods only; saved-card
							// routes below it stay signed in). The route signs in optionally.
							isPublicPaymentOptions := r.Method == http.MethodGet &&
								strings.HasSuffix(strings.TrimSuffix(path, "/"), "/payment-methods")
							// Outlets, config, delivery zones and ratings are public to READ only. The
							// substring match used to skip sign-in for writes too, including
							// PUT /admin/outlets/{id}/booking-deposit: the route's own RequireAuth kept no
							// claims, so the tenant guard could not see the caller and a manager of one
							// tenant could change another tenant's outlet (audit 2026-12-02).
							isRead := r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions
							isPublicRead := isRead && (strings.Contains(path, "/config") || strings.Contains(path, "/outlets") ||
								strings.Contains(path, "/zones") || strings.Contains(path, "/ratings"))
							// Nothing under /admin is public, whatever else its path contains.
							isAdmin := strings.Contains(path, "/admin/") || strings.HasSuffix(path, "/admin")
							if isAdmin {
								authMiddleware.RequireAuth(next).ServeHTTP(w, r)
								return
							}
							if strings.Contains(path, "/webhooks/") ||
								isPublicRead ||
								strings.Contains(path, "/promotions/banners") ||
								strings.Contains(path, "/promotions/deals") ||
								strings.Contains(path, "/promotions/top-sellers") ||
								strings.Contains(path, "/cart/guest") ||
								strings.Contains(path, "/cart/fee-breakdown") ||
								strings.Contains(path, "/checkout/guest") ||
								strings.Contains(path, "/orders/guest") ||
								// The guest's account request proves itself with the checkout session.
								(r.Method == http.MethodPost && strings.HasSuffix(path, "/guest/account")) ||
								isPublicGoogle ||
								isPublicPaymentOptions ||
								// Service-to-service routes carry no user JWT; they are guarded by the
								// internal service key on the route itself (OrderHandler /s2s/orders).
								strings.Contains(path, "/s2s/") ||
								isPublicCatalog {
								next.ServeHTTP(w, r)
								return
							}
							authMiddleware.RequireAuth(next).ServeHTTP(w, r)
						})
					})
				}

				// Apply TenantV2 middleware to extract tenant from URL + JWT + headers
				tenant.Use(httpware.TenantV2(tenantCfg))

				// A token minted for one organisation must not act inside another: TenantV2 would
				// otherwise silently scope the request to the token's tenant, so an admin of tenant A
				// reaching /{B}/admin would pass role checks. Platform owners may cross tenants.
				tenant.Use(func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						// Superuser is a role inside one tenant, so it does not cross tenants; only a
						// platform owner may.
						if claims, ok := authclient.ClaimsFromContext(r.Context()); ok && !claims.IsPlatformOwner {
							urlSlug := chi.URLParam(r, "tenant")
							if _, isUUID := uuid.Parse(urlSlug); isUUID != nil && urlSlug != "" {
								if cs := claims.GetTenantSlug(); cs != "" && !strings.EqualFold(cs, urlSlug) {
									http.Error(w, `{"error":"tenant_mismatch","message":"this session belongs to a different organisation"}`, http.StatusForbidden)
									return
								}
							}
						}
						next.ServeHTTP(w, r)
					})
				})

				// Optional outlet context — extracts X-Outlet-ID if present
				tenant.Use(ordermw.OutletContext)

				// JIT tenant sync: ensure tenant exists in local DB when slug is in context.
				// Also backfills tenant ID into context so getTenantID() works for guest users
				// who only have a slug (no JWT → no tenant UUID in claims).
				if tenantSyncer != nil {
					tenant.Use(func(next http.Handler) http.Handler {
						return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							ctx := r.Context()
							slug := httpware.GetTenantSlug(ctx)
							if slug != "" {
								tenantUUID, err := tenantSyncer.SyncTenant(ctx, slug)
								if err != nil {
									log.Warn("tenant sync failed during request", zap.String("tenant_slug", slug), zap.Error(err))
								} else if tid := tenantUUID.String(); tid != "" && tid != "00000000-0000-0000-0000-000000000000" && httpware.GetTenantID(ctx) == "" {
									// Backfill tenant ID for guest requests that only have the slug
									ctx = context.WithValue(ctx, httpware.TenantIDKey, tid)
									r = r.WithContext(ctx)
								}
							}
							next.ServeHTTP(w, r)
						})
					})
				}

				if authMiddleware != nil {
					// Layer 2: Subscription gate — enforces status, grace period, and 402 on hard expiry.
					tenant.Use(subscriptions.SubscriptionGate())
				}

				// Audit logging middleware for mutation endpoints
				if auditLogger != nil {
					tenant.Use(audit.MutationAudit(auditLogger))
				}

				// Public tenant/brand config (no auth)
				if configHandler != nil {
					tenant.Get("/config", configHandler.GetConfig)
				}

				// Public storefront promotions banners (no auth) — thin read-through
				// proxy over pos-api's Promotion source of truth.
				if bannerHandler != nil {
					tenant.Get("/promotions/banners", bannerHandler.ListBanners)
					tenant.Get("/promotions/deals", bannerHandler.ListDeals)
					tenant.Get("/promotions/top-sellers", bannerHandler.ListTopSellers)
				}

				// Register identity routes (auth endpoints are public)
				if identityHandler != nil && authenticator != nil {
					identityHandler.Register(tenant, authenticator)
				}

				// Module gate: block the WHOLE ordering module (reads and writes alike) for a
				// tenant whose plan never included it (e.g. a standalone Inventory/Treasury-only
				// tenant). Distinct from SubscriptionGate above (subscription STATUS, not module
				// membership). Kept OUTSIDE this group: auth/me (registered above, on `tenant`
				// directly) so a non-entitled tenant's frontend can still bootstrap identity, and
				// every genuinely public/guest route (no claims — the auth-skip wrapper above
				// never even runs RequireAuth for these, so RequireServiceAccess passes through
				// unaffected regardless of where it's applied; the explicit exclusion here is only
				// about not gating an authenticated bootstrap call).
				tenant.Group(func(ord chi.Router) {
					ord.Use(authclient.RequireServiceAccess("ordering"))
					ord.Use(subscriptions.RequireGuestEntitlement())
					// Mutations-only annual support-fee gate for a perpetual/one-time-license
					// tenant (e.g. boi-enterprises on POWERSUITE_DUKA_GOLD_ONE_TIME) whose support
					// fee has gone unpaid past its 7-day grace window — independent axis from the
					// subscription gate above (a one-time license never expires, so that gate
					// alone never catches this). No-ops for every tenant without a support-fee
					// obligation at all.
					ord.Use(authclient.RequireSupportFeeCurrentForMutations(7))

					// Register catalog routes (public catalog + admin catalog)
					if catalogHandler != nil && authenticator != nil {
						catalogHandler.Register(ord, authenticator)
					}

					// Register ordering routes (cart, orders, checkout, promo, loyalty, addresses)
					if authenticator != nil {
						if cartHandler != nil {
							cartHandler.Register(ord, authenticator)
						}
						if orderHandler != nil {
							orderHandler.Register(ord, authenticator)
						}
						if promoHandler != nil {
							promoHandler.Register(ord, authenticator)
						}
						if loyaltyHandler != nil {
							loyaltyHandler.Register(ord, authenticator)
						}
						if addressHandler != nil {
							addressHandler.Register(ord, authenticator)
						}
						if groupOrderHandler != nil {
							groupOrderHandler.Register(ord, authenticator)
						}

						// Register payment routes
						if paymentHandler != nil {
							paymentHandler.Register(ord, authenticator)
						}
						if paymentMethodHandler != nil {
							paymentMethodHandler.Register(ord, authenticator)
							// Gateway setup lives in treasury-ui; ordering keeps no proxy for it.
						}
					}

					// Register fulfilment routes (delivery tasks, tracking)
					if fulfilmentTaskHandler != nil {
						fulfilmentTaskHandler.Register(ord, authenticator)
					}

					// Register notifications routes
					if notificationsHandler != nil {
						notificationsHandler.Register(ord, authenticator)
					}

					// Register SLA routes
					if slaHandler != nil {
						slaHandler.Register(ord, authenticator)
					}

					// Register analytics routes
					if analyticsHandler != nil {
						analyticsHandler.Register(ord, authenticator)
					}

					// Register compliance routes
					if complianceHandler != nil {
						complianceHandler.Register(ord, authenticator)
					}

					// Register RBAC routes (role/permission management)
					if rbacHandler != nil {
						rbacHandler.RegisterRoutes(ord, authenticator)
					}

					// Admin service config routes (platform owner / tenant-scoped settings)
					if serviceConfigHandler != nil {
						// PUBLIC: "Review us on Google" deep link for the guest post-rating CTA.
						// No auth (covered by the public-skip list above) — a plain config read.
						ord.Get("/integrations/google/review-url", serviceConfigHandler.GetGoogleReviewURL)

						// PLATFORM defaults + UNMASKED secrets: platform-owner ONLY.
						// RequirePermissions would let tenant admins bypass, so use RequirePlatformOwner.
						// SEC-3 (auth-client v0.10.0): RequirePlatformOwner honors only claims.IsPlatformOwner
						// — a tenant superuser is NOT a platform owner and no longer reaches these routes.
						ord.Route("/admin/service-config", func(adminCfg chi.Router) {
							adminCfg.Use(authenticator.RequirePlatformOwner)
							adminCfg.Get("/", serviceConfigHandler.ListPlatformSettings)
							adminCfg.Put("/{key}", serviceConfigHandler.UpsertPlatformSetting)
						})

						// PLATFORM credential-encryption key management (platform-owner ONLY).
						// GET reports status/fingerprint; PUT rotates the DB key. The raw key
						// is never returned. Same RequirePlatformOwner gate as service-config.
						if encryptionKeyHandler != nil {
							ord.Route("/admin/encryption-key", func(keyCfg chi.Router) {
								keyCfg.Use(authenticator.RequirePlatformOwner)
								keyCfg.Get("/", encryptionKeyHandler.GetEncryptionKey)
								keyCfg.Put("/", encryptionKeyHandler.PutEncryptionKey)
							})
						}

						// Tenant-scoped config (fee-config save path). GET stays read-only;
						// PUT requires config.manage (admin/superuser bypass so tenant admins can save).
						ord.Route("/settings/service-config", func(settingsCfg chi.Router) {
							settingsCfg.Get("/", serviceConfigHandler.ListTenantSettings)
							settingsCfg.With(authenticator.RequirePermissions(identity.PermissionAdminManage)).
								Put("/{key}", serviceConfigHandler.UpsertTenantSetting)
						})
					}

					// Read-only use-case configuration (tenant + per-outlet use_case).
					if useCaseHandler != nil && authenticator != nil {
						ord.With(authenticator.RequirePermissions(identity.Permission("ordering.config.view"))).
							Get("/admin/use-case", useCaseHandler.GetUseCaseConfig)
					}

					// Google Business Profile integration (admin connect/reviews + public callback).
					// Safe when OAuth env is unset: endpoints return 503 "not configured".
					if googleBusinessHandler != nil && authenticator != nil {
						googleBusinessHandler.Register(ord, authenticator)
						googleBusinessHandler.RegisterPlatform(ord, authenticator)
					}

					// Webhook routes (no auth required - use signature verification)
					if paymentWebhookHandler != nil {
						paymentWebhookHandler.Register(ord)
					}
					if fulfilmentWebhookHandler != nil {
						fulfilmentWebhookHandler.Register(ord)
					}
				})
			})
		})
	})

	return r
}
