// Package plan defines the expanded, fully-enumerated set of Placement objects
// (custom resource classes and traits, a forest of nested resource providers
// with inventories, allocation-candidate queries, and allocations): the
// expected-state source of truth produced deterministically from a scenario
// plus a seed. Like the other services' plans it is pure data: every collection
// is a slice (never a map) so that encoding the plan to JSON yields
// byte-identical output for the same input. Names are logical; the client
// derives every cloud name and UUID from them and the run id.
package plan

import (
	"fmt"
	"strings"
)

// Plan is the fully-expanded expected state for one Placement run. Scenario and
// Seed record the provenance that produced it. Providers reference their
// parent, their classes and their traits, queries reference classes and traits,
// and claims reference a provider's inventory, all by logical name, resolved by
// Validate. A parent always precedes its children.
type Plan struct {
	Scenario        string           `json:"scenario"`
	Seed            int64            `json:"seed"`
	ResourceClasses []ResourceClass  `json:"resourceClasses"`
	Traits          []Trait          `json:"traits"`
	Providers       []Provider       `json:"providers"`
	Queries         []CandidateQuery `json:"queries"`
	Allocations     []Allocation     `json:"allocations"`
}

// ResourceClass is one custom resource class.
type ResourceClass struct {
	Name string `json:"name"`
}

// Trait is one custom trait.
type Trait struct {
	Name string `json:"name"`
}

// Provider is one resource provider. Parent is the logical name of its parent,
// empty for the root of a tree. It holds at most one inventory per class.
type Provider struct {
	Name        string      `json:"name"`
	Parent      string      `json:"parent,omitempty"`
	Inventories []Inventory `json:"inventories"`
	Traits      []string    `json:"traits,omitempty"`
}

// Updates returns the provider's inventories the plan marks for an in-place
// change of their total, in plan order.
func (pr Provider) Updates() []Inventory {
	var out []Inventory
	for _, inv := range pr.Inventories {
		if inv.UpdateTotalTo > 0 {
			out = append(out, inv)
		}
	}
	return out
}

// Inventory is what a provider offers of one resource class. UpdateTotalTo is
// the total a later update sets, or 0 when the inventory is never updated.
type Inventory struct {
	ResourceClass string `json:"resourceClass"`
	Total         int    `json:"total"`
	UpdateTotalTo int    `json:"updateTotalTo,omitempty"`
}

// Capacity is the number of units the plan may claim from the inventory: the
// smaller of its two totals, so a planned update never takes the total below
// what is claimed, or Total when it is never updated.
func (inv Inventory) Capacity() int {
	if inv.UpdateTotalTo > 0 {
		return min(inv.Total, inv.UpdateTotalTo)
	}
	return inv.Total
}

// Amount is a quantity of one resource class.
type Amount struct {
	ResourceClass string `json:"resourceClass"`
	Amount        int    `json:"amount"`
}

// CandidateQuery is one allocation-candidate query: the amounts a candidate
// must offer and the traits it must carry.
type CandidateQuery struct {
	Name      string   `json:"name"`
	Resources []Amount `json:"resources"`
	Required  []string `json:"required,omitempty"`
}

// Claim is the quantity of one provider's inventory an allocation consumes.
type Claim struct {
	Provider      string `json:"provider"`
	ResourceClass string `json:"resourceClass"`
	Amount        int    `json:"amount"`
}

// Allocation is everything one consumer claims, on one or more providers.
type Allocation struct {
	Name   string  `json:"name"`
	Claims []Claim `json:"claims"`
}

// inventoryKey names one provider's inventory of one class.
type inventoryKey struct{ provider, class string }

// Validate checks the plan for well-formedness: names are non-empty and unique
// within their kind, every parent, class, trait and claimed inventory resolves,
// a parent precedes its children, totals and amounts are positive, every query
// and allocation has at least one entry (Placement deletes a consumer that is
// written without allocations), no provider, query or allocation names the same
// thing twice, and the claims on an inventory fit its Capacity. Empty
// collections are valid. It returns an error naming the first offender.
func (p *Plan) Validate() error {
	classes := make(map[string]bool, len(p.ResourceClasses))
	for _, rc := range p.ResourceClasses {
		if err := addName(classes, "resource class", rc.Name); err != nil {
			return err
		}
	}
	traits := make(map[string]bool, len(p.Traits))
	for _, tr := range p.Traits {
		if err := addName(traits, "trait", tr.Name); err != nil {
			return err
		}
	}

	left, err := p.validateProviders(classes, traits)
	if err != nil {
		return err
	}
	if err := p.validateQueries(classes, traits); err != nil {
		return err
	}
	return p.validateAllocations(left)
}

// validateProviders checks the forest and returns the capacity of every
// inventory in it.
func (p *Plan) validateProviders(classes, traits map[string]bool) (map[inventoryKey]int, error) {
	seen := make(map[string]bool, len(p.Providers))
	capacity := make(map[inventoryKey]int)
	for _, pr := range p.Providers {
		// Checked before the name is added, so a provider is not its own parent.
		if pr.Parent != "" && !seen[pr.Parent] {
			return nil, fmt.Errorf("provider %q names parent %q, which no earlier provider has", pr.Name, pr.Parent)
		}
		if err := addName(seen, "provider", pr.Name); err != nil {
			return nil, err
		}
		for _, inv := range pr.Inventories {
			if !classes[inv.ResourceClass] {
				return nil, fmt.Errorf("provider %q has an inventory of unknown resource class %q", pr.Name, inv.ResourceClass)
			}
			key := inventoryKey{pr.Name, inv.ResourceClass}
			if _, ok := capacity[key]; ok {
				return nil, fmt.Errorf("provider %q has more than one inventory of resource class %q", pr.Name, inv.ResourceClass)
			}
			if inv.Total < 1 {
				return nil, fmt.Errorf("provider %q has a total of %d for resource class %q, want at least 1", pr.Name, inv.Total, inv.ResourceClass)
			}
			if inv.UpdateTotalTo < 0 {
				return nil, fmt.Errorf("provider %q updates the total of resource class %q to %d, want at least 1", pr.Name, inv.ResourceClass, inv.UpdateTotalTo)
			}
			capacity[key] = inv.Capacity()
		}
		if err := checkRefs(fmt.Sprintf("provider %q", pr.Name), pr.Traits, traits); err != nil {
			return nil, err
		}
	}
	return capacity, nil
}

// validateQueries checks every candidate query.
func (p *Plan) validateQueries(classes, traits map[string]bool) error {
	names := make(map[string]bool, len(p.Queries))
	for _, q := range p.Queries {
		if err := addName(names, "query", q.Name); err != nil {
			return err
		}
		if len(q.Resources) == 0 {
			return fmt.Errorf("query %q asks for no resources", q.Name)
		}
		asked := make(map[string]bool, len(q.Resources))
		for _, a := range q.Resources {
			if !classes[a.ResourceClass] {
				return fmt.Errorf("query %q asks for unknown resource class %q", q.Name, a.ResourceClass)
			}
			if asked[a.ResourceClass] {
				return fmt.Errorf("query %q names resource class %q more than once", q.Name, a.ResourceClass)
			}
			asked[a.ResourceClass] = true
			if a.Amount < 1 {
				return fmt.Errorf("query %q asks for %d of resource class %q, want at least 1", q.Name, a.Amount, a.ResourceClass)
			}
		}
		if err := checkRefs(fmt.Sprintf("query %q", q.Name), q.Required, traits); err != nil {
			return err
		}
	}
	return nil
}

// validateAllocations checks every allocation, taking what it claims off left.
func (p *Plan) validateAllocations(left map[inventoryKey]int) error {
	names := make(map[string]bool, len(p.Allocations))
	for _, a := range p.Allocations {
		if err := addName(names, "allocation", a.Name); err != nil {
			return err
		}
		if len(a.Claims) == 0 {
			return fmt.Errorf("allocation %q claims nothing", a.Name)
		}
		claimed := make(map[inventoryKey]bool, len(a.Claims))
		for _, cl := range a.Claims {
			key := inventoryKey{cl.Provider, cl.ResourceClass}
			free, ok := left[key]
			if !ok {
				return fmt.Errorf("allocation %q claims resource class %q on provider %q, which has no such inventory", a.Name, cl.ResourceClass, cl.Provider)
			}
			if claimed[key] {
				return fmt.Errorf("allocation %q claims resource class %q on provider %q more than once", a.Name, cl.ResourceClass, cl.Provider)
			}
			claimed[key] = true
			if cl.Amount < 1 {
				return fmt.Errorf("allocation %q claims %d of resource class %q on provider %q, want at least 1", a.Name, cl.Amount, cl.ResourceClass, cl.Provider)
			}
			if cl.Amount > free {
				return fmt.Errorf("allocation %q claims %d of resource class %q on provider %q, which has %d left", a.Name, cl.Amount, cl.ResourceClass, cl.Provider, free)
			}
			left[key] = free - cl.Amount
		}
	}
	return nil
}

// addName adds name to names, refusing an empty or repeated one.
func addName(names map[string]bool, what, name string) error {
	if name == "" {
		return fmt.Errorf("%s has an empty name", what)
	}
	if names[name] {
		return fmt.Errorf("duplicate %s name %q", what, name)
	}
	names[name] = true
	return nil
}

// checkRefs checks that every trait owner names exists and is named once.
func checkRefs(owner string, refs []string, traits map[string]bool) error {
	seen := make(map[string]bool, len(refs))
	for _, tr := range refs {
		if !traits[tr] {
			return fmt.Errorf("%s names unknown trait %q", owner, tr)
		}
		if seen[tr] {
			return fmt.Errorf("%s names trait %q more than once", owner, tr)
		}
		seen[tr] = true
	}
	return nil
}

// Depths returns the depth of each provider in its tree, in plan order, with 1
// for a root. It relies on a parent preceding its children, as Validate
// requires.
func (p *Plan) Depths() []int {
	depths := make([]int, len(p.Providers))
	byName := make(map[string]int, len(p.Providers))
	for i, pr := range p.Providers {
		depths[i] = byName[pr.Parent] + 1
		byName[pr.Name] = depths[i]
	}
	return depths
}

// Summary returns a deterministic, human-readable count of the plan, used by
// "placement apply --dry-run" to preview a scenario without touching a cloud.
func (p *Plan) Summary() string {
	var perDepth []int
	for _, d := range p.Depths() {
		for len(perDepth) < d {
			perDepth = append(perDepth, 0)
		}
		perDepth[d-1]++
	}
	var inventories, updates, claims int
	for _, pr := range p.Providers {
		inventories += len(pr.Inventories)
		updates += len(pr.Updates())
	}
	for _, a := range p.Allocations {
		claims += len(a.Claims)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Plan for scenario %q (seed %d)\n", p.Scenario, p.Seed)
	fmt.Fprintf(&b, "  resource classes:   %d\n", len(p.ResourceClasses))
	fmt.Fprintf(&b, "  traits:             %d\n", len(p.Traits))
	fmt.Fprintf(&b, "  providers:          %d\n", len(p.Providers))
	for i, n := range perDepth {
		fmt.Fprintf(&b, "    at depth %d:       %d\n", i+1, n)
	}
	fmt.Fprintf(&b, "  inventories:        %d\n", inventories)
	fmt.Fprintf(&b, "  inventory updates:  %d\n", updates)
	fmt.Fprintf(&b, "  candidate queries:  %d\n", len(p.Queries))
	fmt.Fprintf(&b, "  allocations:        %d (%d claims)\n", len(p.Allocations), claims)
	return b.String()
}
