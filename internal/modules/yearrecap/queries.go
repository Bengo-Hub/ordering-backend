package yearrecap

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/ordering-backend/internal/modules/ordering"
)

// Every query reads only orders that count as revenue (ordering.RevenueCondition), over the
// (tenant_id, created_at) index, or the crm_contact_id index for one customer. Nothing loads
// orders into memory.

// businessFigures are the counts and peaks the analytics summary does not give.
type businessFigures struct {
	Orders, MainOrders int
	Delivery, Pickup   int
	Customers          int
	Returning          int
	BestMonth          time.Month
	BestMonthRevenue   float64
	BusiestWeekday     time.Weekday
	WeekdayOrders      int
	BusiestHour        int
	HourOrders         int
}

// customerFigures are one CRM contact's own orders in the year.
type customerFigures struct {
	Orders        int
	Deliveries    int
	Spend         float64
	Currency      string
	First         time.Time
	FavouriteItem string
	FavouriteQty  float64
}

// Store runs the recap's SQL.
type Store struct{ db *sql.DB }

// NewStore wraps the service's database handle.
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

func (s *Store) business(ctx context.Context, tenantID uuid.UUID, from, to time.Time, tz, currency string) (businessFigures, error) {
	var f businessFigures
	rev := ordering.RevenueCondition("")
	err := s.db.QueryRowContext(ctx, `
SELECT count(*),
       count(*) FILTER (WHERE currency = $4),
       count(*) FILTER (WHERE fulfillment_type IN ('delivery','scheduled')),
       count(*) FILTER (WHERE fulfillment_type = 'pickup')
FROM orders
WHERE tenant_id = $1 AND created_at >= $2 AND created_at < $3 AND `+rev,
		tenantID, from, to, currency).Scan(&f.Orders, &f.MainOrders, &f.Delivery, &f.Pickup)
	if err != nil || f.Orders == 0 {
		return f, err
	}

	// Signed-in or CRM-linked buyers only: a guest order without either cannot be told apart.
	err = s.db.QueryRowContext(ctx, `
SELECT count(*), count(*) FILTER (WHERE n > 1)
FROM (SELECT coalesce(crm_contact_id, customer_id) AS who, count(*) AS n
      FROM orders
      WHERE tenant_id = $1 AND created_at >= $2 AND created_at < $3 AND `+rev+`
        AND coalesce(crm_contact_id, customer_id) IS NOT NULL
      GROUP BY 1) b`, tenantID, from, to).Scan(&f.Customers, &f.Returning)
	if err != nil {
		return f, err
	}

	// One pass for the three peaks: month by revenue in the main currency, weekday and hour by
	// orders, all in the tenant's timezone.
	rows, err := s.db.QueryContext(ctx, `
SELECT m, d, h, count(*), coalesce(sum(grand_total) FILTER (WHERE currency = $5), 0)
FROM (SELECT extract(month FROM created_at AT TIME ZONE $4)::int AS m,
             extract(dow FROM created_at AT TIME ZONE $4)::int AS d,
             extract(hour FROM created_at AT TIME ZONE $4)::int AS h,
             grand_total, currency
      FROM orders
      WHERE tenant_id = $1 AND created_at >= $2 AND created_at < $3 AND `+rev+`) x
GROUP BY GROUPING SETS ((m), (d), (h))`, tenantID, from, to, tz, currency)
	if err != nil {
		return f, err
	}
	defer rows.Close()
	for rows.Next() {
		var m, d, h sql.NullInt64
		var n int
		var revenue float64
		if err := rows.Scan(&m, &d, &h, &n, &revenue); err != nil {
			return f, err
		}
		switch {
		case m.Valid && revenue > f.BestMonthRevenue:
			f.BestMonth, f.BestMonthRevenue = time.Month(m.Int64), revenue
		case d.Valid && n > f.WeekdayOrders:
			f.BusiestWeekday, f.WeekdayOrders = time.Weekday(d.Int64), n
		case h.Valid && n > f.HourOrders:
			f.BusiestHour, f.HourOrders = int(h.Int64), n
		}
	}
	return f, rows.Err()
}

// revenue is the main currency's revenue over a span, for the growth card.
func (s *Store) revenue(ctx context.Context, tenantID uuid.UUID, from, to time.Time, currency string) (float64, error) {
	var v float64
	err := s.db.QueryRowContext(ctx, `
SELECT coalesce(sum(grand_total), 0) FROM orders
WHERE tenant_id = $1 AND created_at >= $2 AND created_at < $3 AND currency = $4 AND `+ordering.RevenueCondition(""),
		tenantID, from, to, currency).Scan(&v)
	return v, err
}

func (s *Store) customer(ctx context.Context, tenantID, contactID uuid.UUID, from, to time.Time) (customerFigures, error) {
	var c customerFigures
	rev := ordering.RevenueCondition("")
	rows, err := s.db.QueryContext(ctx, `
SELECT currency, count(*), coalesce(sum(grand_total), 0),
       count(*) FILTER (WHERE fulfillment_type IN ('delivery','scheduled')), min(created_at)
FROM orders
WHERE crm_contact_id = $2 AND tenant_id = $1 AND created_at >= $3 AND created_at < $4 AND `+rev+`
GROUP BY currency
ORDER BY 2 DESC`, tenantID, contactID, from, to)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var cur string
		var n, deliveries int
		var spend float64
		var first time.Time
		if err := rows.Scan(&cur, &n, &spend, &deliveries, &first); err != nil {
			return c, err
		}
		if c.Currency == "" { // the currency of most of their orders
			c.Currency, c.Spend = cur, spend
		}
		c.Orders += n
		c.Deliveries += deliveries
		if c.First.IsZero() || first.Before(c.First) {
			c.First = first
		}
	}
	if err := rows.Err(); err != nil || c.Orders == 0 {
		return c, err
	}

	err = s.db.QueryRowContext(ctx, `
SELECT max(oi.name_snapshot), sum(oi.quantity)
FROM order_items oi
JOIN orders o ON o.id = oi.order_id
WHERE o.crm_contact_id = $2 AND o.tenant_id = $1 AND o.created_at >= $3 AND o.created_at < $4
  AND `+ordering.RevenueCondition("o")+`
GROUP BY oi.inventory_sku
ORDER BY 2 DESC, 1
LIMIT 1`, tenantID, contactID, from, to).Scan(&c.FavouriteItem, &c.FavouriteQty)
	if err == sql.ErrNoRows {
		err = nil
	}
	return c, err
}
