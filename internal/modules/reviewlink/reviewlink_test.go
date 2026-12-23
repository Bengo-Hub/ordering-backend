package reviewlink

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

const testPlaceID = "ChIJN1t_tDeuEmsRUsoyG83frY4"

func TestNormalize(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantURL   string
		wantPlace string
		wantErr   bool
	}{
		{name: "bare place id", in: "  " + testPlaceID + " ", wantURL: WriteReviewURL(testPlaceID), wantPlace: testPlaceID},
		{name: "writereview link", in: "https://search.google.com/local/writereview?placeid=" + testPlaceID, wantURL: WriteReviewURL(testPlaceID), wantPlace: testPlaceID},
		{name: "maps link with place_id", in: "https://www.google.com/maps/place/?q=place_id:x&place_id=" + testPlaceID, wantURL: WriteReviewURL(testPlaceID), wantPlace: testPlaceID},
		{name: "g.page short link kept", in: "https://g.page/r/CabcDEF123/review", wantURL: "https://g.page/r/CabcDEF123/review"},
		{name: "maps.app.goo.gl link kept", in: "https://maps.app.goo.gl/AbCdEf12345", wantURL: "https://maps.app.goo.gl/AbCdEf12345"},
		{name: "scheme added", in: "g.page/r/CabcDEF123/review", wantURL: "https://g.page/r/CabcDEF123/review"},
		{name: "http upgraded", in: "http://g.page/r/CabcDEF123/review", wantURL: "https://g.page/r/CabcDEF123/review"},
		{name: "other site refused", in: "https://evil.example.com/review", wantErr: true},
		{name: "lookalike host refused", in: "https://google.com.evil.example/review", wantErr: true},
		{name: "javascript refused", in: "javascript:alert(1)", wantErr: true},
		{name: "credentials refused", in: "https://user:pw@g.page/r/x", wantErr: true},
		{name: "short text refused", in: "hello", wantErr: true},
		{name: "empty refused", in: "   ", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotURL, gotPlace, err := Normalize(tc.in)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("want ErrInvalid, got url=%q err=%v", gotURL, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotURL != tc.wantURL || gotPlace != tc.wantPlace {
				t.Fatalf("got (%q, %q), want (%q, %q)", gotURL, gotPlace, tc.wantURL, tc.wantPlace)
			}
		})
	}
}

// Without a database, a cache or an auth URL there is simply no link, never a panic.
func TestResolveFailsOpen(t *testing.T) {
	if got := Resolve(context.Background(), nil, nil, uuid.New()); got != "" {
		t.Fatalf("no sources: %q", got)
	}
	if got := NewSSO(nil, nil, "", zap.NewNop()).Lookup(context.Background(), uuid.New()); got != "" {
		t.Fatalf("unconfigured SSO: %q", got)
	}
}
