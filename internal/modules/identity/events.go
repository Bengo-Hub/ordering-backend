package identity

import (
	"context"
	"fmt"
	"strings"
	"time"

	sharedevents "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// EventHandler handles events from auth-service for user synchronization.
type EventHandler struct {
	service *Service
	logger  *zap.Logger
	// OutletKnown reports whether ordering mirrors an outlet (only ordering use cases are
	// mirrored). Nil admits every user, the behaviour before relevance gating.
	OutletKnown func(ctx context.Context, tenantID, outletID uuid.UUID) bool
	// ProductActive reports whether the tenant has ordering switched on in its subscription.
	// Nil admits every tenant.
	ProductActive func(ctx context.Context, tenantID string) bool
	// LinkGuestOrders attaches the tenant's guest orders placed with a verified email or phone
	// to the new customer. Nil skips linking.
	LinkGuestOrders func(ctx context.Context, tenantID, customerID uuid.UUID, email, phone string) (int, error)
	// VerifiedPhone returns the auth user's verified phone, "" when there is none. Nil links by
	// email only.
	VerifiedPhone func(ctx context.Context, authUserID string) string
}

// linkGuestOrders gives a new customer their past guest orders at this tenant. Only proven
// contacts match: the email when auth-api marks it verified, the phone when auth-api holds it
// as verified. Best effort: a failure is logged and the sync still counts.
func (h *EventHandler) linkGuestOrders(ctx context.Context, evt *sharedevents.Event, user *User, authUserID string) {
	if h.LinkGuestOrders == nil || user == nil {
		return
	}
	email := ""
	if verified, _ := evt.Payload["email_verified"].(bool); verified {
		email = strings.ToLower(strings.TrimSpace(strFromPayload(evt.Payload, "email")))
		// Phone-only accounts carry a made-up address; it is nobody's real email.
		if strings.HasSuffix(email, ".local") {
			email = ""
		}
	}
	phone := ""
	if h.VerifiedPhone != nil {
		phone = h.VerifiedPhone(ctx, authUserID)
	}
	if email == "" && phone == "" {
		return
	}
	n, err := h.LinkGuestOrders(ctx, evt.TenantID, user.ID, email, phone)
	if err != nil {
		h.logger.Warn("link guest orders to new customer failed",
			zap.String("user_id", authUserID), zap.String("tenant_id", evt.TenantID.String()), zap.Error(err))
		return
	}
	if n > 0 {
		h.logger.Info("guest orders linked to new customer",
			zap.String("user_id", authUserID), zap.String("tenant_id", evt.TenantID.String()), zap.Int("orders", n))
	}
}

// orderingServiceRoles are role names only ordering uses: online store customers and the
// online order desk. Generic staff names prove nothing in a tenant that runs several products.
var orderingServiceRoles = map[string]bool{"customer": true, "order_desk": true, "online_orders": true}

// relevant reports whether an auth.user event concerns ordering (shared UserRelevance). Users
// already here keep their updates; anyone skipped is still provisioned on first sign-in.
func (h *EventHandler) relevant(ctx context.Context, evt *sharedevents.Event, authUserID uuid.UUID) bool {
	if h.OutletKnown == nil {
		return true
	}
	if u, err := h.service.repo.FindUserByAuthServiceID(ctx, authUserID); err == nil && u != nil {
		return true
	}
	if h.ProductActive != nil && !h.ProductActive(ctx, evt.TenantID.String()) {
		return false
	}
	return h.relevance().Relevant(ctx, evt.TenantID, evt.Payload)
}

// relevance is ordering's reading of an auth.user event: auth-api's services list when the event
// has one, else the role and outlet rules.
func (h *EventHandler) relevance() sharedevents.UserRelevance {
	return sharedevents.UserRelevance{Service: "ordering", ServiceRoles: orderingServiceRoles, OutletKnown: h.OutletKnown}
}

// revoked removes the local copy of the user when the event's services list leaves ordering out
// and the copy belongs to the event's tenant (a customer row made while shopping at another
// tenant's storefront is kept). Reports whether the event was handled that way; events without
// the list never are. Removal is the account-deletion one (HardDeleteUser): identity, addresses,
// carts and loyalty go; orders stay with the customer link cleared.
func (h *EventHandler) revoked(ctx context.Context, evt *sharedevents.Event, authServiceUserID uuid.UUID) (bool, error) {
	if !h.relevance().Revoked(evt.Payload) {
		return false, nil
	}
	u, err := h.service.repo.FindUserByAuthServiceID(ctx, authServiceUserID)
	if err != nil || u == nil || u.TenantID != evt.TenantID.String() {
		return true, nil // never provisioned here, or the copy belongs to another tenant
	}
	if _, err := h.service.HardDeleteUser(ctx, authServiceUserID); err != nil {
		return true, fmt.Errorf("identity: remove user outside ordering: %w", err)
	}
	h.logger.Info("user removed: not an ordering member", zap.String("user_id", authServiceUserID.String()))
	return true, nil
}

// NewEventHandler creates a new event handler.
func NewEventHandler(service *Service, logger *zap.Logger) *EventHandler {
	return &EventHandler{
		service: service,
		logger:  logger.Named("identity.EventHandler"),
	}
}

// strFromPayload extracts a string from the payload map, returning "" if absent or wrong type.
func strFromPayload(payload map[string]interface{}, key string) string {
	v, _ := payload[key].(string)
	return v
}

// HandleAuthUserCreated handles auth.user.created events.
func (h *EventHandler) HandleAuthUserCreated(ctx context.Context, evt *sharedevents.Event) error {
	userID := strFromPayload(evt.Payload, "user_id")
	authServiceUserID, err := uuid.Parse(userID)
	if err != nil {
		return fmt.Errorf("identity: invalid user_id in event: %w", err)
	}

	tenantID := evt.TenantID.String()
	if evt.TenantID == uuid.Nil {
		return fmt.Errorf("identity: tenant_id required in event")
	}
	if handled, err := h.revoked(ctx, evt, authServiceUserID); handled {
		return err
	}
	if !h.relevant(ctx, evt, authServiceUserID) {
		h.logger.Debug("skipping user outside ordering", zap.String("user_id", userID))
		return nil
	}

	// Convert roles []interface{} → []string
	var roles []string
	if raw, ok := evt.Payload["roles"].([]interface{}); ok {
		for _, r := range raw {
			if s, ok := r.(string); ok {
				roles = append(roles, s)
			}
		}
	}

	authUserData := map[string]interface{}{
		"id":        userID,
		"email":     strFromPayload(evt.Payload, "email"),
		"full_name": strFromPayload(evt.Payload, "full_name"),
		"phone":     strFromPayload(evt.Payload, "phone"),
		"status":    strFromPayload(evt.Payload, "status"),
		"roles":     roles,
		"metadata":  evt.Payload["metadata"],
		// The optional SSO birthday, kept for the order's CRM upsert (withSSOBirthday).
		"profile":  evt.Payload["profile"],
		"birthday": evt.Payload["birthday"],
	}

	user, err := h.service.SyncUserFromAuthService(ctx, authServiceUserID, tenantID, authUserData, "")
	if err != nil {
		h.logger.Error("Failed to sync user from auth.user.created event",
			zap.String("user_id", userID),
			zap.String("tenant_id", tenantID),
			zap.Error(err))
		return fmt.Errorf("identity: sync user from event: %w", err)
	}
	h.linkGuestOrders(ctx, evt, user, userID)

	h.logger.Info("User synced from auth.user.created event",
		zap.String("user_id", userID),
		zap.String("tenant_id", tenantID),
		zap.String("email", strFromPayload(evt.Payload, "email")))
	return nil
}

// HandleAuthUserUpdated handles auth.user.updated events.
func (h *EventHandler) HandleAuthUserUpdated(ctx context.Context, evt *sharedevents.Event) error {
	userID := strFromPayload(evt.Payload, "user_id")
	authServiceUserID, err := uuid.Parse(userID)
	if err != nil {
		return fmt.Errorf("identity: invalid user_id in event: %w", err)
	}

	if handled, err := h.revoked(ctx, evt, authServiceUserID); handled {
		return err
	}

	// Find user by auth_service_user_id
	user, err := h.service.repo.FindUserByAuthServiceID(ctx, authServiceUserID)
	if err != nil {
		h.logger.Warn("User not found for auth.user.updated event",
			zap.String("user_id", userID),
			zap.Error(err))
		tenantID := evt.TenantID.String()
		if evt.TenantID != uuid.Nil {
			if !h.relevant(ctx, evt, authServiceUserID) {
				return nil
			}
			authUserData := map[string]interface{}{
				"id":        userID,
				"email":     strFromPayload(evt.Payload, "email"),
				"full_name": strFromPayload(evt.Payload, "full_name"),
				"phone":     strFromPayload(evt.Payload, "phone"),
				"status":    strFromPayload(evt.Payload, "status"),
				"metadata":  evt.Payload["metadata"],
				"profile":   evt.Payload["profile"],
				"birthday":  evt.Payload["birthday"],
			}
			_, err = h.service.SyncUserFromAuthService(ctx, authServiceUserID, tenantID, authUserData, "")
			if err != nil {
				return fmt.Errorf("identity: create user from update event: %w", err)
			}
			return nil
		}
		return fmt.Errorf("identity: user not found and no tenant_id: %w", err)
	}

	authUserData := map[string]interface{}{
		"id":        userID,
		"email":     strFromPayload(evt.Payload, "email"),
		"full_name": strFromPayload(evt.Payload, "full_name"),
		"phone":     strFromPayload(evt.Payload, "phone"),
		"status":    strFromPayload(evt.Payload, "status"),
		"metadata":  evt.Payload["metadata"],
		"profile":   evt.Payload["profile"],
		"birthday":  evt.Payload["birthday"],
	}

	_, err = h.service.updateUserFromAuthService(ctx, user, authUserData)
	if err != nil {
		h.logger.Error("Failed to update user from auth.user.updated event",
			zap.String("user_id", userID),
			zap.Error(err))
		return fmt.Errorf("identity: update user from event: %w", err)
	}

	h.logger.Info("User updated from auth.user.updated event",
		zap.String("user_id", userID))
	return nil
}

// HandleAuthUserDeactivated handles auth.user.deactivated events.
func (h *EventHandler) HandleAuthUserDeactivated(ctx context.Context, evt *sharedevents.Event) error {
	userID := strFromPayload(evt.Payload, "user_id")
	authServiceUserID, err := uuid.Parse(userID)
	if err != nil {
		return fmt.Errorf("identity: invalid user_id in event: %w", err)
	}

	user, err := h.service.repo.FindUserByAuthServiceID(ctx, authServiceUserID)
	if err != nil {
		h.logger.Warn("User not found for auth.user.deactivated event",
			zap.String("user_id", userID),
			zap.Error(err))
		return nil
	}

	user.Status = "deactivated"
	now := time.Now()
	user.UpdatedAt = now
	user.SyncAt = &now
	user.SyncStatus = "synced"

	if err := h.service.repo.UpdateUser(ctx, user); err != nil {
		h.logger.Error("Failed to deactivate user from auth.user.deactivated event",
			zap.String("user_id", userID),
			zap.Error(err))
		return fmt.Errorf("identity: deactivate user from event: %w", err)
	}

	h.logger.Info("User deactivated from auth.user.deactivated event",
		zap.String("user_id", userID))
	return nil
}

// HandleAuthUserDeleted handles auth.user.deleted events — auth-api's real hard-delete
// (AdminPurgeUser). Delegates to Service.HardDeleteUser; see that method's doc comment
// (and EntRepository.HardDeleteUser's) for the full per-table hard-delete-vs-sever policy.
func (h *EventHandler) HandleAuthUserDeleted(ctx context.Context, evt *sharedevents.Event) error {
	userID := strFromPayload(evt.Payload, "user_id")
	authServiceUserID, err := uuid.Parse(userID)
	if err != nil {
		return fmt.Errorf("identity: invalid user_id in event: %w", err)
	}

	deleted, err := h.service.HardDeleteUser(ctx, authServiceUserID)
	if err != nil {
		h.logger.Error("Failed to hard-delete user from auth.user.deleted event",
			zap.String("user_id", userID), zap.Error(err))
		return fmt.Errorf("identity: hard-delete user from event: %w", err)
	}
	if deleted {
		h.logger.Info("User hard-deleted from auth.user.deleted event", zap.String("user_id", userID))
	}
	return nil
}

// HandleAuthTenantCreated handles auth.tenant.created events.
func (h *EventHandler) HandleAuthTenantCreated(ctx context.Context, evt *sharedevents.Event) error {
	tenantID := evt.TenantID
	if tenantID == uuid.Nil {
		return fmt.Errorf("identity: invalid tenant_id in event")
	}

	slug := strFromPayload(evt.Payload, "slug")
	if slug == "" {
		return fmt.Errorf("identity: slug required in tenant.created event")
	}

	status := strFromPayload(evt.Payload, "status")
	if status == "" {
		status = "active"
	}

	t := &Tenant{
		ID:     tenantID,
		Slug:   slug,
		Name:   strFromPayload(evt.Payload, "name"),
		Status: status,
	}

	if err := h.service.repo.UpsertTenant(ctx, t); err != nil {
		h.logger.Error("Failed to create tenant from auth.tenant.created event",
			zap.String("tenant_id", tenantID.String()),
			zap.String("slug", slug),
			zap.Error(err))
		return fmt.Errorf("identity: create tenant from event: %w", err)
	}

	h.logger.Info("Tenant created from auth.tenant.created event",
		zap.String("tenant_id", tenantID.String()),
		zap.String("slug", slug),
		zap.String("name", strFromPayload(evt.Payload, "name")))
	return nil
}

// HandleAuthTenantUpdated handles auth.tenant.updated events.
func (h *EventHandler) HandleAuthTenantUpdated(ctx context.Context, evt *sharedevents.Event) error {
	tenantID := evt.TenantID
	if tenantID == uuid.Nil {
		return fmt.Errorf("identity: invalid tenant_id in event")
	}

	slug := strFromPayload(evt.Payload, "slug")
	name := strFromPayload(evt.Payload, "name")
	status := strFromPayload(evt.Payload, "status")

	existing, err := h.service.repo.FindTenantByID(ctx, tenantID)
	if err != nil {
		h.logger.Warn("Tenant not found for auth.tenant.updated event, creating new tenant",
			zap.String("tenant_id", tenantID.String()),
			zap.Error(err))
		if slug == "" {
			return fmt.Errorf("identity: tenant not found and no slug provided: %w", err)
		}
		if status == "" {
			status = "active"
		}
		existing = &Tenant{
			ID:     tenantID,
			Slug:   slug,
			Name:   name,
			Status: status,
		}
	} else {
		if slug != "" {
			existing.Slug = slug
		}
		if name != "" {
			existing.Name = name
		}
		if status != "" {
			existing.Status = status
		}
	}

	if err := h.service.repo.UpsertTenant(ctx, existing); err != nil {
		h.logger.Error("Failed to update tenant from auth.tenant.updated event",
			zap.String("tenant_id", tenantID.String()),
			zap.Error(err))
		return fmt.Errorf("identity: update tenant from event: %w", err)
	}

	h.logger.Info("Tenant updated from auth.tenant.updated event",
		zap.String("tenant_id", tenantID.String()),
		zap.String("slug", existing.Slug))
	return nil
}
