package yearrecap

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/ordering-backend/internal/ent"
	entorder "github.com/bengobox/ordering-backend/internal/ent/order"
	"github.com/bengobox/ordering-backend/internal/modules/ordering"
)

type fakeSettings struct{ platform, tenant string }

func (f fakeSettings) Overrides(context.Context, uuid.UUID) (string, string, error) {
	return f.platform, f.tenant, nil
}

// openDB gives the test its own schema on the local Postgres; skipped when none is reachable.
func openDB(t *testing.T) (*ent.Client, *sql.DB) {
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
	schema := "recap_it_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE"); _ = admin.Close() })
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	db, err := sql.Open("pgx", url+sep+"search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Schema.Create(context.Background()); err != nil {
		t.Fatalf("schema: %v", err)
	}
	return client, db
}

func cardsByKey(r *recap.Recap) map[string]recap.Card {
	out := map[string]recap.Card{}
	for _, c := range r.Cards {
		out[c.Key] = c
	}
	return out
}

// A 2025 year seen on 1 February 2026 (final): revenue orders only, peaks in Nairobi time,
// one customer's own orders and nobody else's, and the minimum-orders rule.
func TestYearRecap(t *testing.T) {
	client, db := openDB(t)
	ctx := context.Background()
	nairobi, _ := time.LoadLocation("Africa/Nairobi")
	at := func(y int, m time.Month, d, h, min int) time.Time { return time.Date(y, m, d, h, min, 0, 0, nairobi) }

	tenantA, tenantB := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{tenantA, tenantB} {
		client.Tenant.Create().SetID(id).SetName("T " + id.String()[:6]).SetSlug("t-" + id.String()[:8]).ExecX(ctx)
	}
	outletA := client.Outlet.Create().SetTenantID(tenantA).SetName("Main").SetSlug("main").SaveX(ctx)
	outletB := client.Outlet.Create().SetTenantID(tenantB).SetName("Main").SetSlug("main-b").SaveX(ctx)
	x, y := uuid.New(), uuid.New()

	n := 0
	order := func(tenant uuid.UUID, outlet uuid.UUID, contact *uuid.UUID, when time.Time, total float64, ft entorder.FulfillmentType, status entorder.Status, paid entorder.PaymentStatus, zone string) uuid.UUID {
		n++
		c := client.Order.Create().SetTenantID(tenant).SetOutletID(outlet).SetOrderNumber("ORD-" + string(rune('A'+n))).
			SetSubtotal(total).SetGrandTotal(total).SetCurrency("KES").SetCreatedAt(when).
			SetFulfillmentType(ft).SetStatus(status).SetPaymentStatus(paid)
		if contact != nil {
			c.SetCrmContactID(*contact)
		}
		if zone != "" {
			c.SetMetadata(map[string]interface{}{"delivery_quote": map[string]interface{}{"zone_name": zone, "method": "zone"}})
		}
		return c.SaveX(ctx).ID
	}
	item := func(orderID uuid.UUID, sku, name string, qty int, total float64) {
		client.OrderItem.Create().SetOrderID(orderID).SetInventorySku(sku).SetNameSnapshot(name).
			SetQuantity(qty).SetUnitPrice(total / float64(qty)).SetTotalPrice(total).ExecX(ctx)
	}
	done, paid := entorder.StatusCompleted, entorder.PaymentStatusPaid
	del, pick := entorder.FulfillmentTypeDelivery, entorder.FulfillmentTypePickup

	o1 := order(tenantA, outletA.ID, &x, at(2025, 3, 5, 10, 30), 1000, del, done, paid, "Kilimani") // Wednesday
	item(o1, "CHP", "Chapati", 3, 300)
	o2 := order(tenantA, outletA.ID, &x, at(2025, 3, 12, 18, 15), 500, pick, done, paid, "") // Wednesday
	item(o2, "CHA", "Chai", 1, 100)
	o3 := order(tenantA, outletA.ID, &x, at(2025, 7, 4, 18, 40), 1500, del, done, paid, "Kilimani") // Friday
	item(o3, "CHP", "Chapati", 2, 200)
	order(tenantA, outletA.ID, &y, at(2025, 3, 20, 12, 0), 2000, del, done, paid, "Westlands")                       // Thursday
	order(tenantA, outletA.ID, &x, at(2025, 4, 1, 9, 0), 5000, del, entorder.StatusCancelled, paid, "Kilimani")      // not revenue
	order(tenantA, outletA.ID, &x, at(2025, 4, 2, 9, 0), 7000, del, done, entorder.PaymentStatusPending, "Kilimani") // not paid
	order(tenantA, outletA.ID, nil, at(2024, 3, 10, 12, 0), 1000, pick, done, paid, "")                              // last year
	order(tenantB, outletB.ID, &x, at(2025, 5, 5, 12, 0), 9999, del, done, paid, "Elsewhere")                        // another tenant

	svc := NewService(NewStore(db), ordering.NewEntRepository(client).WithDB(db), nil, nil, nil)
	svc.now = func() time.Time { return at(2026, 2, 1, 9, 0) }

	t.Run("business", func(t *testing.T) {
		r, err := svc.Business(ctx, tenantA, 2025)
		if err != nil || r == nil {
			t.Fatalf("business: %v %v", r, err)
		}
		if !r.Final || r.Scope != recap.ScopeBusiness {
			t.Fatalf("want a final business recap, got %+v", r)
		}
		c := cardsByKey(r)
		checks := []struct {
			key, label string
			value      float64
		}{
			{"revenue", "", 5000}, {"orders", "", 4}, {"avg_ticket", "", 1250},
			{"best_month", "March", 3500}, {"busiest_weekday", "Wednesday", 2}, {"busiest_hour", "18:00 and 19:00", 2},
			{"online_deliveries", "", 3}, {"online_pickups", "", 1}, {"online_top_area", "Kilimani", 2},
			{"returning_customers", "", 1}, {"growth_revenue", "", 5000}, {"top_items", "Chapati", 500},
		}
		for _, ch := range checks {
			got, ok := c[ch.key]
			if !ok || got.Value != ch.value || got.Label != ch.label {
				t.Errorf("%s: got %+v, want value %v label %q", ch.key, got, ch.value, ch.label)
			}
		}
		if g := c["growth_revenue"]; g.ChangePct == nil || *g.ChangePct != 400 {
			t.Errorf("growth: %+v", g)
		}
		if r.Cards[0].Display != "KES 5,000" || r.Cards[0].Title == "" || r.Cards[0].Caption == "" {
			t.Errorf("first card not worded: %+v", r.Cards[0])
		}
	})

	t.Run("customer", func(t *testing.T) {
		r, err := svc.Customer(ctx, tenantA, x, 2025)
		if err != nil || r == nil {
			t.Fatalf("customer: %v %v", r, err)
		}
		c := cardsByKey(r)
		if c["online_my_orders"].Value != 3 || c["spend"].Value != 3000 || c["spend"].Unit != "KES" ||
			c["online_my_deliveries"].Value != 2 || c["favourite_item"].Label != "Chapati" || c["favourite_item"].Value != 5 ||
			c["online_first_order"].Label != "5 March" {
			t.Fatalf("customer cards: %+v", r.Cards)
		}
		if r.SubjectID != x.String() || r.Scope != recap.ScopeCustomer {
			t.Fatalf("subject: %+v", r)
		}
	})

	t.Run("minimum orders and other tenants", func(t *testing.T) {
		if r, err := svc.Customer(ctx, tenantA, y, 2025); err != nil || r != nil {
			t.Fatalf("one order is under the default minimum of 3: %v %v", r, err)
		}
		if r, err := svc.Customer(ctx, tenantB, x, 2025); err != nil || r != nil {
			t.Fatalf("tenant B has one order of this contact: %v %v", r, err)
		}
		low := NewService(NewStore(db), ordering.NewEntRepository(client).WithDB(db), fakeSettings{tenant: `{"min_customer_visits":1}`}, nil, nil)
		low.now = svc.now
		if r, err := low.Customer(ctx, tenantA, y, 2025); err != nil || r == nil || cardsByKey(r)["spend"].Value != 2000 {
			t.Fatalf("tenant override of the minimum: %v %v", r, err)
		}
	})

	t.Run("closed and empty years", func(t *testing.T) {
		if r, err := svc.Business(ctx, tenantA, 2026); err != nil || r != nil {
			t.Fatalf("2026 opens on 1 December 2026: %v %v", r, err)
		}
		r, err := svc.Business(ctx, tenantA, 2023)
		if err != nil || r == nil || len(r.Cards) != 0 || len(r.Missing) != 1 || r.Missing[0].Reason != "no_activity" {
			t.Fatalf("empty year: %+v %v", r, err)
		}
		off := NewService(NewStore(db), ordering.NewEntRepository(client).WithDB(db), fakeSettings{platform: `{"enabled":false}`}, nil, nil)
		off.now = svc.now
		if r, err := off.Business(ctx, tenantA, 2025); err != nil || r != nil {
			t.Fatalf("switched off on the platform: %v %v", r, err)
		}
	})
}

func TestMainCurrencyAndTopArea(t *testing.T) {
	if got := mainCurrency(map[string]float64{"KES": 10, "USD": 30, "": 99}); got != "USD" {
		t.Fatalf("main currency: %q", got)
	}
	if got := mainCurrency(nil); got != "" {
		t.Fatalf("no revenue: %q", got)
	}
	areas := []ordering.DeliveryAreaSummary{{Area: ordering.AreaNotRecorded, Orders: 9}, {Area: ordering.AreaDistanceRate, Orders: 5}, {Area: "Kilimani", Method: "zone", Orders: 2}}
	if a := topArea(areas); a == nil || a.Area != "Kilimani" {
		t.Fatalf("top area: %+v", a)
	}
	if a := topArea(areas[:2]); a != nil {
		t.Fatalf("placeholders only: %+v", a)
	}
}
