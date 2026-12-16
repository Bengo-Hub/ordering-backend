package googlebusiness

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestToLocalPost(t *testing.T) {
	ok := PostInput{TopicType: "standard", Summary: "Open on Jamhuri Day", MediaURL: "https://media.example.com/a.jpg"}
	ok.CTA = &struct {
		ActionType string `json:"action_type"`
		URL        string `json:"url"`
	}{ActionType: "book", URL: "https://book.example.com"}
	p, err := toLocalPost(ok)
	if err != nil || p.TopicType != "STANDARD" || p.CallToAction.ActionType != "BOOK" || p.Media[0].SourceURL != ok.MediaURL {
		t.Fatalf("standard post: %v %+v", err, p)
	}

	ev := PostInput{TopicType: "EVENT", Summary: "Wine night"}
	ev.Event = &struct {
		Title string `json:"title"`
		Start string `json:"start"`
		End   string `json:"end"`
	}{Title: "Wine night", Start: "2026-12-20T18:30:00+03:00", End: "2026-12-20"}
	p, err = toLocalPost(ev)
	if err != nil || p.Event.Schedule.StartDate != (GDate{2026, 12, 20}) || p.Event.Schedule.StartTime.Hours != 18 ||
		p.Event.Schedule.EndTime == nil || *p.Event.Schedule.EndTime != (TimeOfDay{Hours: 23, Minutes: 59}) {
		t.Fatalf("event post: %v %+v", err, p.Event)
	}

	bad := []PostInput{
		{TopicType: "PRODUCT", Summary: "x"},             // Google refuses product posts through the API
		{TopicType: "STANDARD"},                          // needs a summary
		{TopicType: "EVENT", Summary: "no event block"},  // needs event
		{TopicType: "STANDARD", Summary: "x", MediaURL: "http://plain"}, // https only
		{TopicType: "STANDARD", Summary: strings.Repeat("a", 1501)},
	}
	for _, in := range bad {
		if _, err := toLocalPost(in); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%+v should be refused as input, got %v", in, err)
		}
	}
}

// The whitelist is checked before Google is called, so a bad update never needs a connection.
func TestUpdateLocationRefusesBadInputFirst(t *testing.T) {
	s := &Service{}
	long := strings.Repeat("a", 751)
	http := "http://example.com"
	for name, in := range map[string]LocationUpdate{
		"long description": {Description: &long},
		"not https":        {WebsiteURI: &http},
		"bad day":          {RegularHours: []TimePeriod{{OpenDay: "FUNDAY", CloseDay: "MONDAY"}}},
		"nothing":          {},
	} {
		if _, err := s.UpdateLocation(context.Background(), uuid.New(), in); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: want an input error, got %v", name, err)
		}
	}
}

func TestInfoName(t *testing.T) {
	if got := infoName("accounts/1/locations/2"); got != "locations/2" {
		t.Fatalf("got %q", got)
	}
}
