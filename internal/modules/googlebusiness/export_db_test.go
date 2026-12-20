package googlebusiness

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// The handover carries each connection's tokens in plain text with the client they were issued
// to, the pasted review links, and names the connections it could not read instead of failing.
func TestExportForMarketFlow(t *testing.T) {
	t.Setenv("GOOGLE_TOKEN_ENCRYPTION_KEY", "")
	client := ssoTestClient(t)
	ctx := context.Background()
	const redirect = "https://orderingapi.example.com/api/v1/integrations/google/callback"
	svc := NewService(client, NewOAuthConfig("8045456297-env.apps.googleusercontent.com", "env-value", redirect), "", zap.NewNop(), NewKeyProvider(client))

	nook, other, pasted := uuid.New(), uuid.New(), uuid.New()
	for id, slug := range map[uuid.UUID]string{nook: "the-nook", other: "other", pasted: "pasted"} {
		client.Tenant.Create().SetID(id).SetName(slug).SetSlug(slug).ExecX(ctx)
	}
	raw, _ := json.Marshal(Token{AccessToken: "at", RefreshToken: "rt", Expiry: time.Now().Add(time.Hour).UTC(), Scope: "business.manage"})
	enc, err := svc.keys.Encrypt(ctx, string(raw))
	if err != nil {
		t.Fatal(err)
	}
	client.GoogleBusinessConnection.Create().SetTenantID(nook).SetAccountID("accounts/1").SetLocationID("locations/9").
		SetPlaceID("ChIJN1t_tDeuEmsRUsoyG83frY4").SetLocationName("The Nook").SetEncryptedTokens(enc).SetStatus("connected").ExecX(ctx)
	client.GoogleBusinessConnection.Create().SetTenantID(other).SetEncryptedTokens("not-a-token").SetStatus("connected").ExecX(ctx)
	client.ServiceConfig.Create().SetTenantID(pasted).SetConfigKey(ReviewURLConfigKey).SetConfigType("string").
		SetConfigValue("https://g.page/r/pasted/review").SetDescription(reviewURLPasted).ExecX(ctx)

	out, err := svc.Export(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if out.Client.ClientID != "8045456297-env.apps.googleusercontent.com" || out.Client.ClientSecret != "env-value" {
		t.Fatalf("client %+v", out.Client)
	}
	if len(out.Connections) != 1 {
		t.Fatalf("connections %+v", out.Connections)
	}
	c := out.Connections[0]
	if c.TenantSlug != "the-nook" || c.LocationID != "accounts/1/locations/9" || c.RefreshToken != "rt" || c.AccessToken != "at" {
		t.Fatalf("connection %+v", c)
	}
	if len(out.Skipped) != 1 || out.Skipped[0] != other.String() {
		t.Fatalf("skipped %v", out.Skipped)
	}
	if len(out.ReviewLinks) != 1 || out.ReviewLinks[0].TenantSlug != "pasted" {
		t.Fatalf("review links %+v", out.ReviewLinks)
	}
}
