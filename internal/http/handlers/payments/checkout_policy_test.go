package paymentshandler

import (
	"testing"

	"github.com/bengobox/ordering-backend/internal/platform/posdiscounts"
	"github.com/bengobox/ordering-backend/internal/platform/treasury"
)

func TestApplyCheckoutPolicyWordsCashOption(t *testing.T) {
	resp := PaymentMethodsAggregateResponse{Gateways: []PaymentGatewayResponse{{Type: "cod"}, {Type: "mpesa"}}}
	applyCheckoutPolicy(&resp, "pickup")
	if resp.Gateways[0].Name != "Pay at the counter" {
		t.Fatalf("pickup label = %q", resp.Gateways[0].Name)
	}
	applyCheckoutPolicy(&resp, "delivery")
	if resp.Gateways[0].Name != "Pay on delivery" {
		t.Fatalf("delivery label = %q", resp.Gateways[0].Name)
	}
	if resp.Gateways[1].Name != "" {
		t.Fatalf("other gateways must be untouched")
	}
}

func TestManualMpesaGatewayInstructions(t *testing.T) {
	gw := manualMpesaGateway(&posdiscounts.OutletPaymentDetails{MpesaPaybill: "247247", MpesaAccountRef: "URBAN", ManualMpesaOnline: true})
	if gw.Type != "mpesa_manual" || gw.Instructions["paybill"] != "247247" || gw.Instructions["account_reference"] != "URBAN" {
		t.Fatalf("unexpected gateway: %+v", gw)
	}
	if _, ok := gw.Instructions["till"]; ok {
		t.Fatal("no till configured, none expected")
	}
}

// The manual M-Pesa option follows the tenant's payment ladder: a checkout option with no online
// gateway (or when the tenant allows it), otherwise a fallback after a failed online payment.
func TestManualMpesaPlacementFollowsLadder(t *testing.T) {
	cases := []struct {
		name string
		opts *treasury.PaymentOptions
		want string
	}{
		{"no answer keeps it standalone", nil, "standalone"},
		{"unknown keeps it standalone", &treasury.PaymentOptions{Source: "unknown"}, "standalone"},
		{"no online gateway", &treasury.PaymentOptions{Primary: []string{}, Standalone: []string{"mpesa_manual"}}, "standalone"},
		{"PayHero live", &treasury.PaymentOptions{Primary: []string{"payhero"}, Ladder: []string{"payhero_offline", "mpesa_manual"}}, "ladder"},
		{"tenant allows standalone", &treasury.PaymentOptions{Primary: []string{"payhero"}, Ladder: []string{"mpesa_manual"}, Standalone: []string{"mpesa_manual"}}, "standalone"},
		{"tenant left it out", &treasury.PaymentOptions{Primary: []string{"paystack"}, Ladder: []string{}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := manualMpesaPlacement(tc.opts); got != tc.want {
				t.Fatalf("placement = %q, want %q", got, tc.want)
			}
		})
	}
}
