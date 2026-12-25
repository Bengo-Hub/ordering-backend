// Package yearrecap is ordering's Year in Review: the business's online year, and one
// customer's own online orders for MarketFlow, in the shared httpware/recap shape.
//
// The numbers come from this service's own orders only, through SQL aggregates (the analytics
// summary's queries for totals, top items and delivery areas, plus queries.go for the rest).
// They are computed when asked and kept in Redis, a running year for the refresh cooldown and
// a finished year for a day, so no snapshot table is needed. A customer recap is not cached:
// MarketFlow asks once per contact and stores what it composes.
package yearrecap

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/ordering-backend/internal/modules/ordering"
)

// Source names ordering's cards in a combined recap.
const Source = "ordering"

// finalCacheTTL keeps a finished year's recap. It only changes when an old order is refunded,
// and the owner can refresh it after the cooldown.
const finalCacheTTL = 24 * time.Hour

// countUnit is the unit of order counts on a card.
const countUnit = "orders"

// SummarySource is the order analytics summary (OrderService.GetAnalyticsSummary). Its range
// end is inclusive.
type SummarySource interface {
	GetAnalyticsSummary(ctx context.Context, tenantID uuid.UUID, dateFrom, dateTo time.Time) (*ordering.AnalyticsSummary, error)
}

// Service computes the recaps.
type Service struct {
	store    *Store
	summary  SummarySource
	settings recap.OverrideStore
	cache    *sharedcache.Aside
	log      *zap.Logger
	now      func() time.Time
}

// NewService builds the service. A nil cache computes every time.
func NewService(store *Store, summary SummarySource, settings recap.OverrideStore, cache *sharedcache.Aside, log *zap.Logger) *Service {
	if log == nil {
		log = zap.NewNop()
	}
	return &Service{store: store, summary: summary, settings: settings, cache: cache, log: log.Named("yearrecap"), now: time.Now}
}

func businessKey(tenantID uuid.UUID, year int) string {
	return sharedcache.Key("ordering", "recap", "business", tenantID.String(), strconv.Itoa(year))
}

// Business returns the tenant's online year, or nil when that year is not open (before its
// provisional day, or recaps switched off).
func (s *Service) Business(ctx context.Context, tenantID uuid.UUID, year int) (*recap.Recap, error) {
	st := s.Settings(ctx, tenantID)
	now := s.now()
	if !st.Open(year, now) {
		return nil, nil
	}
	w := st.Window(year, now)
	r, err := sharedcache.GetOrSetTTL(ctx, s.cache, businessKey(tenantID, year), func(ctx context.Context) (recap.Recap, time.Duration, error) {
		r, err := s.computeBusiness(ctx, tenantID, w, st, now)
		ttl := st.RefreshCooldown()
		if w.Final {
			ttl = finalCacheTTL
		}
		return r, ttl, err
	})
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Launcher returns the recap the dashboard banner promotes now, or nil outside the season.
func (s *Service) Launcher(ctx context.Context, tenantID uuid.UUID) (*recap.Recap, error) {
	year, ok := s.Settings(ctx, tenantID).LauncherYear(s.now())
	if !ok {
		return nil, nil
	}
	return s.Business(ctx, tenantID, year)
}

// ErrRefreshTooSoon is returned inside the refresh cooldown, with the wait in RefreshWait.
var ErrRefreshTooSoon = errors.New("yearrecap: refreshed too recently")

// Refresh drops the cached recap so the next read computes it again. Inside the cooldown it
// returns ErrRefreshTooSoon and how long to wait, so the button can never hammer the database.
func (s *Service) Refresh(ctx context.Context, tenantID uuid.UUID, year int) (time.Duration, error) {
	st := s.Settings(ctx, tenantID)
	key := businessKey(tenantID, year)
	if rdb := s.cache.Client(); rdb != nil {
		if raw, err := rdb.Get(ctx, key).Bytes(); err == nil {
			var cached recap.Recap
			if json.Unmarshal(raw, &cached) == nil {
				if ok, wait := recap.RefreshAllowed(cached.ComputedAt, st, s.now()); !ok {
					return wait, ErrRefreshTooSoon
				}
			}
		}
	}
	s.cache.Invalidate(ctx, key)
	return 0, nil
}

// Customer returns one CRM contact's online year, or nil when the year is not open or the
// contact is under the minimum number of orders. It names nobody else.
func (s *Service) Customer(ctx context.Context, tenantID, contactID uuid.UUID, year int) (*recap.Recap, error) {
	st := s.Settings(ctx, tenantID)
	now := s.now()
	if !st.Open(year, now) {
		return nil, nil
	}
	w := st.Window(year, now)
	c, err := s.store.customer(ctx, tenantID, contactID, w.From, w.CoveredTo)
	if err != nil {
		return nil, err
	}
	b := recap.NewBuilder(recap.ScopeCustomer, contactID.String(), Source, w, st).
		Require(float64(c.Orders), float64(st.MinCustomerVisits)).
		Stat("online_my_orders", float64(c.Orders), countUnit).
		Stat("spend", c.Spend, c.Currency).
		Stat("online_my_deliveries", float64(c.Deliveries), countUnit).
		Peak("favourite_item", c.FavouriteItem, c.FavouriteQty, "times")
	if !c.First.IsZero() {
		b.Milestone("online_first_order", recap.DateLabel(c.First.In(st.Location()), st.Locale), 0, "")
	}
	r, err := b.Build(now)
	if errors.Is(err, recap.ErrBelowThreshold) || errors.Is(err, recap.ErrNoActivity) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *Service) computeBusiness(ctx context.Context, tenantID uuid.UUID, w recap.Window, st recap.Settings, now time.Time) (recap.Recap, error) {
	sum, err := s.summary.GetAnalyticsSummary(ctx, tenantID, w.From, w.CoveredTo.Add(-time.Microsecond))
	if err != nil {
		return recap.Recap{}, err
	}
	cur := mainCurrency(sum.RevenueByCurrency)
	f, err := s.store.business(ctx, tenantID, w.From, w.CoveredTo, st.Timezone, cur)
	if err != nil {
		return recap.Recap{}, err
	}
	lastFrom, lastTo := st.SameSpanLastYear(w)
	before, err := s.store.revenue(ctx, tenantID, lastFrom, lastTo, cur)
	if err != nil {
		return recap.Recap{}, err
	}

	revenue := sum.RevenueByCurrency[cur]
	b := recap.NewBuilder(recap.ScopeBusiness, "", Source, w, st).
		Stat("revenue", revenue, cur).
		Stat("orders", float64(f.Orders), countUnit)
	if f.MainOrders > 0 {
		b.Stat("avg_ticket", revenue/float64(f.MainOrders), cur)
	}
	b.Peak("best_month", recap.MonthLabel(f.BestMonth, st.Locale), f.BestMonthRevenue, cur)
	if f.WeekdayOrders > 0 {
		b.Peak("busiest_weekday", recap.WeekdayLabel(f.BusiestWeekday, st.Locale), float64(f.WeekdayOrders), countUnit)
	}
	if f.HourOrders > 0 {
		b.Peak("busiest_hour", recap.HourLabel(f.BusiestHour, st.Locale), float64(f.HourOrders), countUnit)
	}
	items := make([]recap.Item, 0, len(sum.TopSellingItems))
	for _, it := range sum.TopSellingItems {
		items = append(items, recap.Item{Label: it.NameSnapshot, Value: it.Revenue})
	}
	b.Top("top_items", cur, items).
		Stat("online_deliveries", float64(f.Delivery), countUnit).
		Stat("online_pickups", float64(f.Pickup), countUnit)
	if area := topArea(sum.DeliveryByArea); area != nil {
		b.Peak("online_top_area", area.Area, float64(area.Orders), countUnit)
	}
	b.Stat("returning_customers", float64(f.Returning), "customers").
		Growth("growth_revenue", revenue, before, cur)

	r, err := b.Build(now)
	if errors.Is(err, recap.ErrNoActivity) {
		return empty(w, st, now), nil
	}
	return r, err
}

// empty is a year with nothing to show, so the viewer can say so.
func empty(w recap.Window, st recap.Settings, now time.Time) recap.Recap {
	return recap.Recap{
		Contract: recap.ContractVersion, Scope: recap.ScopeBusiness, Year: w.Year, Label: st.Label,
		Locale: st.Locale, Timezone: st.Timezone, PeriodFrom: w.From, PeriodTo: w.To, CoveredTo: w.CoveredTo,
		Final: w.Final, ComputedAt: now.UTC(), Version: 1, Sources: []string{Source},
		Missing: []recap.MissingSource{{Source: Source, Reason: "no_activity"}}, Cards: []recap.Card{},
	}
}

// mainCurrency is the currency with the most revenue, so money cards never add two currencies
// together. With no revenue it is empty, and the builder then drops every money card.
func mainCurrency(byCurrency map[string]float64) string {
	codes := make([]string, 0, len(byCurrency))
	for c := range byCurrency {
		codes = append(codes, c)
	}
	sort.Strings(codes) // a tie goes to the same currency every time
	best, bestV := "", 0.0
	for _, c := range codes {
		if v := byCurrency[c]; c != "" && v > bestV {
			best, bestV = c, v
		}
	}
	return best
}

// topArea is the delivery area with the most orders, skipping the summary's placeholder rows
// for orders priced by distance or with no stored quote.
func topArea(areas []ordering.DeliveryAreaSummary) *ordering.DeliveryAreaSummary {
	for i := range areas { // already ordered by orders, most first
		a := &areas[i]
		if a.Area != "" && a.Area != ordering.AreaDistanceRate && a.Area != ordering.AreaNotRecorded && a.Orders > 0 {
			return a
		}
	}
	return nil
}
