package scenario

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/B42Labs/dizzy/internal/placement/plan"
)

var update = flag.Bool("update", false, "update golden files")

// marshal renders a plan exactly as the generate command does: indented JSON
// with a trailing newline.
func marshal(t *testing.T, p *plan.Plan) []byte {
	t.Helper()
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		t.Fatalf("marshalling plan: %v", err)
	}
	return append(data, '\n')
}

// generate expands s, failing the test on an error.
func generate(t *testing.T, s Scenario) *plan.Plan {
	t.Helper()
	p, err := s.Generate()
	if err != nil {
		t.Fatalf("Generate() = %v, want nil", err)
	}
	return p
}

func TestGenerateInvalidScenario(t *testing.T) {
	s := smallScenario()
	s.Name = ""
	if _, err := s.Generate(); err == nil || err.Error() != "invalid scenario: name must not be empty" {
		t.Fatalf("Generate() = %v, want the validation error", err)
	}
}

func TestGenerateDeterministic(t *testing.T) {
	s := smallScenario()
	if first, second := marshal(t, generate(t, s)), marshal(t, generate(t, s)); !bytes.Equal(first, second) {
		t.Errorf("two generations of the same scenario+seed differ:\n%s\n---\n%s", first, second)
	}
	other := smallScenario()
	other.Seed = 43
	if bytes.Equal(marshal(t, generate(t, s)), marshal(t, generate(t, other))) {
		t.Error("seeds 42 and 43 produced identical plans")
	}
}

func TestGenerateGolden(t *testing.T) {
	got := marshal(t, generate(t, smallScenario()))

	path := filepath.Join("testdata", "golden", "small.plan.json")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatalf("writing golden file: %v", err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading golden file (run with -update to create it): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("generated plan differs from golden file %s; run with -update if the change is intended", path)
	}
}

// TestGenerateZeroCounts confirms the small profile with only its counts at 0
// yields a valid plan whose collections encode as [], never null.
func TestGenerateZeroCounts(t *testing.T) {
	s := smallScenario()
	s.Resources = Resources{}
	want := `{
  "scenario": "small",
  "seed": 42,
  "resourceClasses": [],
  "traits": [],
  "providers": [],
  "queries": [],
  "allocations": []
}
`
	if got := string(marshal(t, generate(t, s))); got != want {
		t.Errorf("plan JSON =\n%s\nwant\n%s", got, want)
	}
}

// deepScenario is a larger scenario than small, for the properties a handful of
// providers would not show.
func deepScenario() Scenario {
	s := smallScenario()
	s.Resources = Resources{ResourceClasses: 3, Traits: 6, Providers: 300, Allocations: 300, Queries: 300}
	s.Distribution.TreeDepth = Range{Min: 1, Max: 4}
	s.Distribution.InventoriesPerProvider = Range{Min: 1, Max: 3}
	s.Distribution.ResourcesPerQuery = Range{Min: 1, Max: 3}
	return s
}

// TestGenerateForest asserts the forest keeps to its ranges: the exact provider
// count, no tree deeper than tree_depth.max, no provider with more children
// than children_per_provider.max, and trees that are more than a root.
func TestGenerateForest(t *testing.T) {
	s := deepScenario()
	p := generate(t, s)
	if len(p.Providers) != s.Resources.Providers {
		t.Fatalf("%d providers, want %d", len(p.Providers), s.Resources.Providers)
	}
	children := make(map[string]int)
	for _, pr := range p.Providers {
		if pr.Parent != "" {
			children[pr.Parent]++
		}
	}
	for name, n := range children {
		if n > s.Distribution.ChildrenPerProvider.Max {
			t.Errorf("provider %s has %d children, want at most %d", name, n, s.Distribution.ChildrenPerProvider.Max)
		}
	}
	if got := slices.Max(p.Depths()); got != s.Distribution.TreeDepth.Max {
		t.Errorf("deepest provider is at depth %d, want %d", got, s.Distribution.TreeDepth.Max)
	}
}

// TestGenerateDepthOneIsFlat asserts a tree_depth of 1 yields roots only.
func TestGenerateDepthOneIsFlat(t *testing.T) {
	s := deepScenario()
	s.Distribution.TreeDepth = Range{Min: 1, Max: 1}
	for _, pr := range generate(t, s).Providers {
		if pr.Parent != "" {
			t.Fatalf("provider %s has parent %s in a scenario of depth 1", pr.Name, pr.Parent)
		}
	}
}

// TestGenerateUpdatesDrawAnotherTotal asserts every planned update stays in the
// total's range and names a total other than the current one. A two-value range
// makes a draw that forgot to exclude the current total collide at once.
func TestGenerateUpdatesDrawAnotherTotal(t *testing.T) {
	s := deepScenario()
	s.Distribution.InventoryTotal = Range{Min: 8, Max: 9}
	s.Distribution.InventoryUpdateRatio = 1
	s.Resources.Allocations = 100
	for _, pr := range generate(t, s).Providers {
		for _, inv := range pr.Inventories {
			if inv.Total+inv.UpdateTotalTo != 8+9 {
				t.Fatalf("provider %s updates %d to %d, want the other of 8 and 9", pr.Name, inv.Total, inv.UpdateTotalTo)
			}
		}
	}
}

// TestGenerateQueriesMatchAProvider asserts every query matches a provider that
// alone offers its classes, its amounts and its trait, and that a ratio of 1
// makes every query require one.
func TestGenerateQueriesMatchAProvider(t *testing.T) {
	s := deepScenario()
	s.Distribution.RequiredTraitRatio = 1
	p := generate(t, s)
	matches := func(q plan.CandidateQuery, pr plan.Provider) bool {
		for _, a := range q.Resources {
			if !slices.ContainsFunc(pr.Inventories, func(inv plan.Inventory) bool {
				return inv.ResourceClass == a.ResourceClass && inv.Capacity() >= a.Amount
			}) {
				return false
			}
		}
		for _, tr := range q.Required {
			if !slices.Contains(pr.Traits, tr) {
				return false
			}
		}
		return true
	}
	for _, q := range p.Queries {
		if len(q.Required) != 1 {
			t.Errorf("query %s requires %v, want one trait", q.Name, q.Required)
		}
		if !slices.ContainsFunc(p.Providers, func(pr plan.Provider) bool { return matches(q, pr) }) {
			t.Errorf("query %+v matches no provider", q)
		}
	}
}

// TestGenerateRequiredTraitWithoutAnyTrait asserts a query falls back to any
// provider, and requires nothing, when no provider carries a trait.
func TestGenerateRequiredTraitWithoutAnyTrait(t *testing.T) {
	s := smallScenario()
	s.Distribution.RequiredTraitRatio = 1
	s.Distribution.TraitsPerProvider = Range{}
	for _, q := range generate(t, s).Queries {
		if len(q.Required) != 0 {
			t.Errorf("query %s requires %v although no provider has a trait", q.Name, q.Required)
		}
	}
}

// TestGenerateClaimsWhatIsLeft asserts an allocation takes the inventories and
// the units that are left when it draws more, and that Generate names the
// allocation and the minimum once nothing is.
func TestGenerateClaimsWhatIsLeft(t *testing.T) {
	s := smallScenario()
	// One provider with one inventory of 8 units, claimed 3 at a time. The 2 units
	// left after two allocations are below the minimum, so they stay unclaimed.
	s.Resources = Resources{ResourceClasses: 1, Providers: 1, Allocations: 2}
	s.Distribution = Distribution{
		TreeDepth:              Range{Min: 1, Max: 1},
		InventoriesPerProvider: Range{Min: 1, Max: 1},
		InventoryTotal:         Range{Min: 8, Max: 8},
		ClaimsPerAllocation:    Range{Min: 2, Max: 2},
		AmountPerClaim:         Range{Min: 3, Max: 3},
	}
	for _, a := range generate(t, s).Allocations {
		if want := []plan.Claim{{Provider: "rp-0001", ResourceClass: "rc-0001", Amount: 3}}; !slices.Equal(a.Claims, want) {
			t.Errorf("%s claims %+v, want %+v", a.Name, a.Claims, want)
		}
	}

	s.Resources.Allocations = 3
	want := "allocation alloc-0003: no inventory has 3 unit(s) left; raise distribution.inventory_total or lower resources.allocations"
	if _, err := s.Generate(); err == nil || err.Error() != want {
		t.Errorf("Generate() = %v, want %q", err, want)
	}

	// With a minimum of 1 the third allocation gets the 2 units that are left.
	s.Distribution.AmountPerClaim.Min = 1
	s.Seed = 0
	for ; s.Seed < 1000; s.Seed++ {
		p, err := s.Generate()
		if err != nil {
			continue
		}
		var total int
		for _, a := range p.Allocations {
			total += a.Claims[0].Amount
		}
		if total == 8 {
			return
		}
	}
	t.Error("no seed below 1000 claimed the inventory down to its last unit")
}

// TestGenerateZeroRatiosDrawNothing asserts a ratio of 0 plans no update and no
// required trait, and takes nothing from the generator: a ratio too small to
// ever hit, which draws all the same, yields another plan.
func TestGenerateZeroRatiosDrawNothing(t *testing.T) {
	s := smallScenario()
	s.Distribution.InventoryUpdateRatio = 0
	s.Distribution.RequiredTraitRatio = 0
	p := generate(t, s)
	for _, pr := range p.Providers {
		if u := pr.Updates(); u != nil {
			t.Errorf("provider %s has updates %+v at ratio 0", pr.Name, u)
		}
	}
	for _, q := range p.Queries {
		if q.Required != nil {
			t.Errorf("query %s requires %v at ratio 0", q.Name, q.Required)
		}
	}
	drawing := s
	drawing.Distribution.InventoryUpdateRatio = 1e-12
	if bytes.Equal(marshal(t, p), marshal(t, generate(t, drawing))) {
		t.Error("a ratio of 0 and one that never hits yield the same plan, so ratio 0 draws")
	}
}

// TestGenerateNamesFollowOrder asserts the logical names of every kind.
func TestGenerateNamesFollowOrder(t *testing.T) {
	got := string(marshal(t, generate(t, smallScenario())))
	for _, want := range []string{"rc-0002", "tr-0004", "rp-0010", "query-0010", "alloc-0010"} {
		if !strings.Contains(got, `"name": "`+want+`"`) {
			t.Errorf("plan names no %s", want)
		}
	}
}
