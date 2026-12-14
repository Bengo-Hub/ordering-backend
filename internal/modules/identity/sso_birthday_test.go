package identity

import "testing"

// The SSO birthday is kept from whichever field carries it, and data without one never clears it.
func TestWithSSOBirthday(t *testing.T) {
	got := withSSOBirthday(nil, map[string]interface{}{"profile": map[string]interface{}{"birthday": " 14/12 "}})
	if got["birthday"] != "14/12" {
		t.Fatalf("from profile: %v", got)
	}
	got = withSSOBirthday(map[string]any{"timezone": "Africa/Nairobi"}, map[string]interface{}{"birthday": "01/02/1990"})
	if got["birthday"] != "01/02/1990" || got["timezone"] != "Africa/Nairobi" {
		t.Fatalf("top level: %v", got)
	}
	kept := withSSOBirthday(map[string]any{"birthday": "14/12"}, map[string]interface{}{"profile": map[string]interface{}{}})
	if kept["birthday"] != "14/12" {
		t.Fatalf("an update without a birthday cleared it: %v", kept)
	}
}
