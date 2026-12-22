package scenario

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/scenarios"
)

// readProfile reads and parses a shipped Placement profile by name from the
// embedded scenarios filesystem, so the test does not depend on the process
// working directory.
func readProfile(t *testing.T, name string) Scenario {
	t.Helper()
	data, err := scenarios.Files.ReadFile("placement/" + name + ".yaml")
	if err != nil {
		t.Fatalf("reading profile placement/%s.yaml: %v", name, err)
	}
	s, err := Parse(data)
	if err != nil {
		t.Fatalf("parsing profile placement/%s.yaml: %v", name, err)
	}
	return s
}

// wantProfile builds the scenario a profile must hold: small's shared knobs
// with the counts, ranges, and churn duration that differ.
func wantProfile(name string, res Resources, duration time.Duration, set func(*Distribution)) Scenario {
	s := smallScenario()
	s.Name, s.Resources, s.Chaos.Duration = name, res, Duration(duration)
	set(&s.Distribution)
	return s
}

// TestProfiles asserts every shipped profile holds the documented values and
// expands into a plan with the counts it asks for, at least one planned
// inventory update, and at least one query that requires a trait. Comparing
// small with the fixture ties the shipped file to the golden plan. It uses
// reflect.DeepEqual because Scenario carries a *Chaos pointer.
func TestProfiles(t *testing.T) {
	for _, want := range []Scenario{
		smallScenario(),
		wantProfile("medium", Resources{ResourceClasses: 3, Traits: 8, Providers: 50, Allocations: 60, Queries: 50}, 30*time.Minute, func(d *Distribution) {
			d.ChildrenPerProvider = Range{Min: 0, Max: 4}
			d.TreeDepth = Range{Min: 1, Max: 3}
			d.InventoriesPerProvider = Range{Min: 1, Max: 3}
			d.InventoryTotal = Range{Min: 16, Max: 128}
			d.TraitsPerProvider = Range{Min: 0, Max: 3}
			d.ResourcesPerQuery = Range{Min: 1, Max: 3}
			d.ClaimsPerAllocation = Range{Min: 1, Max: 3}
			d.AmountPerClaim = Range{Min: 1, Max: 8}
		}),
		wantProfile("large", Resources{ResourceClasses: 4, Traits: 16, Providers: 200, Allocations: 300, Queries: 200}, time.Hour, func(d *Distribution) {
			d.ChildrenPerProvider = Range{Min: 0, Max: 5}
			d.TreeDepth = Range{Min: 1, Max: 3}
			d.InventoriesPerProvider = Range{Min: 1, Max: 3}
			d.InventoryTotal = Range{Min: 32, Max: 256}
			d.TraitsPerProvider = Range{Min: 0, Max: 4}
			d.ResourcesPerQuery = Range{Min: 1, Max: 3}
			d.ClaimsPerAllocation = Range{Min: 1, Max: 3}
			d.AmountPerClaim = Range{Min: 1, Max: 16}
		}),
	} {
		t.Run(want.Name, func(t *testing.T) {
			s := readProfile(t, want.Name)
			if !reflect.DeepEqual(s, want) {
				t.Fatalf("placement/%s.yaml = %+v with chaos %+v, want %+v with chaos %+v", want.Name, s, s.Chaos, want, want.Chaos)
			}
			p := generate(t, s)
			got := Resources{ResourceClasses: len(p.ResourceClasses), Traits: len(p.Traits), Providers: len(p.Providers), Allocations: len(p.Allocations), Queries: len(p.Queries)}
			if got != want.Resources {
				t.Errorf("the plan holds %+v, want %+v", got, want.Resources)
			}
			if !slices.ContainsFunc(p.Providers, func(pr plan.Provider) bool { return len(pr.Updates()) > 0 }) {
				t.Error("the plan updates no inventory")
			}
			if !slices.ContainsFunc(p.Queries, func(q plan.CandidateQuery) bool { return len(q.Required) > 0 }) {
				t.Error("no query requires a trait")
			}
		})
	}
}
