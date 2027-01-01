package catalog

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/ordering-backend/internal/platform/inventory"
)

// The catalog is public. What an item costs the business, and the notes inventory keeps on it, must
// never be part of the answer.
func TestPublicItemHasNoCosts(t *testing.T) {
	cost, suggested, selling, pct := 294.34, 880.55, 930.0, 31.65
	inv := inventory.ItemResponse{
		ID: uuid.New(), SKU: "DISH-1", Name: "Chicken", Type: "RECIPE", IsActive: true,
		CostPrice: &cost, SuggestedPrice: &suggested, SellingPrice: &selling,
		FoodCostPct: &pct, FoodCostStatus: "LOSS",
		Metadata: map[string]any{"cost_price": 291.17, "needs_review": "count again"},
	}
	item := mergeItem(inv, nil, nil)
	if item.BasePrice != selling {
		t.Fatalf("price = %v, want the selling price %v", item.BasePrice, selling)
	}
	if item.Metadata["needs_review"] == nil {
		t.Fatal("the service itself still needs the metadata, for the duration of an appointment")
	}
	body, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"294.34", "880.55", "31.65", "291.17", "LOSS", "count again", "cost", "metadata"} {
		if strings.Contains(strings.ToLower(string(body)), strings.ToLower(secret)) {
			t.Errorf("the public item contains %q: %s", secret, body)
		}
	}
}
