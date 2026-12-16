package googlebusiness

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

const googleLocation = `{"name":"locations/1","title":"Codevertex",
 "regularHours":{"periods":[{"openDay":"MONDAY","openTime":{"hours":8},"closeDay":"MONDAY","closeTime":{"hours":17}}]},
 "specialHours":{"specialHourPeriods":[
  {"startDate":{"year":2026,"month":10,"day":20},"closed":true},
  {"startDate":{"year":2026,"month":12,"day":25},"openTime":{"hours":10},"closeTime":{"hours":12}},
  {"startDate":{"year":2027,"month":1,"day":1},"closed":true}]},
 "categories":{"primaryCategory":{"name":"categories/gcid:software_company","serviceTypes":[{"serviceTypeId":"job_type_id:web_design","displayName":"Web design"}]}},
 "serviceItems":[{"price":{"currencyCode":"KES","units":"5000"},"freeFormServiceItem":{"category":"categories/gcid:software_company","label":{"displayName":"POS setup"}}}],
 "metadata":{"canModifyServiceList":true}}`

func googleFixture(t *testing.T) LocationDetails {
	t.Helper()
	var l LocationDetails
	if err := json.Unmarshal([]byte(googleLocation), &l); err != nil {
		t.Fatal(err)
	}
	return l
}

// A date sent replaces that date only; the profile's other coming dates stay and past ones go.
func TestMergeSpecialKeepsOtherDates(t *testing.T) {
	days, err := toSpecialPeriods([]SpecialDay{{Date: "2026-12-25", Closed: true}, {Date: "2026-12-26", Open: "09:00", Close: "13:30"}})
	if err != nil {
		t.Fatal(err)
	}
	got := mergeSpecial(googleFixture(t), days, time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC))
	if len(got) != 3 || !got[0].Closed || got[0].OpenTime != nil || got[1].CloseTime.Minutes != 30 || got[2].StartDate != (GDate{2027, 1, 1}) {
		t.Fatalf("%+v", got)
	}
	for _, bad := range []SpecialDay{{Date: "25/12/2026", Closed: true}, {Date: "2026-12-25"}, {Date: "2026-12-25", Open: "17:00", Close: "09:00"}} {
		if _, err := toSpecialPeriods([]SpecialDay{bad}); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%+v should be refused, got %v", bad, err)
		}
	}
}

// Services are added once, the profile's own keep their price, and Google's types are preferred.
func TestMergeServices(t *testing.T) {
	cur := googleFixture(t)
	got, err := mergeServices(cur, []ServiceInput{{Name: "pos setup"}, {Name: "Web Design", Description: "Sites"}, {Name: "Payroll"}, {Name: "payroll"}})
	if err != nil || len(got) != 3 {
		t.Fatalf("%v %+v", err, got)
	}
	if string(got[0].Price) == "" || got[1].Structured == nil || got[1].Structured.ServiceTypeID != "job_type_id:web_design" ||
		got[2].FreeForm == nil || got[2].FreeForm.Category != "categories/gcid:software_company" {
		t.Fatalf("%+v", got)
	}
	cur.Metadata.CanModifyServiceList = false
	if _, err := mergeServices(cur, []ServiceInput{{Name: "Payroll"}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("want a refusal, got %v", err)
	}
}
