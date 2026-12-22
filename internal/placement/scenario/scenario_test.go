package scenario

import (
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// floatPtr returns a pointer to f, for building the *float64 chaos fields.
func floatPtr(f float64) *float64 { return &f }

// smallScenario is the compact scenario backing the golden test; it mirrors the
// shipped scenarios/placement/small.yaml so the profile test can tie to it.
func smallScenario() Scenario {
	return Scenario{
		Name:      "small",
		Seed:      42,
		Resources: Resources{ResourceClasses: 2, Traits: 4, Providers: 10, Allocations: 10, Queries: 10},
		Distribution: Distribution{
			ChildrenPerProvider:    Range{Min: 0, Max: 3},
			TreeDepth:              Range{Min: 1, Max: 2},
			InventoriesPerProvider: Range{Min: 1, Max: 2},
			InventoryTotal:         Range{Min: 8, Max: 64},
			TraitsPerProvider:      Range{Min: 0, Max: 2},
			ResourcesPerQuery:      Range{Min: 1, Max: 2},
			ClaimsPerAllocation:    Range{Min: 1, Max: 2},
			AmountPerClaim:         Range{Min: 1, Max: 4},
			RequiredTraitRatio:     0.5,
			InventoryUpdateRatio:   0.3,
		},
		Chaos: &Chaos{
			Duration:       Duration(5 * time.Minute),
			Interval:       Interval{Min: Duration(200 * time.Millisecond), Max: Duration(3 * time.Second)},
			Parallel:       Parallel{Max: 4},
			ChurnRatio:     0.5,
			TargetFill:     0.8,
			QueryRatio:     floatPtr(0.5),
			LifecycleRatio: floatPtr(0.3),
		},
	}
}

// TestParseRejectsUnknownKeys asserts a typo at any level fails loudly.
func TestParseRejectsUnknownKeys(t *testing.T) {
	for _, tc := range []struct{ name, yaml, key string }{
		{"top level", "name: x\nseeds: 1\n", "seeds"},
		{"resources", "name: x\nresources:\n  provider: 1\n", "provider"},
		{"distribution", "name: x\ndistribution:\n  tree_depths: { min: 1, max: 1 }\n", "tree_depths"},
		{"range", "name: x\ndistribution:\n  tree_depth: { low: 1 }\n", "low"},
		{"chaos", "name: x\nchaos:\n  retrieve_ratio: 0.3\n", "retrieve_ratio"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil {
				t.Fatal("Parse() = nil, want an error")
			}
			if !strings.HasPrefix(err.Error(), "parsing scenario: ") || !strings.Contains(err.Error(), tc.key) {
				t.Errorf("Parse() = %q, want a parsing error naming %q", err, tc.key)
			}
		})
	}
}

// TestParseWithoutChaosBlock confirms a scenario without a chaos block parses
// with a nil Chaos and still validates.
func TestParseWithoutChaosBlock(t *testing.T) {
	s, err := Parse([]byte("name: x\nseed: 1\n"))
	if err != nil {
		t.Fatalf("Parse() = %v, want nil", err)
	}
	if s.Chaos != nil {
		t.Errorf("Chaos = %+v, want nil", *s.Chaos)
	}
	if err := s.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil", err)
	}
}

// TestParseChaosRatios confirms both Placement ratios keep an omitted key apart
// from an explicit zero: omitted parses to nil, so the command falls back to
// its default, while 0 parses to a pointer to 0, which switches the draw off.
func TestParseChaosRatios(t *testing.T) {
	for _, tc := range []struct {
		name, lines            string
		wantQuery, wantUpdates *float64
	}{
		{name: "omitted"},
		{name: "zero", lines: "  query_ratio: 0\n  lifecycle_ratio: 0\n", wantQuery: floatPtr(0), wantUpdates: floatPtr(0)},
		{name: "one of them", lines: "  query_ratio: 0.25\n", wantQuery: floatPtr(0.25)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Parse([]byte("name: x\nchaos:\n  duration: 5m\n  bucket_width: 30s\n" + tc.lines))
			if err != nil {
				t.Fatalf("Parse() = %v, want nil", err)
			}
			want := &Chaos{Duration: Duration(5 * time.Minute), BucketWidth: Duration(30 * time.Second), QueryRatio: tc.wantQuery, LifecycleRatio: tc.wantUpdates}
			if !reflect.DeepEqual(s.Chaos, want) {
				t.Errorf("Chaos = %+v, want %+v", s.Chaos, want)
			}
		})
	}
}

// TestValidate asserts every rule names the offending key. The base is the
// valid small scenario.
func TestValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Scenario)
		// wantErr is the exact expected error; empty means valid.
		wantErr string
	}{
		{name: "valid", mutate: func(*Scenario) {}},
		{name: "counts all zero, ranges as they are", mutate: func(s *Scenario) { s.Resources = Resources{} }},
		{name: "classes and traits alone", mutate: func(s *Scenario) { s.Resources = Resources{ResourceClasses: 1, Traits: 1} }},
		{name: "no queries, resources_per_query above the classes", mutate: func(s *Scenario) { s.Resources.Queries = 0; s.Distribution.ResourcesPerQuery.Max = 9 }},

		{name: "empty name", mutate: func(s *Scenario) { s.Name = "" }, wantErr: "name must not be empty"},
		{name: "negative count", mutate: func(s *Scenario) { s.Resources.Traits = -1 }, wantErr: "resources.traits must not be negative, got -1"},
		{name: "count above the limit", mutate: func(s *Scenario) { s.Resources.Providers = maxCount + 1 }, wantErr: "resources.providers exceeds the limit of 1000000, got 1000001"},
		{name: "negative range minimum", mutate: func(s *Scenario) { s.Distribution.ChildrenPerProvider.Min = -1 }, wantErr: "distribution.children_per_provider.min must not be negative, got -1"},
		{name: "inverted range", mutate: func(s *Scenario) { s.Distribution.TreeDepth = Range{Min: 3, Max: 2} }, wantErr: "distribution.tree_depth.min (3) must not exceed distribution.tree_depth.max (2)"},
		{name: "range above the limit", mutate: func(s *Scenario) { s.Distribution.InventoryTotal.Max = maxCount + 1 }, wantErr: "distribution.inventory_total.max (1000001) exceeds the limit of 1000000"},
		{name: "required trait ratio above 1", mutate: func(s *Scenario) { s.Distribution.RequiredTraitRatio = 1.1 }, wantErr: "distribution.required_trait_ratio must be between 0 and 1, got 1.1"},
		{name: "update ratio not a number", mutate: func(s *Scenario) { s.Distribution.InventoryUpdateRatio = math.NaN() }, wantErr: "distribution.inventory_update_ratio must be between 0 and 1, got NaN"},

		{name: "providers without classes", mutate: func(s *Scenario) { s.Resources.ResourceClasses = 0 }, wantErr: "resources.resource_classes must be at least 1 when resources.providers is 10, got 0"},
		{name: "tree depth of zero", mutate: func(s *Scenario) { s.Distribution.TreeDepth.Min = 0 }, wantErr: "distribution.tree_depth.min must be at least 1 when resources.providers is 10, got 0"},
		{name: "providers without inventories", mutate: func(s *Scenario) { s.Distribution.InventoriesPerProvider.Min = 0 }, wantErr: "distribution.inventories_per_provider.min must be at least 1 when resources.providers is 10, got 0"},
		{name: "inventory total of zero", mutate: func(s *Scenario) { s.Distribution.InventoryTotal.Min = 0 }, wantErr: "distribution.inventory_total.min must be at least 1 when resources.providers is 10, got 0"},
		{name: "allocations without providers", mutate: func(s *Scenario) { s.Resources.Providers = 0; s.Resources.Queries = 0 }, wantErr: "resources.providers must be at least 1 when resources.allocations is 10, got 0"},
		{name: "queries without providers", mutate: func(s *Scenario) { s.Resources.Providers = 0; s.Resources.Allocations = 0 }, wantErr: "resources.providers must be at least 1 when resources.queries is 10, got 0"},
		{name: "allocations of zero units", mutate: func(s *Scenario) { s.Distribution.AmountPerClaim.Min = 0; s.Resources.Queries = 0 }, wantErr: "distribution.amount_per_claim.min must be at least 1 when resources.allocations is 10, got 0"},
		{name: "queries for zero units", mutate: func(s *Scenario) { s.Distribution.AmountPerClaim.Min = 0; s.Resources.Allocations = 0 }, wantErr: "distribution.amount_per_claim.min must be at least 1 when resources.queries is 10, got 0"},
		{name: "allocations without claims", mutate: func(s *Scenario) { s.Distribution.ClaimsPerAllocation.Min = 0 }, wantErr: "distribution.claims_per_allocation.min must be at least 1 when resources.allocations is 10, got 0"},
		{name: "queries without resources", mutate: func(s *Scenario) { s.Distribution.ResourcesPerQuery.Min = 0 }, wantErr: "distribution.resources_per_query.min must be at least 1 when resources.queries is 10, got 0"},
		{name: "more inventories than classes", mutate: func(s *Scenario) { s.Distribution.InventoriesPerProvider.Max = 3 }, wantErr: "distribution.inventories_per_provider.max (3) exceeds resources.resource_classes (2)"},
		{name: "more query resources than classes", mutate: func(s *Scenario) { s.Distribution.ResourcesPerQuery.Max = 3 }, wantErr: "distribution.resources_per_query.max (3) exceeds resources.resource_classes (2)"},
		{name: "more provider traits than traits", mutate: func(s *Scenario) { s.Distribution.TraitsPerProvider.Max = 5 }, wantErr: "distribution.traits_per_provider.max (5) exceeds resources.traits (4)"},
		{name: "claims larger than an inventory", mutate: func(s *Scenario) { s.Distribution.AmountPerClaim.Max = 9 }, wantErr: "distribution.amount_per_claim.max (9) exceeds distribution.inventory_total.min (8)"},
		{name: "updates without a second total", mutate: func(s *Scenario) { s.Distribution.InventoryTotal = Range{Min: 8, Max: 8} }, wantErr: "distribution.inventory_update_ratio is 0.3 but distribution.inventory_total.min and distribution.inventory_total.max are both 8; an update needs a second total"},

		{name: "negative chaos duration", mutate: func(s *Scenario) { s.Chaos.Duration = -1 }, wantErr: "chaos.duration must not be negative, got -1ns"},
		{name: "negative bucket width", mutate: func(s *Scenario) { s.Chaos.BucketWidth = -1 }, wantErr: "chaos.bucket_width must not be negative, got -1ns"},
		{name: "negative interval", mutate: func(s *Scenario) { s.Chaos.Interval.Min = -1 }, wantErr: "chaos.interval.min must not be negative, got -1ns"},
		{name: "inverted interval", mutate: func(s *Scenario) { s.Chaos.Interval.Min = Duration(4 * time.Second) }, wantErr: "chaos.interval.min (4s) must not exceed chaos.interval.max (3s)"},
		{name: "negative parallel", mutate: func(s *Scenario) { s.Chaos.Parallel.Max = -1 }, wantErr: "chaos.parallel.max must not be negative, got -1"},
		{name: "churn ratio above 1", mutate: func(s *Scenario) { s.Chaos.ChurnRatio = 2 }, wantErr: "chaos.churn_ratio must be between 0 and 1, got 2"},
		{name: "negative target fill", mutate: func(s *Scenario) { s.Chaos.TargetFill = -0.1 }, wantErr: "chaos.target_fill must be between 0 and 1, got -0.1"},
		{name: "query ratio above 1", mutate: func(s *Scenario) { s.Chaos.QueryRatio = floatPtr(1.1) }, wantErr: "chaos.query_ratio must be between 0 and 1, got 1.1"},
		{name: "negative lifecycle ratio", mutate: func(s *Scenario) { s.Chaos.LifecycleRatio = floatPtr(-0.1) }, wantErr: "chaos.lifecycle_ratio must be between 0 and 1, got -0.1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := smallScenario()
			tc.mutate(&s)
			err := s.Validate()
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("Validate() = %v, want nil", err)
			case tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr):
				t.Fatalf("Validate() = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// TestSet asserts every documented key reaches its own field. Each key sets a
// value of its own, so two keys wired to one field, or a crossed pair, shows.
func TestSet(t *testing.T) {
	var s Scenario
	for i, key := range []string{
		"seed",
		"resources.resource_classes", "resources.traits", "resources.providers", "resources.allocations", "resources.queries",
		"distribution.children_per_provider.min", "distribution.children_per_provider.max",
		"distribution.tree_depth.min", "distribution.tree_depth.max",
		"distribution.inventories_per_provider.min", "distribution.inventories_per_provider.max",
		"distribution.inventory_total.min", "distribution.inventory_total.max",
		"distribution.traits_per_provider.min", "distribution.traits_per_provider.max",
		"distribution.resources_per_query.min", "distribution.resources_per_query.max",
		"distribution.claims_per_allocation.min", "distribution.claims_per_allocation.max",
		"distribution.amount_per_claim.min", "distribution.amount_per_claim.max",
	} {
		if err := s.Set(key, "x"); err == nil || err.Error() != `override `+key+`: "x" is not an integer` {
			t.Errorf("Set(%s, x) = %v, want a not-an-integer error", key, err)
		}
		if err := s.Set(key, strconv.Itoa(100+i)); err != nil {
			t.Errorf("Set(%s) = %v, want nil", key, err)
		}
	}
	for key, value := range map[string]string{"distribution.required_trait_ratio": "0.25", "distribution.inventory_update_ratio": "0.75"} {
		if err := s.Set(key, "x"); err == nil || err.Error() != `override `+key+`: "x" is not a number` {
			t.Errorf("Set(%s, x) = %v, want a not-a-number error", key, err)
		}
		if err := s.Set(key, value); err != nil {
			t.Errorf("Set(%s) = %v, want nil", key, err)
		}
	}
	want := Scenario{
		Seed:      100,
		Resources: Resources{ResourceClasses: 101, Traits: 102, Providers: 103, Allocations: 104, Queries: 105},
		Distribution: Distribution{
			ChildrenPerProvider:    Range{Min: 106, Max: 107},
			TreeDepth:              Range{Min: 108, Max: 109},
			InventoriesPerProvider: Range{Min: 110, Max: 111},
			InventoryTotal:         Range{Min: 112, Max: 113},
			TraitsPerProvider:      Range{Min: 114, Max: 115},
			ResourcesPerQuery:      Range{Min: 116, Max: 117},
			ClaimsPerAllocation:    Range{Min: 118, Max: 119},
			AmountPerClaim:         Range{Min: 120, Max: 121},
			RequiredTraitRatio:     0.25,
			InventoryUpdateRatio:   0.75,
		},
	}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("after Set of every key:\n%+v\nwant\n%+v", s, want)
	}
}

// TestSetUnknownKey asserts a key that is no scenario field, or one --set does
// not cover, is refused.
func TestSetUnknownKey(t *testing.T) {
	for _, key := range []string{"resources.provider", "name", "chaos.query_ratio", "distribution.tree_depth", ""} {
		s := smallScenario()
		if err := s.Set(key, "1"); err == nil || err.Error() != `unknown override key "`+key+`"` {
			t.Errorf("Set(%q) = %v, want an unknown override key error", key, err)
		}
	}
}
