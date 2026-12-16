package googlebusiness

import (
	"strings"
	"time"
)

// Special hours and services on a location (16 December 2026). Google replaces each list whole,
// so the profile's own entries are merged in and nothing a person set there is dropped.

// SpecialDay is one date's hours: closed, or open from Open to Close ("09:00", "14:30").
type SpecialDay struct {
	Date   string `json:"date"` // YYYY-MM-DD
	Closed bool   `json:"closed"`
	Open   string `json:"open"`
	Close  string `json:"close"`
}

// ServiceInput is a service to show on the profile.
type ServiceInput struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Google's advice for free-form services, and its limit for its own service types.
const (
	maxServices         = 100
	maxServiceName      = 140
	maxServiceDescribed = 250
)

func toSpecialPeriods(in []SpecialDay) ([]SpecialPeriod, error) {
	out := make([]SpecialPeriod, 0, len(in))
	for _, d := range in {
		day, err := time.Parse("2006-01-02", d.Date)
		if err != nil {
			return nil, invalid("special_hours.date must look like 2026-12-25")
		}
		p := SpecialPeriod{StartDate: GDate{day.Year(), int(day.Month()), day.Day()}, Closed: d.Closed}
		if !d.Closed {
			open, oerr := time.Parse("15:04", d.Open)
			shut, cerr := time.Parse("15:04", d.Close)
			if oerr != nil || cerr != nil || !shut.After(open) {
				return nil, invalid("special_hours needs open and close times like 09:00, or closed")
			}
			end := p.StartDate
			p.EndDate = &end
			p.OpenTime = &TimeOfDay{Hours: open.Hour(), Minutes: open.Minute()}
			p.CloseTime = &TimeOfDay{Hours: shut.Hour(), Minutes: shut.Minute()}
		}
		out = append(out, p)
	}
	return out, nil
}

// mergeSpecial keeps the profile's other dates and leaves out those already past.
func mergeSpecial(current LocationDetails, days []SpecialPeriod, now time.Time) []SpecialPeriod {
	out := append([]SpecialPeriod{}, days...)
	if current.SpecialHours == nil {
		return out
	}
	set := map[GDate]bool{}
	for _, d := range days {
		set[d.StartDate] = true
	}
	cutoff := now.UTC().AddDate(0, 0, -2)
	for _, p := range current.SpecialHours.Periods {
		day := time.Date(p.StartDate.Year, time.Month(p.StartDate.Month), p.StartDate.Day, 0, 0, 0, 0, time.UTC)
		if !set[p.StartDate] && day.After(cutoff) {
			out = append(out, p)
		}
	}
	return out
}

func checkServices(in []ServiceInput) error {
	if len(in) > maxServices {
		return invalid("at most %d services", maxServices)
	}
	for _, v := range in {
		if n := len([]rune(strings.TrimSpace(v.Name))); n == 0 || n > maxServiceName {
			return invalid("a service name has 1 to %d characters", maxServiceName)
		}
		if len([]rune(strings.TrimSpace(v.Description))) > maxServiceDescribed {
			return invalid("a service description is at most %d characters", maxServiceDescribed)
		}
	}
	return nil
}

func serviceKey(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// mergeServices adds the services the profile does not list yet. A name Google knows for the
// profile's categories goes in as Google's own type, anything else as a free-form service under
// the primary category.
func mergeServices(current LocationDetails, in []ServiceInput) ([]ServiceItem, error) {
	if !current.Metadata.CanModifyServiceList {
		return nil, invalid("Google does not allow services on this profile")
	}
	if current.Categories == nil || current.Categories.Primary.Name == "" {
		return nil, invalid("the profile needs a primary category before services")
	}
	types, names := map[string]string{}, map[string]string{}
	for _, c := range append([]Category{current.Categories.Primary}, current.Categories.Additional...) {
		for _, t := range c.ServiceTypes {
			types[serviceKey(t.DisplayName)], names[t.ID] = t.ID, serviceKey(t.DisplayName)
		}
	}
	out := append([]ServiceItem{}, current.ServiceItems...)
	have := map[string]bool{}
	for _, it := range out {
		switch {
		case it.Structured != nil:
			have[names[it.Structured.ServiceTypeID]] = true
		case it.FreeForm != nil:
			have[serviceKey(it.FreeForm.Label.DisplayName)] = true
		}
	}
	for _, v := range in {
		k := serviceKey(v.Name)
		if have[k] {
			continue
		}
		have[k] = true
		var it ServiceItem
		if id := types[k]; id != "" {
			it.Structured = &StructuredService{ServiceTypeID: id, Description: strings.TrimSpace(v.Description)}
		} else {
			it.FreeForm = &FreeFormService{Category: current.Categories.Primary.Name,
				Label: ServiceLabel{DisplayName: strings.TrimSpace(v.Name), Description: strings.TrimSpace(v.Description)}}
		}
		out = append(out, it)
	}
	return out, nil
}
