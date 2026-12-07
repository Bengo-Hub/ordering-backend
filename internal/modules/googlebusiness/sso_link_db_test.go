package googlebusiness

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/ent"
)

func ssoTestClient(t *testing.T) *ent.Client {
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
	schema := "ssolink_it_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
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

// A connected location's link reaches SSO with the service key, a 5xx is tried again, a 4xx is
// not, and the order pages prefer ordering's own link over SSO's (owner, 7 December 2026).
func TestSSOLinkPush(t *testing.T) {
	client := ssoTestClient(t)
	ctx := context.Background()
	tid := uuid.New()
	if err := client.Tenant.Create().SetID(tid).SetName("Urban Loft").SetSlug("urban-loft").Exec(ctx); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	status := []int{http.StatusServiceUnavailable, http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Method != http.MethodPut || r.URL.Path != "/api/v1/s2s/urban-loft/google-review" ||
			r.Header.Get("X-API-Key") != "svc-key" || body["url"] != "https://search.google.com/local/writereview?placeid=x" {
			t.Errorf("unexpected request %s %s %v", r.Method, r.URL.Path, body)
		}
		w.WriteHeader(status[min(int(n)-1, len(status)-1)])
	}))
	defer srv.Close()

	l := NewSSOLink(client, nil, srv.URL, "svc-key", zap.NewNop())
	l.Push(ctx, tid, "https://search.google.com/local/writereview?placeid=x")
	if calls.Load() != 2 {
		t.Fatalf("a 503 then 200 should take 2 calls, took %d", calls.Load())
	}

	calls.Store(0)
	status = []int{http.StatusBadRequest}
	l.Push(ctx, tid, "https://search.google.com/local/writereview?placeid=x")
	if calls.Load() != 1 {
		t.Fatalf("a 400 must not be retried, took %d calls", calls.Load())
	}

	// No link of its own and no cache: nothing. With its own link, ordering's wins.
	if got := ResolveReviewURL(ctx, client, l, tid); got != "" {
		t.Fatalf("no link anywhere: %q", got)
	}
	if err := saveReviewURL(ctx, client, tid, "https://g.page/r/own", reviewURLPasted); err != nil {
		t.Fatal(err)
	}
	if got := ResolveReviewURL(ctx, client, l, tid); got != "https://g.page/r/own" {
		t.Fatalf("ordering's own link must win: %q", got)
	}
}
