package scenario

import (
	"fmt"
	"math/rand"
	"slices"

	"github.com/B42Labs/dizzy/internal/placement/plan"
)

// Generate expands the scenario and its seed into a fully-enumerated plan. The
// same scenario and seed always produce a byte-identical plan: the generator
// draws from math/rand v1 (whose sequence is frozen for compatibility) in a
// fixed order and emits every collection in a fixed order. The returned plan is
// validated before it is handed back. Every slice is allocated non-nil, so an
// empty collection encodes as [] rather than null.
//
// The draw order is fixed:
//
//  1. Classes rc-%04d and traits tr-%04d draw nothing.
//  2. The forest. While providers are left, a root starts a tree, which draws
//     its depth and is walked breadth first: each provider above that depth
//     draws its child count, capped by the providers left. Providers rp-%04d
//     are named in the order they are added.
//  3. Each provider draws its number of inventories and a permutation of the
//     classes, whose first indices, sorted, name the classes. Each inventory
//     draws its total and, only when inventory_update_ratio > 0, the update
//     decision and, when it is updated, a new total from the range without the
//     current one. The provider then draws its number of traits and a
//     permutation of the traits, used the same way.
//  4. Each query query-%04d draws, only when required_trait_ratio > 0, whether
//     it requires a trait. It draws an anchor provider, among those with a trait
//     when it requires one and any provider has one, among all otherwise. It
//     then draws its number of resources, capped by the anchor's inventories, a
//     permutation of those, used the same way, an amount for each, and, when it
//     requires a trait, one of the anchor's. A query therefore always matches
//     at least its anchor in an unclaimed forest.
//  5. Each allocation alloc-%04d draws its number of claims, then that many
//     distinct inventories by a partial Fisher-Yates shuffle over those with at
//     least amount_per_claim.min units left, then an amount for each, capped by
//     what is left. It claims what there is when fewer inventories are left than
//     it drew, and Generate fails when none is.
func (s Scenario) Generate() (*plan.Plan, error) {
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("invalid scenario: %w", err)
	}

	rng := rand.New(rand.NewSource(s.Seed))
	p := &plan.Plan{
		Scenario:        s.Name,
		Seed:            s.Seed,
		ResourceClasses: make([]plan.ResourceClass, 0, s.Resources.ResourceClasses),
		Traits:          make([]plan.Trait, 0, s.Resources.Traits),
		Queries:         make([]plan.CandidateQuery, 0, s.Resources.Queries),
	}
	for i := range s.Resources.ResourceClasses {
		p.ResourceClasses = append(p.ResourceClasses, plan.ResourceClass{Name: fmt.Sprintf("rc-%04d", i+1)})
	}
	for i := range s.Resources.Traits {
		p.Traits = append(p.Traits, plan.Trait{Name: fmt.Sprintf("tr-%04d", i+1)})
	}

	p.Providers = s.growForest(rng)
	for i := range p.Providers {
		s.stock(rng, &p.Providers[i], p)
	}

	// withTraits indexes the providers a query that requires a trait can anchor
	// on.
	var withTraits []int
	for i, pr := range p.Providers {
		if len(pr.Traits) > 0 {
			withTraits = append(withTraits, i)
		}
	}
	for i := range s.Resources.Queries {
		q := s.drawQuery(rng, p.Providers, withTraits)
		q.Name = fmt.Sprintf("query-%04d", i+1)
		p.Queries = append(p.Queries, q)
	}

	var err error
	if p.Allocations, err = s.drawAllocations(rng, p.Providers); err != nil {
		return nil, err
	}

	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("generated plan failed validation: %w", err)
	}
	return p, nil
}

// growForest draws the shape of the forest, step 2 of Generate's order. A
// parent always precedes its children in the returned slice.
func (s Scenario) growForest(rng *rand.Rand) []plan.Provider {
	total := s.Resources.Providers
	providers := make([]plan.Provider, 0, total)
	depths := make([]int, 0, total)
	add := func(parent string, depth int) {
		providers = append(providers, plan.Provider{Name: fmt.Sprintf("rp-%04d", len(providers)+1), Parent: parent})
		depths = append(depths, depth)
	}
	for len(providers) < total {
		root := len(providers)
		add("", 1)
		depth := randRange(rng, s.Distribution.TreeDepth)
		// The tree's providers follow its root in the slice, so walking the slice
		// from there visits the tree breadth first while it grows.
		for i := root; i < len(providers); i++ {
			if depths[i] >= depth {
				break // breadth first, so every later provider is as deep
			}
			children := min(randRange(rng, s.Distribution.ChildrenPerProvider), total-len(providers))
			for range children {
				add(providers[i].Name, depths[i]+1)
			}
		}
	}
	return providers
}

// stock draws one provider's inventories and traits, step 3 of Generate's
// order.
func (s Scenario) stock(rng *rand.Rand, pr *plan.Provider, p *plan.Plan) {
	d := s.Distribution
	classes := pick(rng, randRange(rng, d.InventoriesPerProvider), len(p.ResourceClasses))
	pr.Inventories = make([]plan.Inventory, 0, len(classes))
	for _, c := range classes {
		inv := plan.Inventory{ResourceClass: p.ResourceClasses[c].Name, Total: randRange(rng, d.InventoryTotal)}
		if d.InventoryUpdateRatio > 0 && rng.Float64() < d.InventoryUpdateRatio {
			// Validate guarantees at least two totals in the range. Drawing from one
			// fewer and stepping over the current one leaves the others uniform.
			inv.UpdateTotalTo = d.InventoryTotal.Min + rng.Intn(d.InventoryTotal.Max-d.InventoryTotal.Min)
			if inv.UpdateTotalTo >= inv.Total {
				inv.UpdateTotalTo++
			}
		}
		pr.Inventories = append(pr.Inventories, inv)
	}
	for _, t := range pick(rng, randRange(rng, d.TraitsPerProvider), len(p.Traits)) {
		pr.Traits = append(pr.Traits, p.Traits[t].Name)
	}
}

// drawQuery draws one unnamed query, step 4 of Generate's order.
func (s Scenario) drawQuery(rng *rand.Rand, providers []plan.Provider, withTraits []int) plan.CandidateQuery {
	d := s.Distribution
	wantTrait := d.RequiredTraitRatio > 0 && rng.Float64() < d.RequiredTraitRatio
	var anchor plan.Provider
	if wantTrait && len(withTraits) > 0 {
		anchor = providers[withTraits[rng.Intn(len(withTraits))]]
	} else {
		anchor = providers[rng.Intn(len(providers))]
	}

	n := min(randRange(rng, d.ResourcesPerQuery), len(anchor.Inventories))
	q := plan.CandidateQuery{Resources: make([]plan.Amount, 0, n)}
	for _, i := range pick(rng, n, len(anchor.Inventories)) {
		q.Resources = append(q.Resources, plan.Amount{ResourceClass: anchor.Inventories[i].ResourceClass, Amount: randRange(rng, d.AmountPerClaim)})
	}
	if wantTrait && len(anchor.Traits) > 0 {
		q.Required = []string{anchor.Traits[rng.Intn(len(anchor.Traits))]}
	}
	return q
}

// openInventory is one provider's inventory with units left to claim.
type openInventory struct {
	provider, class string
	left            int
}

// drawAllocations draws every allocation, step 5 of Generate's order.
func (s Scenario) drawAllocations(rng *rand.Rand, providers []plan.Provider) ([]plan.Allocation, error) {
	d := s.Distribution
	allocations := make([]plan.Allocation, 0, s.Resources.Allocations)

	// Validate keeps amount_per_claim.max within inventory_total.min, so every
	// inventory starts open.
	var open []openInventory
	for _, pr := range providers {
		for _, inv := range pr.Inventories {
			open = append(open, openInventory{pr.Name, inv.ResourceClass, inv.Capacity()})
		}
	}

	for i := range s.Resources.Allocations {
		a := plan.Allocation{Name: fmt.Sprintf("alloc-%04d", i+1)}
		n := randRange(rng, d.ClaimsPerAllocation)
		if len(open) == 0 {
			return nil, fmt.Errorf("allocation %s: no inventory has %d unit(s) left; raise distribution.inventory_total or lower resources.allocations", a.Name, d.AmountPerClaim.Min)
		}
		n = min(n, len(open))
		for j := range n {
			k := j + rng.Intn(len(open)-j)
			open[j], open[k] = open[k], open[j]
		}
		a.Claims = make([]plan.Claim, 0, n)
		for j := range n {
			amount := min(randRange(rng, d.AmountPerClaim), open[j].left)
			open[j].left -= amount
			a.Claims = append(a.Claims, plan.Claim{Provider: open[j].provider, ResourceClass: open[j].class, Amount: amount})
		}
		// Only the first n can have run out. Going backwards, the last entry that
		// fills a gap has already been checked or was not claimed from.
		for j := n - 1; j >= 0; j-- {
			if open[j].left < d.AmountPerClaim.Min {
				open[j] = open[len(open)-1]
				open = open[:len(open)-1]
			}
		}
		allocations = append(allocations, a)
	}
	return allocations, nil
}

// pick draws a permutation of [0, of) and returns its first n indices, sorted.
// Validate caps every n at the count it picks from.
func pick(rng *rand.Rand, n, of int) []int {
	idx := rng.Perm(of)[:n]
	slices.Sort(idx)
	return idx
}

// randRange returns a uniformly random integer in the inclusive interval
// [r.Min, r.Max]. The caller guarantees r.Min <= r.Max via Scenario.Validate.
func randRange(rng *rand.Rand, r Range) int {
	return r.Min + rng.Intn(r.Max-r.Min+1)
}
