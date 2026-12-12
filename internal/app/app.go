package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	ratelimit "github.com/Bengo-Hub/shared-ratelimit"
	"net/http"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware"
	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/Bengo-Hub/httpware/tenantexport"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/bengobox/ordering-backend/internal/config"
	"github.com/bengobox/ordering-backend/internal/ent"
	"github.com/bengobox/ordering-backend/internal/ent/migrate"
	entoutlet "github.com/bengobox/ordering-backend/internal/ent/outlet"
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
	httprouter "github.com/bengobox/ordering-backend/internal/http/router"
	"github.com/bengobox/ordering-backend/internal/modules/analytics"
	"github.com/bengobox/ordering-backend/internal/modules/audit"
	"github.com/bengobox/ordering-backend/internal/modules/catalog"
	"github.com/bengobox/ordering-backend/internal/modules/compliance"
	"github.com/bengobox/ordering-backend/internal/modules/fulfilment"
	"github.com/bengobox/ordering-backend/internal/modules/googlebusiness"
	"github.com/bengobox/ordering-backend/internal/modules/identity"
	"github.com/bengobox/ordering-backend/internal/modules/notifications"
	"github.com/bengobox/ordering-backend/internal/modules/ordering"
	"github.com/bengobox/ordering-backend/internal/modules/payments"
	"github.com/bengobox/ordering-backend/internal/modules/rbac"
	"github.com/bengobox/ordering-backend/internal/modules/sla"
	"github.com/bengobox/ordering-backend/internal/modules/tenant"
	"github.com/bengobox/ordering-backend/internal/platform/authaccount"
	"github.com/bengobox/ordering-backend/internal/platform/database"
	"github.com/bengobox/ordering-backend/internal/platform/events"
	"github.com/bengobox/ordering-backend/internal/platform/inventory"
	"github.com/bengobox/ordering-backend/internal/platform/logistics"
	"github.com/bengobox/ordering-backend/internal/platform/marketflow"
	"github.com/bengobox/ordering-backend/internal/platform/marketplace"
	extnotifications "github.com/bengobox/ordering-backend/internal/platform/notifications"
	"github.com/bengobox/ordering-backend/internal/platform/posdiscounts"
	"github.com/bengobox/ordering-backend/internal/platform/posloyalty"
	"github.com/bengobox/ordering-backend/internal/platform/posreports"
	"github.com/bengobox/ordering-backend/internal/platform/subscriptions"
	"github.com/bengobox/ordering-backend/internal/platform/superset"
	"github.com/bengobox/ordering-backend/internal/platform/treasury"
	"github.com/bengobox/ordering-backend/internal/shared/logger"
)

type App struct {
	cfg             *config.Config
	log             *zap.Logger
	httpServer      *http.Server
	db              dbCloser
	cache           cacheCloser
	events          eventCloser
	orm             *ent.Client
	outboxPublisher *eventslib.OutboxPoller
}

type dbCloser interface {
	Ping(context.Context) error
	Close()
}

type cacheCloser interface {
	Close() error
}

type eventCloser interface {
	Drain() error
	Close()
}

// New initialises the application with all infrastructure dependencies wired.
// tenantExportHandler serves auth-api's SSO tenant backups (httpware/tenantexport). Nil without an
// INTERNAL_SERVICE_KEY, so the export is never reachable unauthenticated.
func tenantExportHandler(db *sql.DB, internalKey string) http.Handler {
	if internalKey == "" {
		return nil
	}
	return tenantexport.Handler(db, tenantexport.Options{Service: "ordering", InternalKey: internalKey})
}

// googleS2SRouter is the Business Profile for other services behind the shared service key; nil
// without a key, so it is never reachable unauthenticated.
func googleS2SRouter(h *googlebusinesshandler.Handler, internalKey string) http.Handler {
	if internalKey == "" || h == nil {
		return nil
	}
	r := chi.NewRouter()
	r.Use(httpware.RequireServiceKey(internalKey))
	h.RegisterS2S(r)
	return r
}

func New(ctx context.Context) (*App, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}

	log, err := logger.New(cfg.App.Env)
	if err != nil {
		return nil, fmt.Errorf("app: logger init: %w", err)
	}

	dbPool, err := database.NewPool(ctx, cfg.Postgres)
	if err != nil {
		return nil, fmt.Errorf("app: postgres init: %w", err)
	}

	redisClient, redisErr := sharedcache.NewRedis(ctx, sharedcache.RedisConfig{
		Addr: cfg.Redis.Addr, Username: cfg.Redis.Username, Password: cfg.Redis.Password, DB: cfg.Redis.DB,
	})
	if redisErr != nil {
		log.Warn("app: redis not reachable at startup", zap.Error(redisErr))
	}
	// Scheduled jobs run once per period fleet-wide (sharedcache.ClaimPeriod).
	sharedcache.SetLeaseClient(redisClient)

	natsConn, err := events.Connect(cfg.Events)
	if err != nil {
		log.Warn("app: nats connect failed", zap.Error(err))
	}
	if natsConn != nil {
		// Drop revoked/rotated API keys from every validator on this pod at once.
		_ = eventslib.NewBroadcaster(log, natsConn, "auth").Subscribe("apikey.changed", func(m eventslib.BroadcastMessage) {
			authclient.InvalidateAPIKeyHash(string(m.Data))
		})
	}

	healthHandler := handlers.NewHealthHandler(log, dbPool, redisClient, natsConn)

	sqlDB, err := sql.Open("pgx", cfg.Postgres.URL)
	if err != nil {
		return nil, fmt.Errorf("app: ent driver init: %w", err)
	}
	// Configure connection pooling for optimal performance
	sqlDB.SetMaxIdleConns(cfg.Postgres.MaxIdleConns)
	sqlDB.SetMaxOpenConns(cfg.Postgres.MaxOpenConns)
	sqlDB.SetConnMaxLifetime(cfg.Postgres.ConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)

	log.Info("app: database connection pool configured",
		zap.Int("max_open_conns", cfg.Postgres.MaxOpenConns),
		zap.Int("max_idle_conns", cfg.Postgres.MaxIdleConns),
		zap.Duration("conn_max_lifetime", cfg.Postgres.ConnMaxLifetime))

	drv := entsql.OpenDB(dialect.Postgres, sqlDB)
	ormClient := ent.NewClient(ent.Driver(drv))
	if cfg.Postgres.RunMigrations {
		if err := ormClient.Schema.Create(ctx, schema.WithDir(migrate.Dir)); err != nil {
			return nil, fmt.Errorf("app: ent schema create: %w", err)
		}
		log.Info("app: versioned migrations applied (POSTGRES_RUN_MIGRATIONS=true)")
	}

	// One plan check for this service: a tenant whose plan does not cover ordering gets no store, no
	// projected catalog and no synced users or outlets. Outages fail open; no subscription does not.
	entitlements := authclient.NewEntitlementClient(cfg.Subscriptions.ServiceURL, cfg.Subscriptions.APIKey)
	orderingEntitled := func(ctx context.Context, tenantID string) bool {
		return entitlements.UsesService(ctx, tenantID, "ordering")
	}
	subscriptions.SetGuestEntitlement(orderingEntitled)

	identityRepo := identity.NewEntRepository(ormClient)
	tenantSyncer := tenant.NewSyncer(ormClient, cfg.Auth.ServiceURL)
	identitySvc, err := identity.NewService(identityRepo, cfg.Auth, log, tenantSyncer)
	if err != nil {
		return nil, fmt.Errorf("app: identity service init: %w", err)
	}

	// Initialize auth-service JWT validator
	var validator *authclient.Validator
	var authMiddleware *authclient.AuthMiddleware
	if cfg.Auth.ServiceURL != "" {
		jwksURL := fmt.Sprintf("%s/api/v1/.well-known/jwks.json", cfg.Auth.ServiceURL)
		authConfig := authclient.DefaultConfig(
			jwksURL,
			cfg.Auth.Issuer,
			cfg.Auth.Audience,
		)
		authConfig.CacheTTL = cfg.Auth.JWKSCacheTTL
		authConfig.RefreshInterval = cfg.Auth.JWKSRefreshInterval
		authConfig.RedisClient = redisClient
		validator, err = authclient.NewValidator(authConfig)
		if err != nil {
			return nil, fmt.Errorf("auth validator init: %w", err)
		}

		// Initialize API key validator if enabled
		if cfg.Auth.EnableAPIKeyAuth {
			apiKeyValidator := authclient.NewAPIKeyValidator(cfg.Auth.ServiceURL, nil)
			authMiddleware = authclient.NewAuthMiddlewareWithAPIKey(validator, apiKeyValidator)
		} else {
			authMiddleware = authclient.NewAuthMiddleware(validator)
		}

		// Initialize JetStream durable subscribers for outlet sync and subscription cache.
		if natsConn != nil {
			// Outlet sync: auth.outlet.* JetStream events → local outlet projections.
			// Replaces the legacy plain-NATS auth.tenant.branch.created subscription.
			branchSub := tenant.NewBranchSubscriber(ormClient, log)
			branchSub.SetEntitlementGate(orderingEntitled)
			if err := branchSub.Start(natsConn); err != nil {
				log.Error("failed to start outlet event subscriber", zap.Error(err))
			}

			// Invalidate tenant branding cache when subscription changes so new plan
			// is reflected in subsequent JWT-enriched responses without a restart.
			subCacheSub := subscriptions.NewCacheSubscriber(redisClient, "", log)
			if err := subCacheSub.Start(natsConn); err != nil {
				log.Warn("app: failed to start subscription cache subscriber", zap.Error(err))
			}
		}
	}

	// RBAC service is initialized later (line ~376) but we need a reference for the identity handler.
	// Create it early — the rbac repo is created just before the router call anyway.
	rbacRepoForIdentity := rbac.NewEntRepository(ormClient)
	rbacSvcForIdentity := rbac.NewService(rbacRepoForIdentity, log, tenantSyncer)
	identityHandler := identityhandler.New(log, identitySvc, rbacSvcForIdentity)
	authenticator := identityhandler.NewAuthenticator(log, identitySvc, validator)

	// Public tenant/brand config handler (no auth).
	// Uses shared cache (cache-aside via auth-api) for tenant branding.
	tenantCache := sharedcache.New(redisClient, log)
	configHandler := confighandler.New(log, ormClient, tenantCache, cfg.Auth.ServiceURL)

	// Admin service config handler for platform/tenant-level configuration CRUD.
	// The tenant's Google review link in SSO: filled when a location is connected, and shown
	// when ordering has no link of its own (owner, 7 December 2026).
	ssoReviewLink := googlebusiness.NewSSOLink(ormClient, tenantCache, cfg.Auth.ServiceURL, cfg.Auth.AuthServiceAPIKey, log)
	serviceConfigHandler := confighandler.NewServiceConfigHandler(ormClient, log).WithSSOReviewLink(ssoReviewLink)

	// Read-only use-case configuration handler (tenant + per-outlet use_case).
	useCaseHandler := confighandler.NewUseCaseHandler(ormClient, log)

	// Google Business Profile integration (reviews + connect). INERT until the operator
	// sets GOOGLE_OAUTH_CLIENT_ID/SECRET/REDIRECT_URL — IsConfigured() gates every endpoint.
	googleOAuthCfg := googlebusiness.NewOAuthConfig(
		cfg.Google.OAuthClientID,
		cfg.Google.OAuthClientSecret,
		cfg.Google.OAuthRedirectURL,
	)
	// Shared credential-encryption KeyProvider (DB-first, env-fallback, dev-last).
	// The same instance backs token encryption-at-rest and the platform encryption-key
	// endpoints so a key rotation invalidates a single cache.
	encryptionKeyProvider := googlebusiness.NewKeyProvider(ormClient)
	googleBusinessSvc := googlebusiness.NewService(ormClient, googleOAuthCfg, cfg.Google.FrontendIntegrationsURL, log, encryptionKeyProvider).WithSSO(ssoReviewLink)
	googleBusinessHandler := googlebusinesshandler.NewHandler(log, googleBusinessSvc)
	// New-review pushes need the topic, the push audience and the push service account; a
	// partial setup keeps them off so Google is never pointed at an endpoint that refuses it.
	if pushVerifier := googlebusiness.NewPushVerifier(cfg.Google.PubSubAudience, cfg.Google.PubSubServiceAccount); pushVerifier != nil && cfg.Google.PubSubTopic != "" {
		googleBusinessSvc.WithPubSub(cfg.Google.PubSubTopic)
		googleBusinessHandler.WithPushVerifier(pushVerifier)
		log.Info("app: google review notifications on")
	}

	// Platform-owner credential-encryption key management (GET/PUT /admin/encryption-key).
	encryptionKeyHandler := confighandler.NewEncryptionKeyHandler(ormClient, encryptionKeyProvider, log)
	if googleOAuthCfg.IsConfigured() {
		log.Info("app: Google Business Profile integration enabled")
	} else {
		log.Info("app: Google Business Profile integration inert (GOOGLE_OAUTH_* not set)")
	}

	// Initialize cache service for catalog read caching
	// Shared cache-aside (single-flight misses, size guard) for catalog/banner/marketplace reads.
	cacheSvc := sharedcache.New(redisClient, log)

	// Initialize inventory client (for stock availability, reservations, and catalog proxy)
	inventoryClient := inventory.NewClient(cfg.Inventory, log)

	// Initialize catalog module (proxy model: inventory-api + local overrides)
	// Shared platform object storage (httpware/objectstore): menu override and outlet pictures under
	// ordering/<tenant>/<type>/...; local development keeps files under MEDIA_ROOT.
	handlers.RegisterMediaTypes()
	mediaStore, err := objectstore.New("ordering", objectstore.FromEnv())
	if err != nil {
		return nil, fmt.Errorf("object storage: %w", err)
	}

	catalogProxySvc := catalog.NewProxyService(ormClient, inventoryClient, cacheSvc, log)
	catalogProxySvc.SetMedia(mediaStore)
	catalogProxySvc.SetAuthURL(cfg.Auth.ServiceURL)
	catalogHandler := cataloghandler.New(log, catalogProxySvc, ormClient)

	// Initialize subscriptions client (for subscription enforcement on order creation)
	subscriptionsClient := subscriptions.NewClient(cfg.Subscriptions, log)
	subscriptions.SetLiveLimitLookup(subscriptionsClient.LiveLimit)

	// Initialize ordering module
	orderingRepo := ordering.NewEntRepository(ormClient).WithDB(sqlDB)
	cartSvc := ordering.NewCartService(orderingRepo, catalogProxySvc, log)
	promoSvc := ordering.NewPromoService(orderingRepo, log)
	loyaltySvc := ordering.NewLoyaltyService(orderingRepo, log)
	// pos-api is the loyalty source of truth (balances keyed on tenant + customer_phone). Mirror
	// earn/redeem to it over S2S (best-effort); the local LoyaltyAccount remains a legacy fallback.
	posLoyaltyClient := posloyalty.NewClient(cfg.POS.ServiceURL, cfg.POS.APIKey, log)
	loyaltySvc.SetPOSLoyaltyClient(posLoyaltyClient)
	if posLoyaltyClient.Enabled() {
		log.Info("app: pos-api loyalty mirror enabled (pos-api is loyalty SoT)")
	} else {
		log.Info("app: pos-api loyalty mirror disabled (INTERNAL_SERVICE_KEY unset); using local balance only")
	}

	// Storefront promotions banner — thin read-through proxy over pos-api's Promotion
	// records (reuses the same POS S2S config as the loyalty client above).
	posDiscountsClient := posdiscounts.NewClient(cfg.POS.ServiceURL, cfg.POS.APIKey, log)
	// Storefront "Top Deals" (real best-sellers, not discounts) — thin read-through proxy over
	// pos-api's own sales-by-sku aggregate, same POS S2S config.
	posReportsClient := posreports.NewClient(cfg.POS.ServiceURL, cfg.POS.APIKey, log)
	bannerHandler := promobannerhandler.New(log, ormClient, posDiscountsClient, posReportsClient, cacheSvc)
	// Same client also evaluates promo codes against pos-api's discount SoT (schedule/meal_period/
	// scope/BOGO) — see PromoService.ValidatePromoCode's doc comment for the fallback behavior
	// when this is disabled.
	promoSvc.SetDiscountsClient(posDiscountsClient)
	if posDiscountsClient.Enabled() {
		log.Info("app: pos-api storefront promotions banner proxy enabled")
	} else {
		log.Info("app: pos-api storefront promotions banner proxy disabled (INTERNAL_SERVICE_KEY unset)")
	}

	// Platform marketplace directory (no tenant slug — the root landing page) — thin
	// read-through proxy over auth-api's public tenant directory.
	marketplaceClient := marketplace.NewClient(cfg.Auth.ServiceURL, cfg.Auth.AuthServiceAPIKey, log)
	// The deals feed reads every listed store's live promotions from pos-api in one call and
	// resolves them to products through the same cached catalogue proxy the storefront uses.
	marketplaceHandler := marketplacehandler.New(log, marketplaceClient, posDiscountsClient, catalogProxySvc, cacheSvc)
	feeSvc := ordering.NewFeeService(orderingRepo, log)
	addressSvc := ordering.NewAddressService(orderingRepo, log)
	orderSvc := ordering.NewOrderService(orderingRepo, cartSvc, promoSvc, loyaltySvc, feeSvc, inventoryClient, subscriptionsClient, catalogProxySvc, log)

	// Start order scheduler for scheduled delivery flow
	orderScheduler := ordering.NewOrderScheduler(log, orderSvc)
	go orderScheduler.Start(ctx)
	log.Info("app: order scheduler started (scheduled delivery flow)")

	// Start cart cleanup job (expires stale carts every 15 minutes)
	cartCleanupJob := ordering.NewCartCleanupJob(orderingRepo, log)
	go cartCleanupJob.Start(ctx)
	log.Info("app: cart cleanup job started (15-minute interval)")

	groupOrderSvc := ordering.NewGroupOrderService(orderingRepo, log)

	// Create ordering handlers
	cartHandler := orderinghandler.NewCartHandler(log, cartSvc, feeSvc)
	orderHandler := orderinghandler.NewOrderHandler(log, orderSvc)
	// auth-api account client: a guest's optional account after checkout, and the verified
	// phone used to link past guest orders to a new customer.
	accountClient := authaccount.NewClient(cfg.Auth.ServiceURL, cfg.Auth.AuthServiceAPIKey, cfg.Auth.SSOClientID, log)
	orderHandler.SetGuestAccountClient(accountClient)
	promoHandler := orderinghandler.NewPromoHandler(log, promoSvc, cartSvc)
	loyaltyHandler := orderinghandler.NewLoyaltyHandler(log, loyaltySvc)
	addressHandler := orderinghandler.NewAddressHandler(log, addressSvc)
	groupOrderHandler := orderinghandler.NewGroupOrderHandler(log, groupOrderSvc)

	// Initialize payments module (treasury-api is source of truth; ordering only keeps payment_intent_id on Order)
	treasuryClient := treasury.NewClient(cfg.Treasury, log)
	orderSvc.SetTreasuryClient(treasuryClient)

	// MarketFlow CRM client — single source of truth for customer contact data. Disabled (no-op)
	// when MARKETFLOW_API_URL is unset; ordering then creates orders without a crm_contact_id.
	crmClient := marketflow.NewClient(cfg.Marketflow.ServiceURL, cfg.Marketflow.APIKey, log)
	orderSvc.SetCrmClient(crmClient)
	// The order-completed and order-delivered events carry the tenant's Google review
	// link so the customer message can offer "Review us on Google".
	orderSvc.SetReviewURLLookup(func(ctx context.Context, tenantID uuid.UUID) string {
		return googlebusiness.ResolveReviewURL(ctx, ormClient, ssoReviewLink, tenantID)
	})
	if crmClient.Enabled() {
		log.Info("app: marketflow CRM client enabled", zap.String("url", cfg.Marketflow.ServiceURL))
	}
	paymentsRepo := payments.NewTreasuryRepository(treasuryClient)
	paymentSvc := payments.NewPaymentService(paymentsRepo, treasuryClient, log)
	paymentMethodSvc := payments.NewPaymentMethodService(paymentsRepo, log)
	paymentWebhookSvc := payments.NewWebhookService(paymentsRepo, cfg.Treasury.WebhookSecret, log)

	// Wire payment poller so stale pending-payment orders are auto-resolved
	paymentSvc.SetOrderingRepo(orderingRepo)
	// Shared confirmation handler: used by BOTH the event-driven treasury.payment.succeeded consumer
	// (instant) and the poller fallback. Idempotent (UpdatePaymentStatus no-ops if already paid).
	// A success on any of the order's intents (a retry or an earlier attempt) confirms it once; the
	// paying intent is recorded first so a later refund is drawn on it.
	onPaymentSuccess := func(ctx context.Context, tenantID, orderID, intentID uuid.UUID) error {
		orderSvc.RecordPaidIntent(ctx, tenantID, orderID, intentID)
		_, err := orderSvc.UpdatePaymentStatus(ctx, tenantID, orderID, ordering.PaymentStatusPaid, nil)
		return err
	}
	paymentSvc.SetPaymentSuccessCallback(onPaymentSuccess)
	// A failed attempt is recorded and the order stays open for a retry; only a closed retry
	// window cancels it (releasing the stock hold and telling the customer).
	paymentSvc.SetAttemptFailedCallback(orderSvc.RecordPaymentAttemptFailure)
	paymentSvc.SetPaymentFailedCallback(func(ctx context.Context, tenantID, orderID uuid.UUID, errMsg string) error {
		_, err := orderSvc.CancelOrder(ctx, tenantID, orderID, errMsg, nil, "system", "")
		return err
	})
	go paymentSvc.StartPaymentPolling(ctx)
	log.Info("app: payment polling started (2-minute interval, retry window per order)")

	// Create payment handlers
	paymentHandler := paymentshandler.NewPaymentHandler(log, paymentSvc)
	paymentMethodHandler := paymentshandler.NewPaymentMethodHandler(log, paymentMethodSvc, treasuryClient)
	paymentMethodHandler.SetPOSClient(posDiscountsClient)
	paymentWebhookHandler := paymentshandler.NewWebhookHandler(log, paymentWebhookSvc)

	// Initialize fulfilment module
	logisticsClient := logistics.NewClient(cfg.Logistics, log)
	logisticsClient.SetCache(cacheSvc)
	// Delivery fees come only from logistics-api's quote (areas, geofence, distance rate).
	feeSvc.SetDeliveryQuoter(logisticsClient)
	catalogProxySvc.SetDeliverySource(logisticsClient)
	orderSvc.SetLogisticsClient(logisticsClient)
	fulfilmentRepo := fulfilment.NewEntRepository(ormClient)
	taskSvc := fulfilment.NewTaskService(fulfilmentRepo, logisticsClient, log)
	// Give logistics the outlet of tasks created before tasks carried one (idempotent).
	go func() {
		bctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		time.Sleep(30 * time.Second) // let logistics-api finish a rollout started alongside
		fulfilment.BackfillTaskOutlets(bctx, sqlDB, logisticsClient, log)
	}()
	orderHandler.SetTaskService(taskSvc)
	orderHandler.SetServiceKey(cfg.Auth.AuthServiceAPIKey)
	fulfilmentWebhookSvc := fulfilment.NewWebhookService(fulfilmentRepo, cfg.Logistics.WebhookSecret, log)

	// Create fulfilment handlers
	fulfilmentTaskHandler := fulfilmenthandler.NewTaskHandler(log, taskSvc, orderSvc)
	fulfilmentWebhookHandler := fulfilmenthandler.NewWebhookHandler(log, fulfilmentWebhookSvc)

	// Initialize external notifications client (for sending to notifications-service)
	notificationsClient := extnotifications.NewClient(cfg.Notifications, log)
	_ = notificationsClient // Available for use in services that need to send notifications

	// Initialize event publisher for NATS JetStream events
	var eventPublisher *events.Publisher
	var outboxPublisher *eventslib.OutboxPoller
	if natsConn != nil {
		// Ensure the "ordering" JetStream stream exists for durable event delivery
		if err := events.EnsureStream(ctx, natsConn, cfg.Events); err != nil {
			log.Warn("app: failed to ensure ordering JetStream stream (non-fatal)", zap.Error(err))
		} else {
			log.Info("app: ordering JetStream stream ensured", zap.String("stream", cfg.Events.StreamName))
		}

		// Initialize JetStream context for publishing
		js, jsErr := natsConn.JetStream()
		if jsErr != nil {
			log.Warn("app: failed to init JetStream context", zap.Error(jsErr))
		}

		// Transactional outbox repo (shared-events, fleet-uniform). When enabled, the publisher
		// writes order events to outbox_events and the background poller (below) drains them to
		// JetStream — durable + retried. When disabled, the publisher falls back to a direct
		// JetStream publish. Same envelope/subjects either way.
		var outboxRepo eventslib.OutboxRepository
		if cfg.Events.OutboxEnabled && js != nil {
			outboxRepo = eventslib.NewSQLOutboxRepository(sqlDB)
		}

		if js != nil {
			eventPublisher = events.NewPublisher(js, outboxRepo, log)
			log.Info("app: event publisher initialized", zap.Bool("outbox", outboxRepo != nil))
		}

		// Wire event publisher to order service for publishing order events
		orderSvc.SetEventPublisher(eventPublisher)
		if eventPublisher != nil {
			pub := eventPublisher
			googleBusinessSvc.SetReviewNotifier(func(ctx context.Context, tenantID, connectionID uuid.UUID, data map[string]any) error {
				return pub.Publish(ctx, "ordering.google_review.received",
					events.NewEvent("ordering.google_review.received", connectionID, tenantID, data))
			})
		}

		if js != nil {
			// Subscribe to auth-service events for user sync (JetStream durable consumers)
			authEventHandler := identity.NewEventHandler(identitySvc, log)
			// Only users of ordering's own outlets (or customers and admins) are provisioned.
			authEventHandler.OutletKnown = func(ctx context.Context, tenantID, outletID uuid.UUID) bool {
				ok, err := ormClient.Outlet.Query().Where(entoutlet.ID(outletID), entoutlet.TenantID(tenantID)).Exist(ctx)
				return err == nil && ok
			}
			authEventHandler.ProductActive = orderingEntitled
			// A new customer gets their past guest orders at the tenant (verified email or phone).
			authEventHandler.LinkGuestOrders = orderingRepo.LinkGuestOrders
			authEventHandler.VerifiedPhone = accountClient.VerifiedPhone
			if err := authEventHandler.SubscribeToAuthEvents(js); err != nil {
				log.Warn("app: failed to subscribe to auth events", zap.Error(err))
			}

			// NOTE: ordering-backend no longer runs its own "ordering.order.ready" → CreateDeliveryTask
			// subscription here. logistics-api's own OrderReadyConsumer already subscribes to the same
			// event and owns delivery-task creation + auto-dispatch end-to-end (with the real COD amount
			// and a consistent "order:<id>" external_reference) — the two independent consumers were
			// racing to create two Task rows per online delivery order. ordering-backend now tracks the
			// resulting assignment reactively via logistics.task.created/assigned (see logistics_events.go).

			// consumerFeatureGate restricts cross-service data sync (catalog projection,
			// treasury payment confirmation) to entitled tenants, mirroring HTTP-layer gating.
			// Cached per tenant; fails open on subscriptions-api outage.
			consumerFeatureGate := func(ctx context.Context, tenantID, feature string) bool {
				return subscriptionsClient.ConsumerHasFeature(ctx, tenantID, feature)
			}

			// Subscribe to inventory events for catalog projection sync
			inventoryEventHandler := catalog.NewInventoryEventHandler(ormClient, log)
			inventoryEventHandler.SetFeatureGate(func(ctx context.Context, tenantID, _ string) bool {
				return orderingEntitled(ctx, tenantID)
			})
			if err := inventoryEventHandler.SubscribeToInventoryEvents(js); err != nil {
				log.Warn("app: failed to subscribe to inventory events for catalog sync", zap.Error(err))
			}

			// Subscribe to inventory stock-out and item-updated events
			stockEventHandler := catalog.NewStockEventHandler(ormClient, log)
			stockEventHandler.SetEntitlementGate(orderingEntitled)
			if err := stockEventHandler.SubscribeToStockEvents(js); err != nil {
				log.Warn("app: failed to subscribe to stock events", zap.Error(err))
			}

			// Subscribe to logistics task events for order auto-completion and assignment
			logisticsEventHandler := fulfilment.NewLogisticsEventHandler(fulfilmentRepo, orderSvc, orderingRepo, eventPublisher, log)
			// Wire treasury client so COD payments are settled when delivery is confirmed
			logisticsEventHandler.SetTreasuryClient(treasuryClient)
			if err := logisticsEventHandler.SubscribeToLogisticsEvents(js); err != nil {
				log.Warn("app: failed to subscribe to logistics events", zap.Error(err))
			}

			// Subscribe to treasury.payment.succeeded for INSTANT, event-driven order confirmation
			// (replaces reliance on the 5-minute poller; poller stays as a durable fallback).
			treasuryPaymentConsumer := payments.NewTreasuryPaymentConsumer(log, onPaymentSuccess)
			treasuryPaymentConsumer.SetFeatureGate(consumerFeatureGate)
			go func() {
				if err := treasuryPaymentConsumer.Start(ctx, js); err != nil {
					log.Error("app: treasury payment consumer stopped", zap.Error(err))
				}
			}()
			log.Info("app: treasury payment consumer started (treasury.payment.succeeded)")

			// Subscribe to pos-api events (shared-events "pos" stream): pos.kds.order.ready advances
			// the online order to ready; pos.online_order.collected completes it. Reuses the order
			// status-update service method so customer notifications fire automatically.
			posEventConsumer := ordering.NewPOSEventConsumer(log, orderSvc, orderingRepo)
			if err := posEventConsumer.Start(ctx, js); err != nil {
				log.Warn("app: failed to start pos event consumer", zap.Error(err))
			} else {
				log.Info("app: pos event consumer started (pos.kds.order.ready, pos.online_order.collected)")
			}

			// Subscribe to tenant.purge (subscriptions-api, "tenant" aggregate): on a
			// platform-owner-confirmed dormancy purge, IRREVERSIBLY delete all of the tenant's
			// ordering-backend data. The consumer is defensive: it acts only on a confirmed
			// dormancy event and scopes every delete strictly by tenant_id.
			tenantPurgeConsumer := tenant.NewPurgeConsumer(ormClient, log)
			go func() {
				if err := tenantPurgeConsumer.Start(ctx, js); err != nil {
					log.Error("app: tenant purge consumer stopped", zap.Error(err))
				}
			}()
			log.Info("app: tenant purge consumer started (tenant.purge)")
		}

		// Initialize outbox background publisher (Transactional Outbox Pattern). Reuses the
		// same outboxRepo the event publisher writes to, so written events are drained here.
		if outboxRepo != nil {
			outboxJSPublisher := eventslib.NewJetStreamAdapter(js, log)
			outboxConfig := eventslib.PollerConfig{
				BatchSize:  cfg.Events.OutboxBatchSize,
				PollPeriod: cfg.Events.OutboxPollPeriod,
			}
			outboxPublisher = eventslib.NewOutboxPoller(outboxRepo, outboxJSPublisher, log, outboxConfig)
			outboxPublisher.Start(ctx)
			log.Info("app: outbox background publisher started (JetStream)",
				zap.Int("batch_size", cfg.Events.OutboxBatchSize),
				zap.Duration("poll_period", cfg.Events.OutboxPollPeriod))
		}
	}

	// Initialize notifications module (notifications-api is source of truth; no local storage)
	notificationsRepo := notifications.NewStubRepository()
	notificationsSvc := notifications.NewService(notificationsRepo, log)
	notificationsHandler := notificationshandler.NewHandler(log, notificationsSvc)

	// Initialize SLA module
	slaRepo := sla.NewEntRepository(ormClient)
	slaSvc := sla.NewService(slaRepo, log)
	slaHandler := slahandler.NewHandler(log, slaSvc)

	// Initialize analytics module (Superset integration)
	supersetClient := superset.NewClient(cfg.Superset, log)
	analyticsSvc := analytics.NewService(supersetClient, cfg.Superset, log)
	analyticsHandler := analyticshandler.NewHandler(log, analyticsSvc)

	// Initialize compliance module (GDPR/DPA data export and deletion)
	complianceRepo := compliance.NewEntRepository(ormClient)
	complianceSvc := compliance.NewService(complianceRepo, log)
	complianceHandler := compliancehandler.NewHandler(log, complianceSvc)

	// Request limits: shared-ratelimit (GCRA in Redis, exact across every replica, per-pod
	// fallback while Redis is down). Replaces the local sorted-set limiter, whose check and
	// record were separate calls (parallel requests across pods all passed) and whose tenant
	// and user keys came from client-sent X-Tenant-ID / X-User-ID headers.
	rateLimiter := ratelimit.NewLimiter(redisClient, log, "ordering")
	orderHandler.SetRateLimiter(rateLimiter)
	log.Info("app: rate limiter initialized",
		zap.Bool("enabled", cfg.Security.RateLimitEnabled),
		zap.Int("requests_per_min", cfg.Security.RateLimitRequestsPerMin))

	// Initialize audit logging module (compliance requirement)
	auditLogger := audit.New(ormClient, log)
	log.Info("app: audit logger initialized")

	mediaHandler := handlers.NewMediaHandler(log, mediaStore)

	// Initialize RBAC module
	rbacRepo := rbac.NewEntRepository(ormClient)
	rbacSvc := rbac.NewService(rbacRepo, log, tenantSyncer)
	rbacHandler := handlers.NewRBACHandler(log, rbacSvc, rbacRepo, identityRepo)

	// Tenant backups are made from the SSO client area (auth-api collects this service's
	// /api/v1/s2s/tenant-export); the platform pg_dumpall covers disaster recovery.

	router := httprouter.New(log, healthHandler, mediaStore.MediaHandler(), configHandler, identityHandler, catalogHandler, cartHandler, orderHandler, promoHandler, loyaltyHandler, addressHandler, groupOrderHandler, paymentHandler, paymentMethodHandler, paymentWebhookHandler, fulfilmentTaskHandler, fulfilmentWebhookHandler, notificationsHandler, slaHandler, analyticsHandler, complianceHandler, authenticator, authMiddleware, rateLimiter, auditLogger, cfg.Security, cfg.HTTP.AllowedOrigins, mediaHandler, rbacHandler, tenantSyncer, serviceConfigHandler, useCaseHandler, googleBusinessHandler, encryptionKeyHandler, bannerHandler, marketplaceHandler,
		tenantExportHandler(sqlDB, cfg.Auth.AuthServiceAPIKey),
		// marketflow's erasure check: does ordering still link this CRM contact? Shared service key;
		// an empty key refuses every call.
		httpware.RequireServiceKey(cfg.Auth.AuthServiceAPIKey)(
			http.HandlerFunc(orderinghandler.NewCRMLinksHandler(orderinghandler.NewEntCRMLinkStore(ormClient), log).Referenced)),
		// MarketFlow reads the Business Profile through ordering (status, reviews, replies).
		googleS2SRouter(googleBusinessHandler, cfg.Auth.AuthServiceAPIKey))

	httpServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.HTTP.Host, cfg.HTTP.Port),
		Handler:           router,
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
	}

	return &App{
		cfg:             cfg,
		log:             log,
		httpServer:      httpServer,
		db:              dbPool,
		cache:           redisClient,
		events:          natsConn,
		orm:             ormClient,
		outboxPublisher: outboxPublisher,
	}, nil
}

// Run starts the HTTP server and blocks until context cancellation.
func (a *App) Run(ctx context.Context) error {
	a.log.Info("starting http server", zap.String("addr", a.httpServer.Addr))

	errCh := make(chan error, 1)
	go func() {
		errCh <- a.httpServer.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := a.httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("app: http shutdown: %w", err)
		}

		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("app: http server error: %w", err)
	}
}

// Close releases infrastructure resources.
func (a *App) Close() {
	// Stop outbox publisher first (before NATS connection)
	if a.outboxPublisher != nil {
		a.outboxPublisher.Stop()
		a.log.Info("outbox publisher stopped")
	}

	if a.events != nil {
		if err := a.events.Drain(); err != nil {
			a.log.Warn("failed to drain nats connection", zap.Error(err))
		}
		a.events.Close()
	}

	if a.cache != nil {
		if err := a.cache.Close(); err != nil {
			a.log.Warn("failed to close redis client", zap.Error(err))
		}
	}

	if a.db != nil {
		a.db.Close()
	}

	if a.orm != nil {
		if err := a.orm.Close(); err != nil {
			a.log.Warn("failed to close ent client", zap.Error(err))
		}
	}

	a.log.Sync() //nolint:errcheck // ignore sync error
}
