# Sprint 5 - Order Fulfilment & Logistics Integration

**Duration**: Weeks 10-11
**Status**: ✅ Complete (January 2026)

---

## Overview

Sprint 5 focuses on integrating with the logistics service for delivery task creation, task status updates, and live driver tracking. **IMPORTANT**: All rider, driver, fleet, and delivery task data is owned by `logistics-service`. Ordering-backend stores only `rider_id` references and consumes logistics-service APIs.

**Update 2026-10-10, delivery pricing:** delivery areas, geofencing and delivery fees are also owned by logistics-service. Checkout prices every delivery through `FeeService.PriceDelivery`, which calls the logistics S2S quote (cached per tenant, outlet and pin for the quote's own lifetime via the shared cache's `GetOrSetTTL`). The quote snapshot is stored in `orders.metadata.delivery_quote` and `ordering.order.ready` carries `delivery_zone_id`, `delivery_zone_name` and `distance_km`, which logistics records on the task (rider earnings by real distance, zone-aware dispatch). See logistics-api `docs/delivery-zones.md`.

---

## Objectives

1. Logistics service integration
2. Delivery task creation
3. Task status consumption
4. Live driver tracking (WebSocket/SSE)
5. Rider reference queries
6. Proof of delivery handling

---

## Technology Stack

### Real-Time Communication
- **WebSocket**: Live driver location updates
- **SSE**: Server-Sent Events for order status
- **Event Bus**: NATS JetStream for task events

### Integration
- **REST API**: Logistics service API client
- **Webhooks**: Task status callbacks

---

## User Stories

### US-5.1: Delivery Task Creation
**As a** cafe administrator
**I want** to create delivery tasks when orders are ready
**So that** riders can pick up and deliver orders

**Acceptance Criteria**:
- [x] Automatic task creation on order ready (`internal/modules/fulfilment/events.go`)
- [x] Manual task creation option (`POST /{tenant}/orders/{id}/delivery/create-task`)
- [x] Task details include order and delivery address
- [x] Task status tracking (via `OrderAssignment` entity)

### US-5.2: Task Status Updates
**As a** customer
**I want** to see real-time order status updates
**So that** I know when my order will arrive

**Acceptance Criteria**:
- [x] Order status updates from logistics events (webhook handlers)
- [x] Status timeline display (via assignment status history)
- [x] ETA updates (via `DeliveryWindow` entity)
- [x] Delivery confirmation (via `ProofOfDelivery` entity)

### US-5.3: Live Driver Tracking
**As a** customer
**I want** to see my driver's location in real-time
**So that** I can track my delivery

**Acceptance Criteria**:
- [ ] WebSocket connection to logistics service (deferred)
- [x] Real-time location updates (via REST API polling: `GET /{tenant}/orders/{id}/delivery/tracking`)
- [ ] Map display with driver location (frontend)
- [x] ETA calculation based on location (via logistics service tracking API)

### US-5.4: Rider Information
**As a** customer
**I want** to see rider information
**So that** I can contact the rider if needed

**Acceptance Criteria**:
- [x] Query rider details from logistics-service API (`GET /v1/{tenant}/fleet-members/{id}`)
- [x] Rider contact information (from logistics-service via `GetFleetMember`)
- [x] Rider rating display (from logistics-service via `GetFleetMember`)
- [x] Rider photo display (from logistics-service via `GetFleetMember`)
- **Note**: All rider data comes from logistics-service, ordering-backend only stores `rider_id` reference

### US-5.5: Proof of Delivery
**As a** cafe administrator
**I want** to receive proof of delivery
**So that** I can confirm order completion

**Acceptance Criteria**:
- [x] PoD artifacts (signature, photo, OTP) - via `ProofOfDelivery` entity
- [x] PoD storage and retrieval (via webhook handler and repository)
- [ ] PoD display in order details (frontend)
- [x] PoD validation (signature verification, OTP verified flag)

### US-5.6: Changing the items of a placed order (added 2026-12-27)
**As a** cashier
**I want** to swap, drop or add an item when a customer calls after ordering
**So that** the kitchen, the bill, the stock and the money all follow one change

The workflow is in shared-docs `docs/architecture/online-order-fulfilment.md`, the API in `docs/api-contracts.md`.

**Acceptance Criteria** (code written, release pending):
- [x] Change with preview, catalog prices, idempotency and a stock hold that follows (`item_change_service.go`)
- [x] Cheaper order: refund or store credit, chosen by staff
- [x] Dearer order: the kitchen starts at once and the balance is collected by link, at the counter or by the rider
- [x] No hand-over while a balance is open
- [x] `ordering.order.items_changed` for pos-api and logistics-api
- [x] Customer responses without staff names, payment ids and internal messages
- [x] Storefront: balance to pay, the last change and its refund on the order pages (code written, release pending)
- [x] Customer messages: order changed (with refund, store credit or balance link) and refund sent. Email and SMS are live; Meta approved the WhatsApp template `ordering_order_changed_v1_btn` on 28 December 2026. A tenant with its own WhatsApp account still needs the template on that account
- [x] A finished order leaves stock once, items without a recipe included (`stock_settlement.go`, release pending)

---

## API Endpoints

### Delivery Tasks

**POST /api/v1/{tenant}/orders/{id}/create-delivery-task**
- Create delivery task for order
- Request: `{ "priority": "normal", "instructions": "..." }`
- Response: Task reference from logistics service

**GET /api/v1/{tenant}/orders/{id}/delivery-task**
- Get delivery task details
- Response: Task status, rider info, ETA

**POST /api/v1/{tenant}/orders/{id}/cancel-delivery-task**
- Cancel delivery task
- Request: `{ "reason": "..." }`

### Live Tracking

**GET /api/v1/{tenant}/orders/{id}/tracking**
- Get real-time tracking data
- Response: Driver location, ETA, status

**WebSocket /ws/orders/{id}/tracking**
- WebSocket connection for live updates
- Streams: Location updates, status changes, ETA updates

---

## Database Schema

### Fulfilment Module

**order_assignments**
- `id` (UUID, PK)
- `order_id` (UUID, FK → orders)
- `rider_id` (VARCHAR) - Reference from logistics service
- `logistics_task_id` (VARCHAR) - Reference from logistics service
- `status` (VARCHAR, default: 'pending')
- `assigned_at` (TIMESTAMPTZ)
- `accepted_at` (TIMESTAMPTZ)
- `picked_up_at` (TIMESTAMPTZ)
- `completed_at` (TIMESTAMPTZ)
- `rejected_reason` (TEXT)
- `metadata` (JSONB)

**delivery_windows**
- `id` (UUID, PK)
- `order_id` (UUID, FK → orders)
- `eta_start` (TIMESTAMPTZ)
- `eta_end` (TIMESTAMPTZ)
- `actual_arrival` (TIMESTAMPTZ)
- `actual_dropoff` (TIMESTAMPTZ)

**proof_of_delivery**
- `id` (UUID, PK)
- `order_id` (UUID, FK → orders)
- `logistics_task_id` (VARCHAR)
- `signature_url` (VARCHAR)
- `photo_urls` (JSONB)
- `otp_verified` (BOOLEAN)
- `delivered_at` (TIMESTAMPTZ)
- `metadata` (JSONB)

---

## Code Structure

### Module Organization

**Fulfilment Module** (`internal/modules/fulfilment/`):
- `task.go` - Delivery task domain models and service
- `tracking.go` - Live tracking service
- `pod.go` - Proof of delivery domain models and service

**Logistics Client** (`internal/platform/logistics/`):
- `client.go` - Logistics service REST API client
- `websocket.go` - WebSocket client for live tracking
- `events.go` - Event handler for logistics events

---

## Integration Points

### Logistics Service
**Entity Ownership**: All rider, driver, fleet, delivery task, shift, telemetry, and proof-of-delivery data is owned by `logistics-service`.

**REST API Usage**:
- Task creation: `POST /v1/{tenant}/tasks`
- Rider queries: `GET /v1/{tenant}/fleet-members` (all rider data from logistics-service)
- Task status: `GET /v1/{tenant}/tasks/{id}`
- **DO NOT** store rider profiles or fleet data in ordering-backend

**WebSocket/SSE**: Live driver location stream from logistics-service

**Events Consumed**:
  - `logistics.task.assigned` - Rider assigned (stores only `rider_id` reference)
  - `logistics.task.accepted` - Rider accepted
  - `logistics.task.en_route` - Rider en route
  - `logistics.task.completed` - Delivery completed
  - `logistics.task.cancelled` - Task cancelled
  - `logistics.route.updated` - ETA updated

**Events Published**:
  - `cafe.order.ready` - Order ready for delivery (triggers task creation in logistics-service)

**Events Published**:
- `cafe.order.ready` - Order ready for delivery (triggers task creation)

### Order Service
- **Integration**: Order status updates from task events
- **Status Mapping**: Task status → Order status

---

## Testing Strategy

### Unit Tests
- Task creation service tests
- Event handler tests
- WebSocket client tests

### Integration Tests
- End-to-end delivery flow
- WebSocket connection and message handling
- Event processing from logistics service
- Proof of delivery handling

---

## Deliverables

- [x] Logistics service REST API client (`internal/platform/logistics/client.go`)
- [x] Delivery task creation (`internal/modules/fulfilment/task_service.go`)
- [x] Task status event handlers (`internal/modules/fulfilment/webhook_service.go`)
- [ ] WebSocket client for live tracking (deferred - requires logistics service WebSocket support)
- [x] Rider information queries (via logistics-service API, not stored locally)
- [x] Proof of delivery handling (`internal/modules/fulfilment/webhook_service.go`)
- [x] Order status updates from logistics (via webhook events)
- [x] Database migrations (Ent schemas auto-migrate)
- [ ] Integration tests

---

## Dependencies

- Logistics service for all rider/driver/fleet logic (ordering-backend only stores `rider_id` references)
- WebSocket support in logistics service
- NATS JetStream for events

---

## Next Steps

- Sprint 6: Notifications & Ops
  - Event pipeline to notifications service
  - SLA monitoring
  - Issue escalation
  - Support endpoints

