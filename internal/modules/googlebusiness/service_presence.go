package googlebusiness

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The Business Profile for MarketFlow's presence work (Phase 7, 8 December 2026). Ordering keeps
// the token; these methods run Google calls for the tenant's chosen location.

// ErrInvalidInput is a request MarketFlow can fix; the message says what.
var ErrInvalidInput = errors.New("invalid input")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidInput, fmt.Sprintf(format, a...))
}

// locationClient returns a client and the chosen location, or the connection errors.
func (s *Service) locationClient(ctx context.Context, tenantID uuid.UUID) (*Client, string, error) {
	if !s.IsConfigured() {
		return nil, "", ErrNotConfigured
	}
	conn, token, err := s.validToken(ctx, tenantID, nil)
	if err != nil {
		return nil, "", err
	}
	if conn.LocationID == "" {
		return nil, "", ErrNoLocation
	}
	return NewClient(token.AccessToken), conn.LocationID, nil
}

// LocationDetails reads the chosen location.
func (s *Service) LocationDetails(ctx context.Context, tenantID uuid.UUID) (LocationDetails, error) {
	c, loc, err := s.locationClient(ctx, tenantID)
	if err != nil {
		return LocationDetails{}, err
	}
	return c.GetLocationDetails(ctx, loc)
}

// LocationUpdate is the whitelist MarketFlow may change; a nil field is left alone.
type LocationUpdate struct {
	Description  *string      `json:"description"`
	RegularHours []TimePeriod `json:"regular_hours"`
	PrimaryPhone *string      `json:"primary_phone"`
	WebsiteURI   *string      `json:"website_uri"`
	// SpecialHours sets these dates; other dates stay. Services are added by name; the
	// profile's own stay (location_extras.go).
	SpecialHours []SpecialDay   `json:"special_hours"`
	Services     []ServiceInput `json:"services"`
}

var weekDays = map[string]bool{"MONDAY": true, "TUESDAY": true, "WEDNESDAY": true, "THURSDAY": true, "FRIDAY": true, "SATURDAY": true, "SUNDAY": true}

// UpdateLocation applies the whitelisted fields and returns the updated location. Google needs
// the whole phoneNumbers object, so the other numbers already on the profile are kept.
func (s *Service) UpdateLocation(ctx context.Context, tenantID uuid.UUID, in LocationUpdate) (LocationDetails, error) {
	body := map[string]any{}
	var mask []string
	if in.Description != nil {
		d := strings.TrimSpace(*in.Description)
		if len([]rune(d)) > 750 {
			return LocationDetails{}, invalid("description is at most 750 characters")
		}
		body["profile"] = map[string]any{"description": d}
		mask = append(mask, "profile.description")
	}
	if in.RegularHours != nil {
		for _, p := range in.RegularHours {
			if !weekDays[p.OpenDay] || !weekDays[p.CloseDay] || p.OpenTime.Hours > 24 || p.CloseTime.Hours > 24 {
				return LocationDetails{}, invalid("regular_hours needs MONDAY to SUNDAY days and times of day")
			}
		}
		body["regularHours"] = map[string]any{"periods": in.RegularHours}
		mask = append(mask, "regularHours")
	}
	if in.WebsiteURI != nil {
		u, err := url.Parse(strings.TrimSpace(*in.WebsiteURI))
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return LocationDetails{}, invalid("website_uri must be an https link")
		}
		body["websiteUri"] = u.String()
		mask = append(mask, "websiteUri")
	}
	days, err := toSpecialPeriods(in.SpecialHours)
	if err != nil {
		return LocationDetails{}, err
	}
	if err := checkServices(in.Services); err != nil {
		return LocationDetails{}, err
	}
	if in.PrimaryPhone != nil && strings.TrimSpace(*in.PrimaryPhone) == "" {
		return LocationDetails{}, invalid("primary_phone is empty")
	}
	merge := in.PrimaryPhone != nil || len(days) > 0 || len(in.Services) > 0
	if len(mask) == 0 && !merge {
		return LocationDetails{}, invalid("nothing to update")
	}
	c, loc, err := s.locationClient(ctx, tenantID)
	if err != nil {
		return LocationDetails{}, err
	}
	// Google replaces these fields whole, so what the profile already has is sent back with them.
	var current LocationDetails
	if merge {
		if current, err = c.GetLocationDetails(ctx, loc); err != nil {
			return LocationDetails{}, err
		}
	}
	if len(days) > 0 {
		if in.RegularHours == nil && (current.RegularHours == nil || len(current.RegularHours.Periods) == 0) {
			return LocationDetails{}, invalid("Google needs regular hours before special hours")
		}
		body["specialHours"] = map[string]any{"specialHourPeriods": mergeSpecial(current, days, time.Now())}
		mask = append(mask, "specialHours")
	}
	if len(in.Services) > 0 {
		items, err := mergeServices(current, in.Services)
		if err != nil {
			return LocationDetails{}, err
		}
		body["serviceItems"] = items
		mask = append(mask, "serviceItems")
	}
	if in.PrimaryPhone != nil {
		phone := strings.TrimSpace(*in.PrimaryPhone)
		numbers := map[string]any{"primaryPhone": phone}
		if current.PhoneNumbers != nil && len(current.PhoneNumbers.AdditionalPhones) > 0 {
			numbers["additionalPhones"] = current.PhoneNumbers.AdditionalPhones
		}
		body["phoneNumbers"] = numbers
		mask = append(mask, "phoneNumbers")
	}
	return c.PatchLocationDetails(ctx, loc, body, mask)
}

// PostInput is a post as MarketFlow sends it.
type PostInput struct {
	TopicType string `json:"topic_type"` // STANDARD, OFFER, EVENT
	Summary   string `json:"summary"`
	MediaURL  string `json:"media_url"`
	CTA       *struct {
		ActionType string `json:"action_type"` // BOOK, ORDER, SHOP, LEARN_MORE, SIGN_UP, CALL
		URL        string `json:"url"`
	} `json:"cta"`
	Offer *struct {
		Coupon    string `json:"coupon"`
		RedeemURL string `json:"redeem_url"`
		Terms     string `json:"terms"`
	} `json:"offer"`
	Event *struct {
		Title string `json:"title"`
		Start string `json:"start"` // YYYY-MM-DD or RFC 3339 (the time of day is then kept)
		End   string `json:"end"`
	} `json:"event"`
}

var ctaTypes = map[string]bool{"BOOK": true, "ORDER": true, "SHOP": true, "LEARN_MORE": true, "SIGN_UP": true, "CALL": true}

func gDayTime(v string) (GDate, *TimeOfDay, error) {
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return GDate{t.Year(), int(t.Month()), t.Day()}, nil, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return GDate{}, nil, err
	}
	return GDate{t.Year(), int(t.Month()), t.Day()}, &TimeOfDay{Hours: t.Hour(), Minutes: t.Minute()}, nil
}

// toLocalPost checks a post and builds Google's form.
func toLocalPost(in PostInput) (LocalPost, error) {
	p := LocalPost{TopicType: strings.ToUpper(strings.TrimSpace(in.TopicType)), Summary: strings.TrimSpace(in.Summary)}
	switch p.TopicType {
	case "STANDARD", "OFFER", "EVENT":
	default:
		return p, invalid("topic_type must be STANDARD, OFFER or EVENT")
	}
	if len([]rune(p.Summary)) > 1500 {
		return p, invalid("summary is at most 1500 characters")
	}
	if p.TopicType == "STANDARD" && p.Summary == "" {
		return p, invalid("a STANDARD post needs a summary")
	}
	if in.MediaURL != "" {
		if u, err := url.Parse(in.MediaURL); err != nil || u.Scheme != "https" {
			return p, invalid("media_url must be a public https link")
		}
		p.Media = []PostMedia{{MediaFormat: "PHOTO", SourceURL: in.MediaURL}}
	}
	if in.CTA != nil && p.TopicType != "OFFER" { // Google ignores the button on offers
		at := strings.ToUpper(in.CTA.ActionType)
		if !ctaTypes[at] {
			return p, invalid("cta.action_type is not one Google accepts")
		}
		p.CallToAction = &CallToAction{ActionType: at}
		if at != "CALL" {
			if u, err := url.Parse(in.CTA.URL); err != nil || u.Scheme != "https" {
				return p, invalid("cta.url must be an https link")
			}
			p.CallToAction.URL = in.CTA.URL
		}
	}
	if p.TopicType == "EVENT" || p.TopicType == "OFFER" {
		if in.Event == nil || strings.TrimSpace(in.Event.Title) == "" {
			return p, invalid("an %s post needs event.title, start and end", strings.ToLower(p.TopicType))
		}
		ev := &LocalPostEvent{Title: strings.TrimSpace(in.Event.Title)}
		var err error
		if ev.Schedule.StartDate, ev.Schedule.StartTime, err = gDayTime(in.Event.Start); err != nil {
			return p, invalid("event.start must be a date or an RFC 3339 time")
		}
		if ev.Schedule.EndDate, ev.Schedule.EndTime, err = gDayTime(in.Event.End); err != nil {
			return p, invalid("event.end must be a date or an RFC 3339 time")
		}
		// Google wants all four values: a date alone runs from midnight to the last minute.
		if ev.Schedule.StartTime == nil {
			ev.Schedule.StartTime = &TimeOfDay{}
		}
		if ev.Schedule.EndTime == nil {
			ev.Schedule.EndTime = &TimeOfDay{Hours: 23, Minutes: 59}
		}
		p.Event = ev
	}
	if p.TopicType == "OFFER" && in.Offer != nil {
		p.Offer = &LocalPostOffer{CouponCode: in.Offer.Coupon, RedeemOnlineURL: in.Offer.RedeemURL, TermsConditions: in.Offer.Terms}
	}
	return p, nil
}

// CreatePost publishes a post on the chosen location.
func (s *Service) CreatePost(ctx context.Context, tenantID uuid.UUID, in PostInput) (LocalPost, error) {
	p, err := toLocalPost(in)
	if err != nil {
		return LocalPost{}, err
	}
	c, loc, err := s.locationClient(ctx, tenantID)
	if err != nil {
		return LocalPost{}, err
	}
	return c.CreatePost(ctx, loc, p)
}

// ListPosts lists the chosen location's posts.
func (s *Service) ListPosts(ctx context.Context, tenantID uuid.UUID, pageToken string) (PostPage, error) {
	c, loc, err := s.locationClient(ctx, tenantID)
	if err != nil {
		return PostPage{}, err
	}
	return c.ListPosts(ctx, loc, pageToken)
}

// DeletePost removes one of the chosen location's posts by its id (the last part of its name).
func (s *Service) DeletePost(ctx context.Context, tenantID uuid.UUID, postID string) error {
	if postID == "" || strings.Contains(postID, "/") {
		return invalid("post id is invalid")
	}
	c, loc, err := s.locationClient(ctx, tenantID)
	if err != nil {
		return err
	}
	return c.DeletePost(ctx, loc+"/localPosts/"+postID)
}

var photoCategories = map[string]bool{"COVER": true, "PROFILE": true, "EXTERIOR": true, "INTERIOR": true, "PRODUCT": true,
	"AT_WORK": true, "FOOD_AND_DRINK": true, "MENU": true, "COMMON_AREA": true, "ROOMS": true, "TEAMS": true, "ADDITIONAL": true}

// AddPhoto adds a photo from a public https link.
func (s *Service) AddPhoto(ctx context.Context, tenantID uuid.UUID, sourceURL, category, description string) (MediaItem, error) {
	if u, err := url.Parse(sourceURL); err != nil || u.Scheme != "https" || u.Host == "" {
		return MediaItem{}, invalid("source_url must be a public https link")
	}
	category = strings.ToUpper(strings.TrimSpace(category))
	if category == "" {
		category = "ADDITIONAL"
	}
	if !photoCategories[category] {
		return MediaItem{}, invalid("category is not one Google accepts")
	}
	c, loc, err := s.locationClient(ctx, tenantID)
	if err != nil {
		return MediaItem{}, err
	}
	return c.CreatePhoto(ctx, loc, sourceURL, category, description)
}

// ListPhotos lists the chosen location's photos and videos.
func (s *Service) ListPhotos(ctx context.Context, tenantID uuid.UUID, pageToken string) (MediaPage, error) {
	c, loc, err := s.locationClient(ctx, tenantID)
	if err != nil {
		return MediaPage{}, err
	}
	return c.ListPhotos(ctx, loc, pageToken)
}

// DefaultDailyMetrics are read when MarketFlow names none.
var DefaultDailyMetrics = []string{
	"BUSINESS_IMPRESSIONS_DESKTOP_MAPS", "BUSINESS_IMPRESSIONS_DESKTOP_SEARCH",
	"BUSINESS_IMPRESSIONS_MOBILE_MAPS", "BUSINESS_IMPRESSIONS_MOBILE_SEARCH",
	"CALL_CLICKS", "BUSINESS_DIRECTION_REQUESTS", "WEBSITE_CLICKS",
}

var dailyMetrics = map[string]bool{"BUSINESS_IMPRESSIONS_DESKTOP_MAPS": true, "BUSINESS_IMPRESSIONS_DESKTOP_SEARCH": true,
	"BUSINESS_IMPRESSIONS_MOBILE_MAPS": true, "BUSINESS_IMPRESSIONS_MOBILE_SEARCH": true, "BUSINESS_DIRECTION_REQUESTS": true,
	"CALL_CLICKS": true, "WEBSITE_CLICKS": true, "MESSAGING_CLICKS": true, "BUSINESS_BOOKINGS": true, "BUSINESS_FOOD_MENU_CLICKS": true}

// Performance reads daily metrics for from..to (at most 180 days).
func (s *Service) Performance(ctx context.Context, tenantID uuid.UUID, metrics []string, from, to time.Time) (DailyMetrics, error) {
	if to.Before(from) || to.Sub(from) > 180*24*time.Hour {
		return nil, invalid("the range must run forward and cover at most 180 days")
	}
	if len(metrics) == 0 {
		metrics = DefaultDailyMetrics
	}
	for _, m := range metrics {
		if !dailyMetrics[m] {
			return nil, invalid("metric %q is not one Google offers", m)
		}
	}
	c, loc, err := s.locationClient(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	return c.FetchDailyMetrics(ctx, loc, metrics, from, to)
}

// SearchKeywords reads the monthly search terms for the months of from..to.
func (s *Service) SearchKeywords(ctx context.Context, tenantID uuid.UUID, from, to time.Time, pageToken string) (KeywordPage, error) {
	if to.Before(from) {
		return KeywordPage{}, invalid("the range must run forward")
	}
	c, loc, err := s.locationClient(ctx, tenantID)
	if err != nil {
		return KeywordPage{}, err
	}
	return c.FetchSearchKeywords(ctx, loc, from, to, pageToken)
}
