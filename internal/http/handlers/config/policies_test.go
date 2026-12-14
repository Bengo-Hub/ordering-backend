package config

import "testing"

// The checkout line uses the business's own policies first and Codevertex's for whatever the
// business has not set; a link that is not https does not count.
func TestApplyPolicies(t *testing.T) {
	var none PublicConfigResponse
	applyPolicies(&none, nil)
	if none.PolicyOwner != "codevertex" || none.TermsURL != defaultTermsURL || none.PrivacyURL != defaultPrivacyURL {
		t.Fatalf("no tenant policies: got %+v", none)
	}

	var own PublicConfigResponse
	applyPolicies(&own, map[string]any{"privacy_url": "https://cafe.example/privacy", "terms_url": "http://cafe.example/terms"})
	if own.PolicyOwner != "tenant" || own.PrivacyURL != "https://cafe.example/privacy" || own.TermsURL != defaultTermsURL {
		t.Fatalf("tenant privacy only: got %+v", own)
	}
}
