package reviewlink

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/ent"
)

func testClient(t *testing.T) *ent.Client {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	url := os.Getenv("POSTGRES_URL")
	if url == "" {
		url = "postgres://postgres:postgres@localhost:5432/ordering?sslmode=disable"
	}
	admin, err := sql.Open("pgx", url)
	if err != nil || admin.Ping() != nil {
		t.Skip("local postgres unavailable")
	}
	schema := "reviewlink_it_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE"); _ = admin.Close() })
	db, err := sql.Open("pgx", url+"&search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Schema.Create(context.Background()); err != nil {
		t.Fatalf("schema: %v", err)
	}
	return client
}

// The order pages prefer ordering's own link over auth-api's (owner, 7 December 2026), and another
// tenant's link is never used.
func TestResolvePrefersTheTenantsOwnLink(t *testing.T) {
	client := testClient(t)
	ctx := context.Background()
	tid, other := uuid.New(), uuid.New()
	for id, slug := range map[uuid.UUID]string{tid: "urban-loft", other: "the-nook"} {
		if err := client.Tenant.Create().SetID(id).SetName(slug).SetSlug(slug).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	sso := NewSSO(client, nil, "https://sso.example", zap.NewNop())
	if got := Resolve(ctx, client, sso, tid); got != "" {
		t.Fatalf("no link anywhere: %q", got)
	}
	if err := client.ServiceConfig.Create().SetTenantID(other).SetConfigKey(ConfigKey).
		SetConfigValue("https://g.page/r/other").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if got := Resolve(ctx, client, sso, tid); got != "" {
		t.Fatalf("another tenant's link leaked: %q", got)
	}
	if err := client.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(ConfigKey).
		SetConfigValue(" https://g.page/r/own ").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if got := Resolve(ctx, client, sso, tid); got != "https://g.page/r/own" {
		t.Fatalf("the tenant's own link must win: %q", got)
	}
}
