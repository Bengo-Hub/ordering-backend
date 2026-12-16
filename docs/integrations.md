# Ordering Backend - Integration Guide

## Overview

This document provides detailed integration information for all external services and systems integrated with the Ordering backend, including internal Codevertex microservices and external third-party services.

**Last Updated**: 12 December 2026

---

## Implementation Status Summary

| Service | Integration Type | Status | Implementation |
|---------|-----------------|--------|----------------|
| **Auth Service** | REST + Events + JWT | ✅ Implemented | `shared-auth-client` library, event handlers |
| **Treasury Service** | REST + Webhooks | ✅ Implemented | `internal/platform/treasury/client.go`, webhook handlers |
| **Logistics Service** | REST + Webhooks | ✅ Implemented | `internal/platform/logistics/client.go`, webhook handlers |
| **Notifications Service** | REST + Events | ✅ Implemented | `internal/platform/notifications/client.go`, local module |
| **Inventory Service** | REST + Events | ✅ Implemented | `internal/platform/inventory/client.go` (inventory-api MVP live with 8 endpoints) |
| **POS Service** | Events + S2S REST | ✅ Implemented | Online order handoff to the KDS (`ordering.order.confirmed`, `awaiting_acceptance`, `status.changed`), kitchen status back (`pos.online_order.preparing`, `pos.kds.order.ready`, `pos.online_order.collected`), catalog sync, `/s2s/orders` |
| **Google Business Profile** | OAuth + REST + Pub/Sub push | ✅ Implemented, waiting on Google | `internal/modules/googlebusiness/`. The review link works today. Reading and replying to reviews and new-review pushes need Google's API approval; pushes are off until the three `GOOGLE_GBP_PUBSUB_*` values are set |
| **NATS JetStream** | Events | ✅ Implemented | Publisher and subscriber in `internal/platform/events/` |
| **Redis** | Cache | ✅ Implemented | `internal/platform/cache/redis.go` |
| **PostgreSQL** | Database | ✅ Implemented | Ent ORM with **versioned Atlas migrations** at startup (`schema.WithDir(migrate.Dir)`) |

### Current Integration Implementations

**Fully Implemented:**
- Treasury client with M-Pesa STK Push, Stripe, Paystack, Flutterwave support
- Treasury webhook handler with HMAC signature verification
- Logistics client with task creation, tracking, and fleet member queries
- Logistics webhook handler with full task lifecycle events
- Auth JWT validation via shared-auth-client
- User sync from auth-service events
- Inventory client with stock availability, reservations, and consumption tracking
- Notifications client with multi-channel support (email, SMS, push)
- Event publisher for order lifecycle events (created, confirmed, ready, cancelled, completed, delivered, refunded)
- Event publisher for payment events (initiated, completed, failed)
- Event publisher for catalog sync (for POS integration)
- Online order handoff to the POS KDS and kitchen status back to ordering
- Google Business Profile: review link, reviews and replies, new-review pushes (`ordering.google_review.received`)

**Platform Clients:**
- `internal/platform/treasury/client.go` - Treasury service REST client
- `internal/platform/logistics/client.go` - Logistics service REST client
- `internal/platform/inventory/client.go` - Inventory service REST client
- `internal/platform/notifications/client.go` - Notifications service REST client
- `internal/platform/events/publisher.go` - NATS event publisher
- `internal/platform/events/subscriber.go` - NATS event subscriber

**Webhook Endpoints:**
- `POST /api/v1/webhooks/treasury` - Treasury payment events
- `POST /api/v1/webhooks/mpesa/*` - M-Pesa callbacks
- `POST /api/v1/webhooks/logistics` - Logistics task events
- `POST /api/v1/integrations/google/pubsub` - Google new-review pushes (Google-signed OIDC token; 404 until set up)

**Events Published** (stream `ordering`, subjects `ordering.>`, shared-events envelope, through the outbox):
- `ordering.order.created`, `ordering.order.scheduled` - Order placed or scheduled
- `ordering.order.awaiting_acceptance`, `ordering.order.confirmed` - Online order handed to the POS KDS (with items, fulfilment type, collection code)
- `ordering.order.status.changed` - Every status change (→ POS KDS, notifications)
- `ordering.order.ready`, `ordering.order.out_for_delivery`, `ordering.order.for_pickup` - Ready, on its way, ready to collect
- `ordering.order.delivered`, `ordering.order.completed` - Finished (carry `google_review_url` for the order email)
- `ordering.order.cancelled`, `ordering.order.refunded`, `ordering.order.payment_confirmed`
- `ordering.payment.initiated`, `ordering.payment.completed`, `ordering.payment.failed`
- `ordering.loyalty.points_awarded` - Loyalty points earned
- `ordering.catalog.updated` - Catalog changes (→ POS sync)
- `ordering.google_review.received` - New or updated Google review (→ MarketFlow)

**Events Consumed from POS** (stream `pos`): `pos.online_order.preparing`, `pos.kds.order.ready` (moves the order to ready), `pos.online_order.collected`.

---

## Table of Contents

1. [Implementation Status Summary](#implementation-status-summary)
2. [Internal Codevertex Service Integrations](#internal-codevertex-service-integrations)
3. [External Third-Party Integrations](#external-third-party-integrations)
4. [Integration Patterns](#integration-patterns)
5. [Two-Tier Configuration Management](#two-tier-configuration-management)
6. [Event-Driven Architecture](#event-driven-architecture)
7. [Integration Security](#integration-security)
8. [Error Handling & Resilience](#error-handling--resilience)
9. [Media storage (menu images and uploads)](#media-storage-menu-images-and-uploads)

---

## Media storage (menu images and uploads)

Since 2026-10-17 images live on the shared platform object storage (Cloudflare R2 through
`httpware/objectstore`, see `devops-k8s/docs/object-storage.md`); there is no media volume.

- `POST /api/v1/media/upload?type=` (signed-in tenant user only; it used to accept anonymous
  uploads): `menu-images` (default, up to 5 MB) or `images` (outlet and banner pictures). JPEG or
  PNG, checked from the bytes and re-encoded. Stored under `ordering/<tenant>/<type>/...` in the
  public bucket; the answer carries the public link (`url`) and the `key`.
- Catalogue image overrides store the key (a link sent back is normalised); reads give the public
  link. Inventory item images arrive as full links and pass through.
- Replacing or deleting an override frees its old image once no other override of the tenant uses it.
- Local development: leave `OBJECT_STORAGE_ENDPOINT` empty and set `MEDIA_ROOT` / `MEDIA_URL_BASE`;
  files are kept under `MEDIA_ROOT` and served at `GET /media/*`.
- Seed script stores menu item `image_url` as paths (e.g. `/images/menu/espresso.jpg`) for frontend use; cafe-website serves these from its own `public/images/menu`.

**Ingress**
- Ensure ingress allows `proxy-body-size` and routing for `/media/*` so uploads and static media are served correctly.

**Order creation**
- Backend supports (1) cart + `POST /checkout` and (2) direct `POST /api/v1/{tenant}/orders` with body `{ outletId, items, deliveryAddress, paymentMethod, ... }`. `outletId` must be the cafe/outlet UUID (see catalog or outlets API).

---

## Internal Codevertex Service Integrations

### Auth Service

**Integration Type**: OAuth2/OIDC + Events + REST + Service-to-Service Auth

**Production URL**: `https://sso.codevertexafrica.com/`

**Default Tenant**: The ordering service uses `urban-cafe` as the default tenant slug. All users created without a custom `tenant_slug` will be assigned to the `urban-cafe` tenant. The tenant is created with slug `urban-cafe` during seeding.

**Use Cases**:
- User authentication and authorization (all login/registration proxied to auth-service)
- JWT token validation via JWKS
- User identity synchronization via events
- Tenant/outlet discovery via events
- MFA enforcement (managed by auth-service)
- Superuser detection and RBAC bypass
- Service-to-service authentication via API keys

**Architecture**:
- **Authentication Flow**: All login/registration requests proxy to auth-service endpoints
  - Login: `POST https://sso.codevertexafrica.com/api/v1/auth/login` with `{email, password, tenant_slug}`
  - Registration: `POST https://sso.codevertexafrica.com/api/v1/auth/register` with `{email, password, tenant_slug, profile}`
  - Returns: `{access_token, refresh_token, session_id, tenant, user}` from auth-service
- **JWT Validation**: Uses `shared/auth-client` library for token validation
  - JWKS endpoint: `https://sso.codevertexafrica.com/api/v1/.well-known/jwks.json`
  - JWKS cache with configurable TTL and refresh interval
  - All protected `/api/v1` routes require valid Bearer tokens from auth-service
- **User Sync**: Local user table stores `auth_service_user_id` reference
  - Identity data (email, phone, status) synced from auth-service via events
  - Ordering-specific data (preferences, loyalty points) stored locally
  - Sync status tracked via `sync_status` and `sync_at` fields

**REST API Usage**:
- `POST /api/v1/auth/login` - Proxy to auth-service login (requires `tenant_slug`)
- `POST /api/v1/auth/register` - Proxy to auth-service registration (requires `tenant_slug`)
- `POST /api/v1/auth/refresh` - Proxy to auth-service token refresh
- `GET /api/v1/users/{id}` - Get user details from auth-service (for identity sync)
- `GET /api/v1/tenants/{id}` - Get tenant details from auth-service
- `GET /api/v1/tenants/by-slug/{slug}` - Get tenant by slug from auth-service
- `GET /api/v1/.well-known/jwks.json` - JWKS for token validation

**Events Consumed**:
- `auth.user.created` - Create local user with app-specific defaults, store `auth_service_user_id`
- `auth.user.updated` - Update local user identity fields (email, phone, status)
- `auth.user.deactivated` - Deactivate local user
- `auth.tenant.created` - Initialize tenant in ordering system
- `auth.tenant.updated` - Update tenant metadata
- `auth.tenant.synced` - Sync tenant metadata
- `auth.outlet.created` - Create outlet reference
- `auth.outlet.updated` - Update outlet metadata

**Events Published**: None (auth-service is publisher)

**Configuration**:
- Auth-service base URL: `AUTH_SERVICE_URL=https://sso.codevertexafrica.com` (environment variable)
- JWKS endpoint: `https://sso.codevertexafrica.com/api/v1/.well-known/jwks.json`
- Issuer: `https://sso.codevertexafrica.com` (from JWT claims)
- Audience: `codevertex` (from JWT claims)
- JWKS cache TTL: `AUTH_JWKS_CACHE_TTL=3600s` (default)
- JWKS refresh interval: `AUTH_JWKS_REFRESH_INTERVAL=300s` (default)
- API key auth enabled: `AUTH_ENABLE_API_KEY_AUTH=true` (for service-to-service)

**User Synchronization**:
- Local `users` table stores:
  - `auth_service_user_id` (UUID, UNIQUE) - Reference to auth-service user
  - Ordering-specific data: preferences, loyalty points, rider profiles
  - Sync metadata: `sync_status`, `sync_at`
- Identity data synced from auth-service:
  - Email, phone, status, last_login_at
  - Tenant membership and roles from auth-service
- Sync triggers:
  - On `auth.user.created` event: Create local user with defaults
  - On `auth.user.updated` event: Update identity fields
  - On login: Verify sync status, update if needed
  - **On Google OAuth**: ordering-backend (or the app using it) fetches Google profile → calls auth-service SyncUser (`POST /api/v1/users/sync`) → updates local user with returned `auth_service_user_id`.

**Superuser Handling**:
- Superusers from auth-service (role: `superuser`) bypass all RBAC/permission checks
- Superuser detection from JWT claims (`roles` array contains `superuser`)
- Superuser can access all services without restrictions
- Superuser sync: Default superuser from auth-service seed synced to all services

**Service-to-Service Authentication**:
- API key authentication for inter-service communication
- API keys managed by auth-service
- Service accounts for automated operations
- API key validation via auth-service endpoints

**Tenant Handling**:
- Tenant slug is required for all authentication operations (no default tenant)
- All requests must include `tenant_slug` parameter for login/registration
- Tenant ID extracted from JWT claims (`tenant_id` field)
- Multi-tenant isolation enforced via tenant_id in all queries
- Tenant metadata synced from auth-service via events
- Tenant auto-discovery: If tenant doesn't exist in auth-service, it's automatically created from local database

**Tenant Auto-Discovery and Sync**:
- **Auto-Discovery**: When a user attempts to register or login with a `tenant_slug` that doesn't exist in auth-service, the cafe service automatically pulls full tenant details from the local database and creates the tenant in auth-service with the **same UUID and slug** before proceeding with the authentication operation.
- **Tenant ID Matching**: Tenant IDs (UUIDs) and slugs must match across all services. When syncing a tenant to auth-service, the cafe service uses the same UUID from its local database to ensure consistency.
- **No Authentication Required**: Tenant creation in auth-service is a public operation (no authentication required) via `POST /api/v1/tenants` to enable seamless tenant auto-discovery across all services.
- **Billing Plan Independence**: Unlike other services (inventory, POS, logistics) that may require proper billing plans before tenant sync, auth-service is accessible in all plans (free or paid), making tenant auto-discovery always available.
- **Sync Flow**:
  1. User requests registration/login with `tenant_slug`
  2. Cafe service checks if tenant exists in auth-service via `GET /api/v1/tenants/by-slug/{slug}`
  3. If tenant doesn't exist:
     - Cafe service queries local database for full tenant details using `FindTenantBySlug()`
     - If tenant exists locally, uses the same UUID, slug, name, contact info, and metadata
     - If tenant doesn't exist locally, generates a new UUID and uses defaults
     - Creates tenant in auth-service via `POST /api/v1/tenants` with `id` field set to the UUID
  4. Registration/login proceeds normally
- **Error Handling**: If tenant sync fails (network issues, etc.), the operation continues anyway - auth-service may create the tenant automatically during registration, or the operation will fail with a clear error message.
- **Tenant Metadata**: When auto-creating a tenant, the cafe service includes:
  - `id`: Tenant UUID (must match across all services)
  - `slug`: Tenant identifier (must match across all services)
  - `name`: Tenant display name (from local database or derived from slug)
  - `contact_email`: Contact email (from local database or default, stored in metadata)
  - `contact_phone`: Contact phone (from local database or default, stored in metadata)
  - `metadata.source`: Set to `"cafe-service"` to indicate origin
  - `metadata.auto_created`: Set to `true` to indicate auto-discovery
  - `metadata.synced_at`: Timestamp of sync operation

### Notifications Service

**Integration Type**: Events (NATS) + REST API

**Use Cases**:
- Order confirmation notifications
- Order status updates
- Delivery ETA notifications
- Loyalty point notifications
- Marketing campaigns

**REST API Usage**:
- `POST /v1/{tenantId}/notifications/messages` - Send notification
- `GET /v1/{tenantId}/templates` - Get notification templates
- `GET /v1/{tenantId}/preferences` - Get user notification preferences

**Events Published**:
- `cafe.order.created` - Trigger order confirmation notification
- `cafe.order.status.changed` - Trigger status update notification
- `cafe.order.ready` - Notify customer order ready
- `cafe.loyalty.points_awarded` - Send loyalty notification

**Events Consumed**:
- `notifications.delivery.completed` - Track notification delivery
- `notifications.delivery.failed` - Handle delivery failures

**Configuration**:
- Notifications service base URL: `NOTIFICATIONS_SERVICE_BASE_URL` (environment variable)
- Event transport: NATS JetStream
- Retry policy: Exponential backoff (3 retries)

### Treasury App

**Integration Type**: REST API + Events (NATS) + Webhooks

**Use Cases**:
- Payment processing (M-Pesa STK Push, card payments)
- Payment intent creation
- Refund processing
- Payout tracking
- Settlement reconciliation
- Subscription invoicing

**REST API Usage**:
- `POST /api/v1/{tenant}/payments/intents` - Create payment intent (use `payment_method: "pending"` for invoice-only; then redirect user to shared pay page). See [payment-workflow.md](../../../shared-docs/payment-workflow.md).
- `POST /api/v1/{tenant}/payments/intents/{id}/initiate` - Initiate payment for existing intent (paystack, mpesa, cash, manual/till). Staff STK at handover sends `mpesa` with no gateway, which treasury resolves to the outlet's Daraja account first, then PayHero.
- `GET /api/v1/pay/{tenant}/gateways` - Enabled gateways for `GET /payment-methods` (`gatewayDisplay` labels them). Since 2026-10-05 PayHero is listed as `payhero` (its rails in `payhero_methods`) and `mpesa` means the outlet's own Daraja paybill or till. A checkout choice of `payhero` is stored as `payment_method=mpesa` with `metadata.payment_gateway=payhero` (`resolvePaymentMethod`; the enum is unchanged and the order still confirms through the treasury callback).
- `POST /api/v1/{tenant}/payments/intents/{id}/confirm-manual` - Mark intent paid when user paid at till/agent.
- Refund/confirm flows as per treasury-api docs.
- `GET /api/v1/payouts/{id}` - Get payout status
- `GET /api/v1/settlements` - Get settlement data
- `POST /api/v1/invoices` - Create subscription invoice

**Webhooks Consumed**:
- `treasury.payment.success` - Update order payment status
- `treasury.payment.failed` - Handle payment failure
- `treasury.refund.completed` - Update refund status
- `treasury.payout.completed` - Update payout status
- `treasury.settlement.generated` - Process settlement

**Events Published**:
- `cafe.payment.initiated` - Payment intent created
- `cafe.payout.requested` - Payout request for rider/cafe

**Configuration**:
- Treasury service base URL: `TREASURY_SERVICE_BASE_URL` (environment variable)
- Webhook secret: Stored encrypted (Tier 1)
- M-Pesa configuration: Short code, consumer key/secret (Tier 1)
- **Default payment provider**: Supported providers are M-Pesa, Stripe, Paystack, Flutterwave, Manual. For Paystack as default, configure treasury-api with Paystack keys and set default provider (e.g. tenant config or `CreatePaymentIntent` request with `Provider: paystack`) when creating intents.

### Logistics Service

**Delivery pricing (2026-10-10).** Logistics-api is the only source of delivery areas, geofencing and delivery fees. Ordering calls `POST /api/v1/s2s/zones/{tenant}/quote` (X-API-Key) from `internal/platform/logistics/quote.go`, cached in Redis per tenant, outlet and pin (about 11 m) for two minutes, and `GET /api/v1/s2s/zones/{tenant}/coverage` for outlet listings. The storefront calls logistics directly for the public coverage, quote preview and place search (`/zones/coverage`, `/zones/quote`, `/routing/geocode/search|reverse`). Ordering never computes distances or point-in-zone checks itself.


**Integration Type**: REST API + Events (NATS) + WebSockets/SSE

**Use Cases**:
- Delivery task creation
- Rider assignment (query riders from logistics-service)
- Task status updates
- Live driver tracking
- Proof of delivery handling
- Rider onboarding and management

**CRITICAL - Entity Ownership**: 
- **All rider, driver, fleet, delivery task, shift, telemetry, and proof-of-delivery data is owned by `logistics-service`**
- Ordering-backend stores **ONLY** `rider_id` references in `order_assignments` table
- **DO NOT** store rider profiles, fleet data, or delivery task details in ordering-backend
- **DO NOT** use the legacy `riderprofile` and `riderdocument` Ent schemas (they exist but are unused)
- All rider/fleet queries must go to logistics-service APIs: `GET /v1/{tenant}/fleet-members`, `GET /v1/{tenant}/tasks`

**Rider User Management**:
- **Rider Data Storage**: All rider user data (profiles, documents, KYC, vehicle info, shifts, earnings) is stored in `logistics-service`
- **Rider Creation Flow**:
  1. **Tenant Service Availability Check**: Before creating a rider, verify tenant exists in logistics-service and has logistics service enabled in their subscription plan
     - Check: `GET /v1/{tenant}/status` or `GET /api/v1/tenants/{tenant_id}/services` (from auth-service or subscription service)
     - If tenant doesn't have logistics service enabled, show error: "Logistics service not available for this tenant. Please upgrade your plan or contact support."
  2. **Rider Creation Options**:
     - **Option A - API Push**: If tenant has logistics service enabled, ordering-backend can push rider creation to logistics-service:
       - `POST /v1/{tenant}/fleet-members` with rider details
       - Logistics-service creates rider user in auth-service (if not exists) and stores rider profile
       - Returns `rider_id` which ordering-backend stores as reference in `order_assignments`
     - **Option B - UI Redirect**: Redirect user to logistics-service UI for self-onboarding:
       - Redirect to: `https://logistics.codevertexafrica.com/{tenant_slug}/riders/onboard?return_url={cafe_url}`
       - User authenticates with existing auth-service credentials (SSO)
       - User completes rider onboarding in logistics-service UI
       - Logistics-service redirects back to cafe service with `rider_id` in query params
  3. **Rider Authentication**: Riders authenticate via auth-service (same SSO as other users)
     - Rider user created in auth-service with role `rider` and tenant membership
     - Logistics-service stores rider-specific data (vehicle, documents, KYC) locally
  4. **Standalone Logistics Service**: If a tenant only uses logistics-service (no cafe service):
     - Rider onboarding happens directly in logistics-service UI
     - All rider management (profile, documents, shifts, earnings) in logistics-service
     - No ordering-backend involvement needed

**REST API Usage**:
- `GET /v1/{tenant}/status` - Check if tenant has logistics service enabled
- `POST /v1/{tenant}/fleet-members` - Create rider (requires tenant service availability check)
- `GET /v1/{tenant}/fleet-members` - Query riders (for assignment)
- `GET /v1/{tenant}/fleet-members/{id}` - Get rider details
- `POST /v1/{tenant}/tasks` - Create delivery task
- `GET /v1/{tenant}/tasks/{id}` - Get task details

**Events Consumed**:
- `logistics.task.assigned` - Update order with rider assignment
- `logistics.task.accepted` - Rider accepted task
- `logistics.task.en_route` - Update order status to "en route"
- `logistics.task.completed` - Mark order as delivered
- `logistics.task.cancelled` - Handle task cancellation
- `logistics.task.unassigned` - Rider declined or was taken off before pickup; order flagged `needs_rider`
- `logistics.route.updated` - Update ETA
- `logistics.rider.created` - Rider created (if using API push)
- `logistics.rider.onboarded` - Rider onboarding completed

**Events Published**:
- `cafe.order.ready` - Order ready for delivery (triggers task creation)

**WebSocket/SSE**:
- Connect to logistics-service streams for live driver location
- Real-time ETA updates

**Configuration**:
- Logistics service base URL: `LOGISTICS_SERVICE_BASE_URL` (environment variable)
- WebSocket URL: `LOGISTICS_WS_URL` (environment variable)
- Logistics service UI URL: `LOGISTICS_UI_URL` (for redirects)

**Data Ownership**:
- Ordering-backend stores only `rider_id` reference in `order_assignments` table
- No rider profiles, fleet data, or delivery task details stored locally
- All rider queries go to logistics-service APIs

**Tenant Service Availability Pattern**:
This pattern applies to ALL services (logistics, inventory, POS, notifications, treasury):
1. Before creating/referencing data in another service, check if tenant has that service enabled
2. Check tenant subscription plan features or service availability via auth-service/subscription service
3. If service not available: show error message or redirect to upgrade plan
4. If service available: proceed with API push or UI redirect based on user flow

### Inventory Service

**Integration Type**: REST API + Events (NATS)

**Use Cases**:
- Stock availability queries
- Stock reservation for orders
- Recipe consumption tracking
- Low-stock alerts

**REST API Usage**:
- `GET /api/v1/inventory/items/{sku}` - Get stock availability
- `POST /api/v1/inventory/reservations` - Reserve stock for order
- `GET /api/v1/inventory/recipes/{id}` - Get recipe details

**Events Consumed**:
- `inventory.stock.updated` - Update menu item availability
- `inventory.stock.low` - Handle low-stock alerts
- `inventory.reservation.confirmed` - Confirm stock reservation

**Events Published**:
- `cafe.order.placed` - Trigger stock reservation
- `cafe.order.cancelled` - Release stock reservation

**Configuration**:
- Inventory service base URL: `INVENTORY_SERVICE_BASE_URL` (environment variable)

**Data Ownership**:
- Ordering-backend references inventory SKUs in `menu_items` table
- No inventory balances or stock data stored locally

### POS Service

**Integration Type**: Events (NATS) + REST (S2S for order detail fetch)

**Scope Clarification**:
- **POS Service Handles**: Walk-in orders, dine-in orders, kitchen display (KDS), cash management, table management, hotel folios
- **Ordering Service Handles**: Online orders (delivery and pickup) placed by customers via the ordering app or third-party channels (Uber Eats, Glovo)
- **Integration Points**: (1) Online dine-in / pickup orders → POS KDS, (2) Catalog changes → ordering storefront sync

---

#### KDS Integration (Hospitality, implemented)

Online orders reach the kitchen without a waiter typing them in again, and the kitchen's
progress comes back to the customer's order page.

**Ordering to POS:**
- `ordering.order.awaiting_acceptance` and `ordering.order.confirmed` hand the order to pos-api.
  This is pos-api's single online-order ingestion path (`confirmed_consumer.go`). The payload carries
  `items`, `fulfillment_type`, `outlet_id`, `instructions`, `delivery_address`, `payment_status`,
  `collection_code` and the totals, so pos-api needs no call back to ordering.
- `ordering.order.status.changed` (durable `pos-kds-order-events`) creates and updates KDS tickets.
  A held order waits for `ordering.order.confirmed`.
- `ordering.catalog.updated` refreshes pos-api's catalog projection. pos-api does not consume
  `ordering.order.for_pickup`; the confirmed event covers pickup.

**POS to ordering** (`internal/modules/ordering/pos_event_consumer.go`, stream `pos`):
- `pos.online_order.preparing` moves the order to preparing.
- `pos.kds.order.ready`, published once every KDS ticket of the order is ready, moves it to ready.
- `pos.online_order.collected` closes a collected pickup order.

**S2S** (`X-API-Key: {INTERNAL_SERVICE_KEY}`): `/s2s/orders/{orderId}/status`, `/rider`, `/cancel`
and `/payment/verify` on the tenant router. pos-api env: `ORDERING_SERVICE_URL`, `INTERNAL_SERVICE_KEY`.

**Note**: Cash drawers, table management, and hotel folios are NOT in ordering-backend scope. Those belong entirely to pos-api.

---

#### Storefront promotions/reports S2S proxies (public, read-only)

ordering-backend never owns discount or sales data — it thin-proxies pos-api's own S2S endpoints
so the public storefront homepage/catalog can render Flash Sales, Top Deals, and a Brands row
without a browser ever calling pos-api directly.

| ordering-backend route (public, no auth) | Proxies | Client | Used for |
|---|---|---|---|
| `GET /{tenant}/promotions/banners?use_case=` | `GET /api/v1/s2s/{tenant}/discounts/banners` | `internal/platform/posdiscounts` | Hero marketing banner carousel |
| `GET /{tenant}/promotions/deals` | `GET /api/v1/s2s/{tenant}/discounts?status=active` | `internal/platform/posdiscounts` | Flash Sales rail (discount-driven; falls back to any item with a discount price set when nothing is flagged `is_flash_sale`) |
| `GET /{tenant}/promotions/top-sellers` | `GET /api/v1/s2s/{tenant}/pos/sales/by-sku?from=&to=&order=quantity&limit=40` | `internal/platform/posreports` (new, 2026-09-14) | Best-sellers rail (real units sold, trailing 90 days, the top 40 ranked in pos-api's SQL since 2026-10-27; before, every SKU ever sold was downloaded) |
| `GET /marketplace/deals` (2026-10-27, no tenant) | `GET /api/v1/s2s/storefront/discounts?tenant_ids=` | `internal/platform/posdiscounts` `ListStorefront` | Platform marketplace page: products on live promotions across the listed stores (soonest ending first, at most 12, at most 4 per store, interleaved) plus up to 4 store banners. One pos-api call for all stores, then one cached catalogue read per store with a deal (`CatalogFilter.SKUs` / `CategoryNames`, no case). Rules are resolved the way pos-api applies them: an item rule's `scope_ids` are SKUs and a category rule's are category names. Each card carries the item price and the rule; the storefront prices it with the same `applyDeal` it uses on tenant pages. Empty when no store runs a promotion. |

All of them: `X-API-Key: {INTERNAL_SERVICE_KEY}` header, best-effort (return an empty array on any
pos-api failure — a promotions/reporting hiccup must never break the storefront homepage), and
cached 2 minutes (`promobanner.Handler` and `marketplace.Handler`). Since 2026-10-27 the
per-tenant reads are cached by slug, so a cache hit costs neither a tenant lookup nor a pos-api
call. Deal JSON now carries `is_flash_sale` (it was `json:"-"` before, so the deal-card countdown
never showed). `GET /{tenant}/catalog/brands` (`ProxyService.ListBrands`) is the equivalent proxy
over inventory-api's `ItemBrand` master data, for the Top Brands row — no pos-api involved there.

`GET /marketplace/tenants` reads auth-api's `GET /api/v1/tenants/marketplace` with
`use_cases=` set to the storefront verticals, so auth-api filters and paginates in SQL and the
response carries a real `total` and `hasMore` (before, ordering pulled a pool of 200 and filtered
it in Go). Cached 60 seconds per page.

Analytics (`/{tenant}/analytics/*`), compliance (`/{tenant}/compliance/*`) and Google Business
(`/{tenant}/admin/integrations/google/*` and the OAuth callback) were mounted with the tenant
twice (`/api/v1/{t}/{t}/...`) until 2026-10-27, so the admin pages calling them got 404s.
`internal/http/router/tenant_routes_test.go` guards the paths.

#### Variants (2026-10-28)

A variant (size, colour and so on) is its own inventory item with its own SKU, barcode, price and
stock, listed under its parent in the `variants` array that inventory-api returns with
`include=variants`. Each variant now also carries `onHand` and `imageUrl`, and its price is rounded
up to a whole number like every other storefront price. `GET /{tenant}/catalog/items/{sku}` and
checkout accept a variant SKU: `ProxyService.GetItem` finds the parent in the cached catalogue and
returns the variant's own SKU, item id, name ("T-shirt, Red / M"), price (its own override, then
the inventory price, then the parent price), image and stock, plus `variant` and `parentSku`. A
variant is orderable when the parent is, the variant is active, its own catalogue override (keyed
by the child SKU and kept fresh by the stock events) is not switched off. On-hand stock never
gates the sale, matching the platform's manual availability rule (`auto_hide_on_stock_out`,
default off); it only feeds the "only N left" badge. Checkout and add to cart accept the
variant SKU, or the parent SKU with a `variant_id` (line metadata or the cart's `variantId`), and
reject an unknown, mismatched or unavailable variant with 400 "variant is not available". The
server stamps `variant_id`, `variant_sku`, `variant_name`, `variant_attributes` and `parent_sku` on
the line, sets the order item's `variantId`, and passes those keys to pos-api in the outlet
hand-off, where the line `sku` is the variant SKU. Storefront deals match a variant on its own SKU
or its parent's SKU. Promo codes go through pos-api's apply call, which takes one SKU per line, so a
code scoped to the parent SKU does not cover its variants; scope such codes to the variant SKUs or
the category instead.

#### Storefront listing: sort, price range and facets (2026-10-28)

`GET /{tenant}/catalog/items` merges the whole cached inventory candidate set with the live
overrides before it pages (see `ProxyService.ListItemsPage`), so sorting and filtering happen on
that merged set and every page is consistent across the catalogue:
- `sort`: `newest` is forwarded to inventory-api; `price_asc`, `price_desc` and `name` are applied
  locally. The candidate cache is shared by every key but `newest`.
- `min_price` / `max_price`: bound the list price, which is the lowest active variant price for a
  product with variants, else its own price.
- `attrs=size:M,colour:Red`: keeps products with an active variant carrying every value (no case);
  products without variants drop out while it is set. Facets are counted before it.
- `facets=1`: adds `facets {priceMin, priceMax, brands[], categories[], attributes{axis: []}}`, each
  entry `{id?, name, count}`, counted over the matching set before the price range so the slider
  spans the whole selection. Free (price 0) products do not move the price bounds.
- Items with variants carry `priceFrom` and `priceTo` ("From KSh x" on cards, a range on the
  product page). A variant lookup clears them, since one variant has one price.
Best-selling order still comes from pos-api sales (`/s2s` reports) and is ranked by the storefront.

**Erasure link check.** When a person is erased in the identity service, marketflow asks every service whether it still links the CRM contact before it deletes it. Ordering answers `GET /api/v1/s2s/{tenant}/crm-links/{contactID}` with `{"referenced": true|false}`, sent with the shared `X-API-Key` (`INTERNAL_SERVICE_KEY`). `{tenant}` is the tenant UUID or slug. The answer is true when any order carries the contact id in `orders.crm_contact_id`, the only column here that holds one, in any tenant: CRM contact ids are random UUIDs minted by marketflow, so a match anywhere is the same person, and a tenant mismatch can only answer "referenced", which keeps the contact. Only the flag is returned, and logs carry ids only. A bad contact id answers 400, a tenant ordering does not hold (unknown slug, or a UUID with no local tenant row, as after a tenant id drift) 404, and a missing or wrong key 401. marketflow treats a 404 as "cannot answer" and keeps the contact.

---

## External Third-Party Integrations

### M-Pesa (via Treasury App)

**Purpose**: Mobile money payments (STK Push, C2B, B2C)

**Configuration** (Tier 1 - Developer Only):
- Consumer Key: Stored encrypted at rest
- Consumer Secret: Stored encrypted at rest
- Passkey: Stored encrypted at rest
- Short Code: Configured per tenant (Tier 2)

**Flow**:
1. Customer initiates payment
2. Ordering backend creates payment intent via treasury-api
3. Treasury-api initiates M-Pesa STK Push
4. Customer confirms payment
5. Treasury-api sends webhook to ordering backend
6. Ordering backend updates order payment status

**Integration**: Handled via treasury-api, not directly

### Google Business Profile (reviews)

**Purpose**: Ask customers for a Google review after an order, and let the business read and
answer its Google reviews from the staff dashboard (`/{tenant}/dashboard/staff/integrations`).

**One review link with SSO (7 December 2026)**: the tenant's link also lives in SSO (auth-api tenant
metadata `google_review_url`), which the Vera chat widget and Hadia read. Connecting a Business
Profile location sends its link there too (`PUT {AUTH_SERVICE_URL}/api/v1/s2s/{slug}/google-review`,
`INTERNAL_SERVICE_KEY`, three tries with backoff and jitter); auth-api keeps a link a person pasted
in SSO. When ordering has no link of its own, the order pages and order events use SSO's
(`googlebusiness.ResolveReviewURL`, through the shared tenant cache).

**Business Profile for other services (8 December 2026)**: MarketFlow reads the connected profile
through ordering, which keeps the Google tokens. Shared `INTERNAL_SERVICE_KEY` as `X-API-Key`;
`{tenant}` is the slug or id.

| Route | Answer |
|---|---|
| `GET /api/v1/s2s/{tenant}/google/status` | `{configured, connected, status, place_id, location_id, location_name, review_url}` |
| `GET /api/v1/s2s/{tenant}/google/reviews?since=<RFC3339>&page_token=` | `{reviews:[{id, stars, text, author_name, create_time, update_time, reply:{comment, update_time} or null}], next_page_token, total, average_rating}`, newest change first; paging stops once `since` is passed |
| `PUT /api/v1/s2s/{tenant}/google/reviews/{reviewId}/reply` `{comment}` | `{status:"replied"}` |
| `GET /api/v1/s2s/{tenant}/google/location` | Business Information `Location`: `name, title, profile.description, regularHours.periods[{openDay, openTime{hours,minutes}, closeDay, closeTime}], phoneNumbers{primaryPhone, additionalPhones}, websiteUri, metadata{placeId, mapsUri, newReviewUri}` |
| `PATCH /api/v1/s2s/{tenant}/google/location` `{description?, regular_hours?, primary_phone?, website_uri?, special_hours?:[{date, closed, open, close}], services?:[{name, description}]}` | the updated `Location`. Only these fields; ordering builds the `updateMask`, and keeps the profile's other phone numbers (Google needs the whole `phoneNumbers` object). Special hours replace the same dates and services are added by name; everything else on the profile stays. Since 16 December 2026 the `Location` also carries `specialHours, categories, serviceItems, openInfo` and the metadata flags `hasGoogleUpdated, hasPendingEdits, canModifyServiceList, hasVoiceOfMerchant` |
| `POST /api/v1/s2s/{tenant}/google/posts` `{topic_type, summary, media_url, cta{action_type, url}, offer{coupon, redeem_url, terms}, event{title, start, end}}` | 201 with Google's `LocalPost` (`name, topicType, summary, searchUrl, state, createTime, ...`). Topic types STANDARD, OFFER and EVENT; Google allows no product posts through the API; start and end are dates or RFC 3339 times |
| `GET /api/v1/s2s/{tenant}/google/posts?page_token=` | `{localPosts:[LocalPost], nextPageToken}` |
| `DELETE /api/v1/s2s/{tenant}/google/posts/{postId}` | `{status:"deleted"}` |
| `POST /api/v1/s2s/{tenant}/google/photos` `{source_url, category, description}` | 201 with Google's `MediaItem`. The category defaults to ADDITIONAL; Google needs photos of at least 250 px on the short side and 10 KB |
| `GET /api/v1/s2s/{tenant}/google/photos?page_token=` | `{mediaItems, totalMediaItemCount, nextPageToken}` |
| `GET /api/v1/s2s/{tenant}/google/performance?from=&to=&metrics=` | `{from, to, metrics:{METRIC:[{date, value}]}}`. The range defaults to the last 28 days, at most 180; the default metrics are impressions by maps and search on desktop and mobile, calls, direction requests and website clicks |
| `GET /api/v1/s2s/{tenant}/google/keywords?from=&to=&page_token=` | `{keywords:[{keyword, value, below_threshold}], next_page_token}`, the monthly search terms. `below_threshold` means Google only says the count is under `value` |

Errors are `{code, error}`:
- 400 `invalid_request`.
- 404 `tenant_not_found`.
- 409 `not_connected`, `no_location` or `reconnect`, each with `status`.
- 503 `not_configured`.
- 503 `gbp_not_approved`: the Cloud project has no Business Profile API access yet (quota 0 or API disabled). Do not retry it.
- 502 `google_error`, after ordering's own three tries with backoff and jitter on 429 and 5xx.

The staff page shows the not-approved case as a plain message too.

**Review link (works without Google approval)**: the business pastes the review link from its
Business Profile ("Ask for reviews") or its Place ID. `PUT /{tenant}/admin/integrations/google/review-link`
with `{"value": "..."}` stores it in the tenant service-config key `google_review_url`. A Place ID
becomes `https://search.google.com/local/writereview?placeid=<PLACE_ID>`; only https links on
Google hosts are accepted. `DELETE` on the same path removes it. The customer sees "Review us on
Google" on the order page once the order is delivered or completed (`GET /{tenant}/integrations/google/review-url`,
public), and `ordering.order.completed` / `ordering.order.delivered` carry it as `google_review_url`
for the order email. There is no platform-wide default link.

**OAuth connection (needs the platform's Google OAuth client)**: connect, pick a location, list
reviews (50 a page, `page_token` for more) and reply. Picking a location rewrites the review link
from the location's Place ID. Tokens are stored AES-256-GCM encrypted (`encrypted_tokens`) under the
key from `KeyProvider` and refreshed when they expire; when Google refuses the refresh token the
status becomes `reconnect`. The integration is tenant-wide; the outlet header is ignored. Every
admin route needs `ordering.config.manage` and works on the URL tenant only. The callback tenant
comes from the signed state, and on the older tenant callback path it must match the URL tenant.

**The Google client is saved in the app (16 December 2026)**: a platform owner enters it under
Platform, Google Business (`GET` and `PUT /api/v1/admin/google-client`, platform owner only). It is
kept in the platform service-config rows `google_business_client_id`, `google_business_client_secret`
(encrypted) and `google_business_redirect_url`, and takes effect within 30 seconds. The secret is
never returned; leaving it empty keeps the saved one for the same client ID. Saving is refused when
the server has no real encryption key. The client must come from the Cloud project Google approved
for the Business Profile APIs, which is not the project of our sign-in client.

**Fallback configuration** (env from the `ordering-backend-secrets` Secret, used when nothing is
saved):

| Env | Value |
|---|---|
| `GOOGLE_OAUTH_CLIENT_ID` | OAuth client ID (Web application) |
| `GOOGLE_OAUTH_CLIENT_SECRET` | OAuth client secret |
| `GOOGLE_OAUTH_REDIRECT_URL` | `https://orderingapi.codevertexafrica.com/api/v1/integrations/google/callback` |
| `GOOGLE_FRONTEND_INTEGRATIONS_URL` | optional, default `https://ordering.codevertexafrica.com/{tenant}/dashboard/staff/integrations` |

All three OAuth values must be set, in the app or the env, or the connect path stays off (`configured: false`) and the
page offers the review link only. In Google Cloud the project needs the OAuth consent screen with
the `https://www.googleapis.com/auth/business.manage` scope, the redirect URI above, and these APIs
enabled: My Business Account Management API, My Business Business Information API and the
Google My Business API (v4, reviews). Google grants Business Profile API access per project after
an access request; until then the API calls fail with quota 0 and only the review link works.

**New-review notifications (Pub/Sub push, off by default)**: rather than polling for reviews, I
have Google post new and updated reviews to a Pub/Sub topic. A push subscription delivers them to
`POST /api/v1/integrations/google/pubsub`. Ordering checks the Google-signed OIDC token on each
push, reads the review with the tenant's token and publishes `ordering.google_review.received`
for MarketFlow and the other apps. The event's aggregate is the connection. Its payload is
`notification_type` (NEW_REVIEW or UPDATED_REVIEW), `review_name`, `location`, `location_name` and
`place_id`. When the review can be read it also carries `review_id`, `star_rating`, `comment`,
`reviewer_name`, `create_time`, `update_time` and `has_reply`. Picking a location points that
Google account at the topic (`accounts/{id}/notificationSetting`). Unknown locations and other
notification types are acknowledged and dropped. When a publish fails, the push gets a 503 and
Pub/Sub sends it again.

| Env | Value |
|---|---|
| `GOOGLE_GBP_PUBSUB_TOPIC` | `projects/<project>/topics/<topic>` |
| `GOOGLE_GBP_PUBSUB_AUDIENCE` | the audience set on the push subscription, normally `https://orderingapi.codevertexafrica.com/api/v1/integrations/google/pubsub` |
| `GOOGLE_GBP_PUBSUB_SERVICE_ACCOUNT` | the service account email the push subscription signs as |

All three must be set; with any one missing, the endpoint answers 404 and no account is
subscribed. Setup in the same Cloud project, once Business Profile API access is approved:

1. Enable the My Business Notifications API and the Cloud Pub/Sub API.
2. Create the topic. Grant `mybusiness-api-pubsub@system.gserviceaccount.com` the Pub/Sub
   Publisher role on it, so Google can post to it.
3. Create a service account for the push (no keys needed). Create a push subscription on the
   topic with the endpoint URL above, authentication on, that service account, and the endpoint
   URL as the audience.
4. Set the three env values in `ordering-backend-secrets` and restart ordering-backend.
5. Re-pick the location on each connected business's integrations page (or pick it for the first
   time) so its account is subscribed.

### Self-Hosted Routing (Valhalla + TileServer-GL)

**Purpose**: Geocoding, distance matrix, route ETA, map tile rendering

**Architecture**: All mapping and routing is handled by the self-hosted stack, replacing Google Maps / Mapbox:
- **Routing engine**: Valhalla at `https://routing.codevertexafrica.com` (internal: `http://valhalla.logistics.svc.cluster.local:8002`)
- **Map tiles**: TileServer-GL at `https://tiles.codevertexafrica.com` (internal: `http://tileserver.logistics.svc.cluster.local:8080`)
- **Frontend library**: `@bengo-hub/maps` (MapLibre GL JS wrapper, shared NPM package)
- **Data source**: OpenStreetMap Kenya extract from Geofabrik, auto-refreshed weekly

**Configuration**:
- No API keys required (self-hosted, no per-request charges)
- Routing accessed via logistics-api wrapper: `GET /api/v1/{tenant}/routing/*`
- logistics-api adds Redis caching + rate limiting on top of Valhalla

**Use Cases**:
- Address geocoding (via Valhalla + PostGIS)
- Delivery distance calculation
- Route optimization
- ETA estimation
- Distance matrix (batch)
- Isochrone (reachability polygons)

### S3-Compatible Storage

**Purpose**: Media asset storage (menu images, receipts, documents)

**Configuration** (Tier 1):
- Access Key ID: Stored encrypted
- Secret Access Key: Stored encrypted
- Bucket Name: Configured per tenant (Tier 2)
- Region: Environment variable

**Use Cases**:
- Menu item images
- Receipt storage
- Document attachments
- Brand assets

---

## Integration Patterns

### 1. REST API Pattern (Synchronous)

**Use Case**: Immediate data retrieval, payment processing

**Implementation**:
- HTTP client with retry logic
- Circuit breaker pattern
- Request timeout (5 seconds default)
- Idempotency keys for mutations

### 2. Event-Driven Pattern (Asynchronous)

**Use Case**: Order status updates, notifications, inventory changes

**Transport**: NATS JetStream

**Flow**:
1. Service publishes event to NATS
2. Subscriber services consume event
3. Process event and update local state
4. Publish response events if needed

**Reliability**:
- At-least-once delivery
- Event deduplication via event_id
- Retry on failure
- Dead letter queue for failed events

### 3. Webhook Pattern (Callbacks)

**Use Case**: Payment status, delivery updates, settlement notifications

**Implementation**:
- Webhook endpoints in ordering-backend
- Signature verification (HMAC-SHA256)
- Retry logic for failed deliveries
- Idempotency handling

### 4. WebSocket/SSE Pattern (Real-Time)

**Use Case**: Live driver tracking, order status updates

**Implementation**:
- WebSocket connection to logistics-service
- Server-Sent Events for order updates
- Automatic reconnection on failure
- Message queuing for offline clients

---

## Two-Tier Configuration Management

### Tier 1: Developer/Superuser Configuration

**Visibility**: Only developers and superusers

**Configuration Items**:
- API keys and secrets (treasury, notifications, logistics, inventory, POS)
- OAuth client secrets
- Database credentials
- Encryption keys
- Webhook signing secrets
- S3 access keys

**Storage**:
- Encrypted at rest in database (AES-256-GCM)
- K8s secrets for runtime
- Vault for production secrets

**Management**:
- Admin API endpoints (superuser only)
- Key rotation every 90 days

### Tier 2: Business User Configuration

**Visibility**: Normal system users (tenant admins)

**Configuration Items**:
- M-Pesa short code
- S3 bucket name
- Notification preferences
- Feature toggles
- Brand settings (colors, logos)
- Webhook URLs (non-sensitive)

**Storage**:
- Plain text in database (non-sensitive)
- Tenant-specific configuration tables

**Management**:
- Self-service API endpoints
- Tenant admin UI

---

## Event-Driven Architecture

### Event Catalog

#### Checkout consent, CRM link and crm_contact_id on order events (14 Dec 2026)

The checkout shows "By placing this order you agree to {business}'s Terms and Privacy policy" above Place order. The links
come from `GET /{tenant}/config` (`terms_url`, `privacy_url`, `policy_owner`): the business's own `terms_url` /
`privacy_url` from its SSO tenant metadata first, Codevertex's general pages (accounts.codevertexafrica.com
`/terms-of-service` and `/privacy`) for whatever the business has not set. The storefront sends what it showed as
`consent: {termsUrl, privacyUrl, policyOwner}` on `POST /{tenant}/checkout` and `POST /{tenant}/checkout/guest`.

Right after the order is created, before `ordering.order.created` goes out (`linkCustomer`, `internal/modules/ordering/checkout_consent.go`):
- the consent is kept on the order (`metadata.checkout_consent`: accepted_at, terms_url, privacy_url, policy_owner, version, source);
- the customer is upserted to MarketFlow (`POST /api/v1/internal/contacts/upsert`, 3 s cap, one retry on a network error
  or 5xx after 200 to 400 ms) with `source: "ordering"`, `subscribed_email` and `subscribed_sms` on (SMS covers
  WhatsApp), `consent_at`, and metadata `terms_accepted_at`, `terms_source`, `terms_policy_owner`, `terms_url`,
  `privacy_url`, `terms_version`. MarketFlow never switches a channel back on for someone who opted out of it. No
  consent sent (an older storefront) means no subscription change;
- a signed-in customer's SSO birthday (user metadata `birthday`, copied from the auth user event's `profile.birthday`)
  goes as `birthday`; it only fills a contact that has none, and one MarketFlow refuses is dropped so the link still forms;
- the returned id is stored in `orders.crm_contact_id`. `BuildCheckoutResult` tries again when the first call failed.

Every customer order event published for a linked order carries `crm_contact_id` (`events.WithCRMContact`, stamped in
`Publisher.Publish`). notifications-api uses it to find the customer's phone or email when the event has none: a
signed-in customer whose account has no phone used to get no WhatsApp at all.

#### Outbound Events (Published by Ordering-Backend)

**cafe.order.created**
```json
{
  "event_id": "uuid",
  "event_type": "cafe.order.created",
  "tenant_id": "tenant-uuid",
  "timestamp": "2024-12-05T10:30:00Z",
  "data": {
    "order_id": "order-uuid",
    "customer_id": "user-uuid",
    "cafe_id": "cafe-uuid",
    "total_amount": 1500.00,
    "currency": "KES"
  }
}
```

**cafe.order.ready**
```json
{
  "event_id": "uuid",
  "event_type": "cafe.order.ready",
  "tenant_id": "tenant-uuid",
  "timestamp": "2024-12-05T10:30:00Z",
  "data": {
    "order_id": "order-uuid",
    "cafe_id": "cafe-uuid",
    "delivery_address": {...}
  }
}
```

**cafe.loyalty.points_awarded**
```json
{
  "event_id": "uuid",
  "event_type": "cafe.loyalty.points_awarded",
  "tenant_id": "tenant-uuid",
  "timestamp": "2024-12-05T10:30:00Z",
  "data": {
    "user_id": "user-uuid",
    "order_id": "order-uuid",
    "points": 150
  }
}
```

#### Inbound Events (Consumed by Ordering-Backend)

**logistics.task.assigned**
```json
{
  "event_id": "uuid",
  "event_type": "logistics.task.assigned",
  "tenant_id": "tenant-uuid",
  "timestamp": "2024-12-05T10:30:00Z",
  "data": {
    "task_id": "task-uuid",
    "order_id": "order-uuid",
    "rider_id": "rider-uuid"
  }
}
```

**treasury.payment.success**
```json
{
  "event_id": "uuid",
  "event_type": "treasury.payment.success",
  "tenant_id": "tenant-uuid",
  "timestamp": "2024-12-05T10:30:00Z",
  "data": {
    "payment_id": "payment-uuid",
    "order_id": "order-uuid",
    "amount": 1500.00,
    "provider_reference": "mpesa-ref-123"
  }
}
```

---

## Integration Security

### Authentication

**JWT Tokens**:
- Validated via `shared/auth-client` library
- JWKS from auth-service
- Token claims include tenant_id for scoping

**API Keys** (Service-to-Service):
- Stored in K8s secrets
- Rotated quarterly
- Per-tenant API keys for external integrations

### Authorization

**Tenant Isolation**:
- All requests scoped by tenant_id
- Provider credentials isolated per tenant
- Data isolation enforced at database level

**RBAC**:
- Service-level roles (admin, operator, viewer)
- Tenant admin roles
- Fine-grained permissions per operation

### Secrets Management

**Encryption**:
- Secrets encrypted at rest (AES-256-GCM)
- Decrypted only when used
- Key rotation every 90 days

**Access Control**:
- Tier 1 secrets: Superuser only
- Tier 2 configuration: Tenant admin access
- Audit logging for all secret access

### Webhook Security

**Signature Verification**:
- HMAC-SHA256 signatures
- Secret shared via K8s secret
- Timestamp validation (5-minute window)
- Nonce validation (prevent replay attacks)

---

## Error Handling & Resilience

### Retry Policies

**Exponential Backoff**:
- Initial delay: 1 second
- Max delay: 30 seconds
- Max retries: 3

**Circuit Breaker**:
- Opens after 5 consecutive failures
- Half-open after 60 seconds
- Closes on successful request

### Fallback Strategies

**Service Unavailable**:
- Return 503 Service Unavailable
- Log error for monitoring
- Alert operations team
- Queue requests for retry

**Event Delivery Failure**:
- Retry with exponential backoff
- Dead letter queue after max retries
- Manual reconciliation interface

### Status transitions and duplicate events

Every status change (admin, POS S2S, pos.* and logistics.task.* consumers) goes through
`OrderService.UpdateOrderStatus`, and cancellations through `CancelOrder`. Both decide the
transition's effects first (`planTransition`: COD paid flag and treasury settlement, loyalty and
stock consumption, prepaid refund, reservation release), write the status with a compare-and-set
on the previous status, and run the effects only when that write won. Logistics publishes both
`task.delivered` and `task.completed` for one drop-off, and JetStream redelivers; only one handler
ever finalizes the order. A rejection through `PUT /admin/orders/{id}/status` with `cancelled` is
handled by `CancelOrder`, so it also publishes `ordering.order.cancelled` and returns redeemed points.

Rules enforced on the API:
- Customers can cancel their own order only while it is `pending` or `confirmed` (409 after the
  kitchen starts).
- `DELETE /admin/orders/{id}` works only for finished orders and pending orders never shown to the
  outlet (409 otherwise; reject the order instead).

### Logistics calls and task events (2026-10-06)

| Need | How |
|---|---|
| Create a task (manual "arrange delivery", rider assign fallback) | `POST /api/v1/s2s/dispatch/{tenant_uuid}/tasks` with `X-API-Key: INTERNAL_SERVICE_KEY` |
| Assign a rider | `POST /api/v1/s2s/dispatch/{tenant_uuid}/tasks/{id}/assign` (service key) |
| Live tracking for the customer | `GET /api/v1/s2s/dispatch/{tenant_uuid}/tasks/{id}/tracking` (service key). Returns status, `rider_location`, `rider_name`, `rider_phone`, `eta_minutes`, `eta_at`, `distance_km`. Rider details are only filled while a rider works the task. |
| Cancel a task | Not called. logistics-api closes the order's task itself when it consumes `ordering.order.cancelled`; dispatchers cancel from the logistics board. The old `POST /orders/{id}/delivery/cancel-task` route was removed. |

`GET /orders/{id}/delivery/tracking` and the `rider_location` event of the order SSE stream
(`/orders/{id}/track`, every 30 s while out for delivery) carry the rider's position, name, phone,
ETA and distance. ETA and distance are left out until logistics has computed them. When logistics
does not answer, the stored assignment is returned instead.

Every `logistics.task.*` consumer skips (acknowledges) events whose `source_service` is set and is
not `ordering`. POS till deliveries publish `source_service: pos` with a bare POS order id as the
reference; before this they failed, redelivered and left stray assignment rows.

`logistics.task.unassigned` (durable `ord-logistics-task-unassigned`) arrives when a rider declines
before pickup or a dispatcher takes the job back. The assignment returns to `pending` with no rider
and `metadata.needs_rider`, and the order's metadata gets `delivery_status: needs_rider` with
`rider_id`, `rider_name` and `rider_phone` cleared. Both writes are conditional: a newer rider who
was already stamped is kept, an order that is out for delivery or finished is left alone, and a
replayed event writes nothing. The next `task.assigned` fills the rider in again.

`ordering.order.ready` always carries `outlet_location` with the outlet's name, address and phone;
`latitude` and `longitude` are added only when the outlet has both. Before, an outlet without
coordinates sent no pickup details at all.

### Online payment retry window (2026-10-06)

An online-payment order (M-Pesa STK, PayHero, Paystack) whose payment is declined, cancelled or
times out is not cancelled straight away. It stays `pending` with its stock held until its retry
window closes, and the customer can pay again from the order page.

- Window: tenant service config `orders.payment_retry_window_minutes` (default 30, clamped to
  5 minutes .. 24 hours), counted from `placed_at`. Checkout stamps the deadline on the order as
  `metadata.payment_retry_until`, so the poller never reads config per order. Orders without the
  stamp use `placed_at` + 30 minutes.
- Each failed, cancelled or expired attempt is recorded once per intent: `payment_attempts`,
  `payment_last_failure_reason`, `payment_last_attempt_at`, `payment_last_failed_intent`.
- Every intent created for the order is listed in `metadata.payment_intent_ids`; the current one
  is also written to the `payment_intent_id` column (it was never persisted before, so the poller
  could not check treasury and timed orders out on age alone, and staff payment prompts always
  answered "order has no payment intent").
- Order reads carry `paymentRetry` (`open`, `until`, `attempts`, `retries`, `lastFailureReason`,
  `lastAttemptAt`) while an online-payment order is unpaid. Admin list rows carry it too.

Retry endpoints: `POST /{tenant}/orders/{orderId}/payment/retry` (the order's customer, or staff
with orders.manage) and `POST /{tenant}/orders/guest/{orderId}/payment/retry` (public order page;
the order id is the capability, a `session_id` query must match when sent). The current intent is
checked first: succeeded confirms the order through the normal paid path and answers 409; still
processing answers 409 (a prompt is open); pending (never completed) is returned again; failed,
cancelled or expired is recorded and a fresh intent is created with its own reference
(`payref.BuildAttempt`, `ORD-...-R2`), because treasury returns the existing intent for a reused
reference and refuses to initiate a closed one. A retry slot is claimed in one compare-and-set
metadata write: at most 5 retries per order, 20 seconds apart (429), only while the window is open
(410). The response is `{paymentIntentId, initiateUrl, amount, currency, retryUntil, reused}`, the
same intent and initiate URL checkout returns, and the storefront opens the shared treasury payment
modal with it.

Payment poller (every 2 minutes, one replica per period via `ClaimPeriod`): keyset pages of 50 on
`(placed_at, id)` over the partial index `order_stale_payment_placed_at`, at most 10 pages per
sweep. For each order it checks every intent (current first, at most 6). A success on any intent,
including an earlier attempt, confirms the order. A failed current intent is recorded. Only when the
window has closed is the order cancelled (`CancelOrder`: stock hold released with tenant context,
`ordering.order.cancelled` tells the customer), and never while a status check failed or while the
last prompt is still processing within 10 minutes past the deadline.

Late and duplicate successes: the treasury consumer resolves the order from `entity_id`, so a
success on an older intent confirms the order exactly once (`UpdatePaymentStatus` compare-and-set).
The paying intent is stamped (`payment_paid_intent_id`, and `payment_intent_id` for refunds). A
second success after the order is already paid is listed in `payment_extra_paid_intents` and logged
for a refund. A success after the window closed and the order was cancelled is not fulfilled: the
order stays cancelled, payment_status becomes paid and a "needs reconciliation" warning is logged,
the existing late-payment handling; the refund is manual.

### Background jobs and reporting queries

| Job / query | Guard | Bounded by |
|---|---|---|
| Scheduled hand-off (1 min) | `ClaimPeriod` | partial index `order_scheduled_handoff_due`, handed-off orders filtered in SQL, batch 200 |
| Payment poller (2 min) | `ClaimPeriod` | partial index `order_stale_payment_placed_at`, keyset pages of 50, at most 10 pages per sweep; cancels only after the retry window; manual M-Pesa orders excluded (the outlet confirms them) |
| `GET /admin/orders/summary` | per request | SQL `GROUP BY` (status and currency, day, item); revenue counts paid orders that were not cancelled, refunded or timed out |
| `GET /admin/orders/counts` | per request | `GROUP BY status` over open statuses, served by the tenant and status indexes |
| Order lists | per request | page size from the shared pagination lib; items, delivery address and customer loaded per page, not per order |

### Monitoring

**Metrics**:
- API call latency (p50, p95, p99)
- API call success/failure rates
- Event publishing success rates
- Webhook delivery success rates

**Alerts**:
- High failure rate (>5%)
- Service unavailability
- Event delivery failures
- Rate limit exceeded

---

## References

- [Cross-Service Data Ownership](../../../shared-docs/CROSS-SERVICE-DATA-OWNERSHIP.md) — Canonical data ownership and reference-only pattern across services
- [Auth Service Integration](../auth-service/auth-service/docs/integrations.md)
- [Treasury App Integration](../finance-service/treasury-api/docs/integrations.md)
- [Logistics Service Integration](../logistics-service/logistics-api/docs/integrations.md)
- [Notifications Service Integration](../notifications-service/notifications-api/docs/integrations.md)

