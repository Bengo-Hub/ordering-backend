package ordering

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

// The kind of a choice goes with the line to the outlet, so its docket prints "With: Chips"; a
// line without a kind is sent exactly as before.
func TestOrderLineCarriesTheKindOfEachChoice(t *testing.T) {
	line := orderLineFromInput(uuid.New(), CreateOrderItemInput{
		InventorySKU: "DISH-1", Name: "Chicken", Quantity: 1,
		Modifiers: []CartItemModifier{
			{GroupID: uuid.New(), GroupName: "Choose your accompaniment", Kind: "accompaniment", LineLabel: "With", OptionID: uuid.New(), OptionName: "Chips"},
			{GroupID: uuid.New(), GroupName: "Spice level", OptionID: uuid.New(), OptionName: "Hot"},
		},
	})
	sent, err := json.Marshal(outletLinePayload(line)["modifiers"])
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(sent, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0]["kind"] != "accompaniment" || got[0]["line_label"] != "With" || got[0]["option_name"] != "Chips" {
		t.Fatalf("choices = %v", got)
	}
	if _, ok := got[1]["kind"]; ok {
		t.Errorf("a choice without a kind must not send one: %v", got[1])
	}
}
