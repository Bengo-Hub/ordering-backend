# API & Event Contract Guidelines

## REST

- Prefix all routes with `/v1/{tenant}` to enforce tenant scoping
- Use resource-oriented paths (`/orders/{id}/fulfilment`)
- Employ standard HTTP verbs and status codes; include `X-Request-ID`
- Validate request payloads using DTO structs + validator tags
- Generate OpenAPI specs via `oapi-codegen` or `swag` (tool TBD)

## gRPC / ConnectRPC

- Service definitions stored under `proto/` (to be added)
- Use Buf for linting, breaking change detection, and Go client generation
- Share compiled client libraries with other services (treasury, notifications)

## Events

- Publish domain events to NATS JetStream streams with durable consumers
- Adopt CloudEvents-compatible envelope:

```jsonc
{
  "id": "uuid",
  "source": "food-delivery/orders",
  "type": "order.created",
  "time": "2025-01-01T12:00:00Z",
  "specversion": "1.0",
  "datacontenttype": "application/json",
  "data": { ... }
}
```

- Maintain schemas under `docs/schemas/` and validate using JSON Schema or Avro

## Changing a placed order (service to service)

pos-api calls these with the internal service key. The workflow is in shared-docs
`docs/architecture/online-order-fulfilment.md`.

`POST /api/v1/{tenant}/s2s/orders/{orderId}/items/change` with `Idempotency-Key`:

- `remove`: `[{"line_id", "sku", "quantity"}]`. `sku` is for orders the outlet received before lines carried their id.
- `add`: `[{"inventorySku", "name", "quantity", "modifiers", "metadata"}]`, the same item shape as checkout. Prices come from the catalog, never from the caller.
- `settlement`: `refund` or `store_credit`, needed when a paid order gets cheaper.
- `reason`, `actor_name` (the staff member the change is recorded under), `expected_total` (the total staff agreed with the customer; another total answers `409`), `preview` (nothing is saved).

The answer holds the change with its settlement, `grand_total` and `amount_due`. The same key returns the
change already made and finishes a refund that was left open. `409` when the order already left the
outlet, was changed by someone else, or its payment is not confirmed yet.

`GET /api/v1/{tenant}/s2s/orders/{orderId}/balance` returns `status`, `payment_status`, `grand_total` and `amount_due`.
It asks treasury about an open balance, so a payment whose event was missed is counted.

Customers pay a balance with `POST /orders/{orderId}/payment/retry` (guests
`POST /orders/guest/{orderId}/payment/retry`). An order that owes a balance carries `balanceDue`.
A payment counts only when it covers the amount asked; one that is too small gets a `payment_short`
entry in the order's history and the order stays unpaid.
Customer responses keep `metadata.item_changes` without the staff member's name, payment ids and
internal messages.

Event `ordering.order.items_changed`: the change (`removed`, `added`, `old_total`, `settlement`) and the
whole order as it is now (`items`, `grand_total`, `amount_paid`, `amount_due`, `cash_on_delivery`). Drop an
event whose `items_revision` is lower than the one you have, or whose `as_of` is older at the same
revision. It goes out again when a balance is paid.

## Versioning Strategy

- Backwards-compatible changes only within `v1`
- Introduce new endpoints/fields with default values; avoid breaking renames/removals
- For major breaking changes, launch `/v2` alongside `/v1` with migration plan

## Testing & Governance

- Contract tests executed against API mocks before releasing changes
- API review board approves new endpoints and events to keep parity across services
