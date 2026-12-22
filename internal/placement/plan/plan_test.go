package plan

import (
	"encoding/json"
	"slices"
	"testing"
)

// wellFormed is a small valid plan the tests mutate into malformed variants. It
// holds two trees: rp-0001 with child rp-0002 and grandchild rp-0003, and
// rp-0004 alone.
func wellFormed() *Plan {
	return &Plan{
		Scenario:        "t",
		Seed:            1,
		ResourceClasses: []ResourceClass{{Name: "rc-0001"}, {Name: "rc-0002"}},
		Traits:          []Trait{{Name: "tr-0001"}, {Name: "tr-0002"}},
		Providers: []Provider{
			{Name: "rp-0001", Inventories: []Inventory{
				{ResourceClass: "rc-0001", Total: 10},
				{ResourceClass: "rc-0002", Total: 8, UpdateTotalTo: 20},
			}, Traits: []string{"tr-0001", "tr-0002"}},
			{Name: "rp-0002", Parent: "rp-0001", Inventories: []Inventory{
				{ResourceClass: "rc-0001", Total: 20, UpdateTotalTo: 6},
			}},
			{Name: "rp-0003", Parent: "rp-0002", Inventories: []Inventory{{ResourceClass: "rc-0002", Total: 5}}},
			{Name: "rp-0004", Inventories: []Inventory{{ResourceClass: "rc-0002", Total: 5}}},
		},
		Queries: []CandidateQuery{
			{Name: "query-0001", Resources: []Amount{{ResourceClass: "rc-0001", Amount: 2}, {ResourceClass: "rc-0002", Amount: 1}}, Required: []string{"tr-0001"}},
			{Name: "query-0002", Resources: []Amount{{ResourceClass: "rc-0002", Amount: 1}}},
		},
		Allocations: []Allocation{
			{Name: "alloc-0001", Claims: []Claim{
				{Provider: "rp-0001", ResourceClass: "rc-0001", Amount: 4},
				{Provider: "rp-0002", ResourceClass: "rc-0001", Amount: 5},
			}},
			{Name: "alloc-0002", Claims: []Claim{{Provider: "rp-0001", ResourceClass: "rc-0001", Amount: 6}}},
		},
	}
}

// TestValidate asserts Validate accepts the well-formed plan and rejects each
// malformed variant with the exact error naming the offender.
func TestValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Plan)
		// wantErr is the exact expected error; empty means valid.
		wantErr string
	}{
		{name: "valid", mutate: func(*Plan) {}},
		{name: "empty plan", mutate: func(p *Plan) { *p = Plan{Scenario: "t"} }},
		{name: "provider without inventories", mutate: func(p *Plan) { p.Providers[3].Inventories = nil }},
		{name: "claims fill the capacity", mutate: func(p *Plan) { p.Allocations[0].Claims[1].Amount = 6 }},

		{name: "empty class name", mutate: func(p *Plan) { p.ResourceClasses[1].Name = "" }, wantErr: "resource class has an empty name"},
		{name: "duplicate class name", mutate: func(p *Plan) { p.ResourceClasses[1].Name = "rc-0001" }, wantErr: `duplicate resource class name "rc-0001"`},
		{name: "empty trait name", mutate: func(p *Plan) { p.Traits[1].Name = "" }, wantErr: "trait has an empty name"},
		{name: "duplicate trait name", mutate: func(p *Plan) { p.Traits[1].Name = "tr-0001" }, wantErr: `duplicate trait name "tr-0001"`},
		{name: "empty provider name", mutate: func(p *Plan) { p.Providers[3].Name = "" }, wantErr: "provider has an empty name"},
		{name: "duplicate provider name", mutate: func(p *Plan) { p.Providers[3].Name = "rp-0001" }, wantErr: `duplicate provider name "rp-0001"`},
		{name: "empty query name", mutate: func(p *Plan) { p.Queries[1].Name = "" }, wantErr: "query has an empty name"},
		{name: "duplicate query name", mutate: func(p *Plan) { p.Queries[1].Name = "query-0001" }, wantErr: `duplicate query name "query-0001"`},
		{name: "empty allocation name", mutate: func(p *Plan) { p.Allocations[1].Name = "" }, wantErr: "allocation has an empty name"},
		{name: "duplicate allocation name", mutate: func(p *Plan) { p.Allocations[1].Name = "alloc-0001" }, wantErr: `duplicate allocation name "alloc-0001"`},

		{name: "dangling parent", mutate: func(p *Plan) { p.Providers[1].Parent = "rp-0099" }, wantErr: `provider "rp-0002" names parent "rp-0099", which no earlier provider has`},
		{name: "child before its parent", mutate: func(p *Plan) { p.Providers[0].Parent = "rp-0004" }, wantErr: `provider "rp-0001" names parent "rp-0004", which no earlier provider has`},
		{name: "provider as its own parent", mutate: func(p *Plan) { p.Providers[3].Parent = "rp-0004" }, wantErr: `provider "rp-0004" names parent "rp-0004", which no earlier provider has`},
		{name: "inventory of an unknown class", mutate: func(p *Plan) { p.Providers[3].Inventories[0].ResourceClass = "rc-0099" }, wantErr: `provider "rp-0004" has an inventory of unknown resource class "rc-0099"`},
		{name: "second inventory of a class", mutate: func(p *Plan) { p.Providers[0].Inventories[1].ResourceClass = "rc-0001" }, wantErr: `provider "rp-0001" has more than one inventory of resource class "rc-0001"`},
		{name: "zero total", mutate: func(p *Plan) { p.Providers[3].Inventories[0].Total = 0 }, wantErr: `provider "rp-0004" has a total of 0 for resource class "rc-0002", want at least 1`},
		{name: "negative update", mutate: func(p *Plan) { p.Providers[3].Inventories[0].UpdateTotalTo = -1 }, wantErr: `provider "rp-0004" updates the total of resource class "rc-0002" to -1, want at least 1`},
		{name: "unknown trait on a provider", mutate: func(p *Plan) { p.Providers[0].Traits[1] = "tr-0099" }, wantErr: `provider "rp-0001" names unknown trait "tr-0099"`},
		{name: "repeated trait on a provider", mutate: func(p *Plan) { p.Providers[0].Traits[1] = "tr-0001" }, wantErr: `provider "rp-0001" names trait "tr-0001" more than once`},

		{name: "query without resources", mutate: func(p *Plan) { p.Queries[1].Resources = nil }, wantErr: `query "query-0002" asks for no resources`},
		{name: "query for an unknown class", mutate: func(p *Plan) { p.Queries[1].Resources[0].ResourceClass = "rc-0099" }, wantErr: `query "query-0002" asks for unknown resource class "rc-0099"`},
		{name: "query naming a class twice", mutate: func(p *Plan) { p.Queries[0].Resources[1].ResourceClass = "rc-0001" }, wantErr: `query "query-0001" names resource class "rc-0001" more than once`},
		{name: "query for zero units", mutate: func(p *Plan) { p.Queries[1].Resources[0].Amount = 0 }, wantErr: `query "query-0002" asks for 0 of resource class "rc-0002", want at least 1`},
		{name: "query for an unknown trait", mutate: func(p *Plan) { p.Queries[0].Required[0] = "tr-0099" }, wantErr: `query "query-0001" names unknown trait "tr-0099"`},

		{name: "allocation without claims", mutate: func(p *Plan) { p.Allocations[1].Claims = nil }, wantErr: `allocation "alloc-0002" claims nothing`},
		{name: "claim on an unknown provider", mutate: func(p *Plan) { p.Allocations[1].Claims[0].Provider = "rp-0099" }, wantErr: `allocation "alloc-0002" claims resource class "rc-0001" on provider "rp-0099", which has no such inventory`},
		{name: "claim on a missing inventory", mutate: func(p *Plan) { p.Allocations[1].Claims[0].Provider = "rp-0003" }, wantErr: `allocation "alloc-0002" claims resource class "rc-0001" on provider "rp-0003", which has no such inventory`},
		{name: "repeated pair in one allocation", mutate: func(p *Plan) { p.Allocations[0].Claims[1].Provider = "rp-0001" }, wantErr: `allocation "alloc-0001" claims resource class "rc-0001" on provider "rp-0001" more than once`},
		{name: "claim of zero units", mutate: func(p *Plan) { p.Allocations[1].Claims[0].Amount = 0 }, wantErr: `allocation "alloc-0002" claims 0 of resource class "rc-0001" on provider "rp-0001", want at least 1`},
		{name: "claims of two allocations above the total", mutate: func(p *Plan) { p.Allocations[1].Claims[0].Amount = 7 }, wantErr: `allocation "alloc-0002" claims 7 of resource class "rc-0001" on provider "rp-0001", which has 6 left`},
		{name: "claim above the smaller total", mutate: func(p *Plan) { p.Allocations[0].Claims[1].Amount = 7 }, wantErr: `allocation "alloc-0001" claims 7 of resource class "rc-0001" on provider "rp-0002", which has 6 left`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := wellFormed()
			tc.mutate(p)
			err := p.Validate()
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("Validate() = %v, want nil", err)
			case tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr):
				t.Fatalf("Validate() = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// TestCapacity asserts an inventory offers the smaller of its two totals, and
// its only total when it is never updated.
func TestCapacity(t *testing.T) {
	for _, tc := range []struct {
		inv  Inventory
		want int
	}{
		{Inventory{Total: 10}, 10},
		{Inventory{Total: 10, UpdateTotalTo: 4}, 4},
		{Inventory{Total: 10, UpdateTotalTo: 40}, 10},
	} {
		if got := tc.inv.Capacity(); got != tc.want {
			t.Errorf("%+v.Capacity() = %d, want %d", tc.inv, got, tc.want)
		}
	}
}

// TestUpdates asserts only the marked inventories are returned, in plan order.
func TestUpdates(t *testing.T) {
	p := wellFormed()
	if got, want := p.Providers[0].Updates(), []Inventory{{ResourceClass: "rc-0002", Total: 8, UpdateTotalTo: 20}}; !slices.Equal(got, want) {
		t.Errorf("Updates() = %+v, want %+v", got, want)
	}
	if got := p.Providers[3].Updates(); got != nil {
		t.Errorf("Updates() of a provider without any = %+v, want nil", got)
	}
}

// TestDepths asserts a root has depth 1 and a child one more than its parent.
func TestDepths(t *testing.T) {
	if got, want := wellFormed().Depths(), []int{1, 2, 3, 1}; !slices.Equal(got, want) {
		t.Errorf("Depths() = %v, want %v", got, want)
	}
}

// TestSummary pins the dry-run preview, including one line per tree depth.
func TestSummary(t *testing.T) {
	want := `Plan for scenario "t" (seed 1)
  resource classes:   2
  traits:             2
  providers:          4
    at depth 1:       2
    at depth 2:       1
    at depth 3:       1
  inventories:        5
  inventory updates:  2
  candidate queries:  2
  allocations:        2 (3 claims)
`
	if got := wellFormed().Summary(); got != want {
		t.Errorf("Summary() =\n%s\nwant\n%s", got, want)
	}
}

// TestJSONOmitsUnsetFields asserts a root carries no parent key and an
// inventory without an update no updateTotalTo key.
func TestJSONOmitsUnsetFields(t *testing.T) {
	got, err := json.Marshal(wellFormed().Providers[3])
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"name":"rp-0004","inventories":[{"resourceClass":"rc-0002","total":5}]}`; string(got) != want {
		t.Errorf("provider JSON = %s, want %s", got, want)
	}
}
