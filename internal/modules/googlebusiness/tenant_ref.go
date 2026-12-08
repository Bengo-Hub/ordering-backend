package googlebusiness

import (
	"context"
	"strings"

	"github.com/google/uuid"

	enttenant "github.com/bengobox/ordering-backend/internal/ent/tenant"
)

// TenantRef resolves a tenant slug or id to its id, for the service-key routes that carry the
// tenant in the path. ent.IsNotFound tells an unknown tenant apart.
func (s *Service) TenantRef(ctx context.Context, ref string) (uuid.UUID, error) {
	ref = strings.TrimSpace(ref)
	if id, err := uuid.Parse(ref); err == nil {
		if _, err := s.client.Tenant.Get(ctx, id); err != nil {
			return uuid.Nil, err
		}
		return id, nil
	}
	t, err := s.client.Tenant.Query().Where(enttenant.Slug(ref)).Only(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	return t.ID, nil
}
