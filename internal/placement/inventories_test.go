package placement

import (
	"errors"
	"testing"

	"github.com/B42Labs/dizzy/internal/placement/plan"
)

// TestSetInventories asserts the constants of every inventory, a max_unit that
// covers both totals, the standard name of a mapped class, and the generation
// that goes in and comes out.
func TestSetInventories(t *testing.T) {
	f := newFakeAPI(t, map[string][]answer{"PUT /resource_providers/u1/inventories": {
		{200, `{"resource_provider_generation":1,"inventories":{}}`},
		{409, concurrentUpdate},
	}})
	c, m := f.client(Options{Classes: map[string]string{"rc-0002": "MEMORY_MB"}})
	invs := []plan.Inventory{
		{ResourceClass: "rc-0001", Total: 10},
		{ResourceClass: "rc-0002", Total: 8, UpdateTotalTo: 20},
	}
	if got, err := c.SetInventories(t.Context(), "u1", invs, 0); got != 1 || err != nil {
		t.Errorf("SetInventories() = %d, %v, want 1, nil", got, err)
	}
	if _, err := c.SetInventories(t.Context(), "u1", invs, 0); !errors.Is(err, ErrGenerationConflict) {
		t.Errorf("SetInventories() = %v, want ErrGenerationConflict", err)
	}
	wantJSON(t, f.requests[0].body, `{"resource_provider_generation":0,"inventories":{
		"CUSTOM_DIZZY_A1B2C3D4_RC_0001":{"total":10,"reserved":0,"min_unit":1,"max_unit":10,"step_size":1,"allocation_ratio":1},
		"MEMORY_MB":{"total":8,"reserved":0,"min_unit":1,"max_unit":20,"step_size":1,"allocation_ratio":1}}}`)
	wantSamples(t, m, "inventory 1/2", "generation_conflict x1")
}

// TestUpdateInventoryTotal asserts the update changes the total alone, and that
// a mapped class is addressed by its standard name.
func TestUpdateInventoryTotal(t *testing.T) {
	f := newFakeAPI(t, map[string][]answer{"PUT /resource_providers/u1/inventories/VCPU": {
		{200, `{"resource_provider_generation":6,"total":4}`},
		{403, ""},
	}})
	c, m := f.client(Options{Classes: map[string]string{"rc-0001": "VCPU"}})
	inv := plan.Inventory{ResourceClass: "rc-0001", Total: 10, UpdateTotalTo: 4}
	if got, err := c.UpdateInventoryTotal(t.Context(), "u1", inv, 5); got != 6 || err != nil {
		t.Errorf("UpdateInventoryTotal() = %d, %v, want 6, nil", got, err)
	}
	if _, err := c.UpdateInventoryTotal(t.Context(), "u1", inv, 5); !errors.Is(err, ErrForbidden) {
		t.Errorf("UpdateInventoryTotal() = %v, want ErrForbidden", err)
	}
	wantJSON(t, f.requests[0].body, `{"resource_provider_generation":5,"total":4,"reserved":0,"min_unit":1,"max_unit":10,"step_size":1,"allocation_ratio":1}`)
	wantSamples(t, m, "inventory 1/2", "http_403 x1")
}
