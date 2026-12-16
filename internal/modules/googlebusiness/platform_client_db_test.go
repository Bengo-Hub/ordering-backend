package googlebusiness

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/ent/serviceconfig"
)

// The client a platform owner saves is used at once, its secret is stored encrypted, and the
// environment's client is used only while nothing is saved.
func TestPlatformClientSavedOverEnvironment(t *testing.T) {
	t.Setenv("GOOGLE_TOKEN_ENCRYPTION_KEY", "")
	client := ssoTestClient(t)
	ctx := context.Background()
	const id, redirect = "8045456297-test.apps.googleusercontent.com", "https://orderingapi.example.com/api/v1/integrations/google/callback"
	env := NewOAuthConfig("env.apps.googleusercontent.com", "env-value", redirect)
	svc := NewService(client, env, "", zap.NewNop(), nil)

	if got := svc.PlatformClient(); got.Source != "environment" || !got.Configured {
		t.Fatalf("before saving: %+v", got)
	}
	if err := svc.SavePlatformClient(ctx, id, "", redirect); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("a new client without a secret must be refused, got %v", err)
	}
	if err := svc.SavePlatformClient(ctx, id, "first-value", redirect); !errors.Is(err, ErrNoEncryptionKey) {
		t.Fatalf("the development key must not protect a secret, got %v", err)
	}

	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	client.ServiceConfig.Create().SetConfigKey(EncryptionKeyConfigKey).SetConfigType("string").SetIsSecret(true).
		SetConfigValue(base64.StdEncoding.EncodeToString(key)).SaveX(ctx)
	svc.keys.Invalidate()
	if err := svc.SavePlatformClient(ctx, id, "first-value", redirect); err != nil {
		t.Fatal(err)
	}
	if c := svc.oauthClient(); c.ClientID != id || c.ClientSecret != "first-value" {
		t.Fatal("the saved client is not in use")
	}
	if got := svc.PlatformClient(); got.Source != "saved" || got.Project != "8045456297" || !got.HasSecret {
		t.Fatalf("after saving: %+v", got)
	}
	row := client.ServiceConfig.Query().Where(serviceconfig.ConfigKey(ClientSecretConfigKey), serviceconfig.TenantIDIsNil()).OnlyX(ctx)
	if strings.Contains(row.ConfigValue, "first-value") || !row.IsSecret {
		t.Fatal("the secret is stored in plain text")
	}

	// An empty secret keeps the saved one for the same client, and is refused for another client.
	if err := svc.SavePlatformClient(ctx, id, "", redirect+"?v=2"); err != nil {
		t.Fatal(err)
	}
	if c := svc.oauthClient(); c.ClientSecret != "first-value" || c.RedirectURL != redirect+"?v=2" {
		t.Fatal("the saved secret was lost")
	}
	if err := svc.SavePlatformClient(ctx, "other.apps.googleusercontent.com", "", redirect); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("another client needs its own secret, got %v", err)
	}
	if n := client.ServiceConfig.Query().Where(serviceconfig.ConfigKey(ClientIDConfigKey)).CountX(ctx); n != 1 {
		t.Fatalf("client rows: %d", n)
	}
}
