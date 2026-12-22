// Package scenario defines the human-authored YAML scenario format for
// Placement (the resource class, trait, provider, allocation, and query counts,
// the ranges and ratios that shape the provider trees, their inventories, the
// queries and the claims, the seed, and the optional chaos block of the churn
// mode) and the deterministic generator that expands a scenario plus its seed
// into a fully-enumerated plan. The same scenario and seed always yield a
// byte-identical plan. Placement gets its own scenario schema rather than
// sharing another service's: the services share no resources, and separate
// schemas keep yaml.UnmarshalStrict failing loudly on a typo in any of them.
package scenario

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v2"
)

// Scenario is the parametrized description of a desired Placement workload. It
// is parsed from YAML, validated, optionally overridden via Set, and expanded
// into a plan by Generate. Every object is synthetic, so a run references no
// pre-existing provider, class, or trait.
type Scenario struct {
	Name         string       `yaml:"name"`
	Seed         int64        `yaml:"seed"`
	Resources    Resources    `yaml:"resources"`
	Distribution Distribution `yaml:"distribution"`
	// Chaos, when present, configures the random churn/soak mode (the placement
	// chaos subcommand). It is a pointer so an absent block stays nil and apply
	// and generate ignore it entirely. It mirrors the other services' scenario
	// chaos blocks, duplicated by design so a typo in any service's scenario
	// keeps failing loudly.
	Chaos *Chaos `yaml:"chaos,omitempty"`
}

// Chaos holds the churn-mode knobs read from a scenario's chaos block. Every
// field has a corresponding chaos CLI flag that overrides it; an unset field
// falls back to the command's default. Duration is intentionally not required
// here (a flag may supply it); the merged "duration must be set" check lives in
// the command.
//
// QueryRatio and LifecycleRatio are the Placement-specific knobs: the per-step
// probability of one allocation-candidate query, and that of updating the
// inventory totals of one live provider. Both are pointers so an omitted key
// (nil) falls back to the command's default while an explicit 0 switches the
// draw off. The query is drawn first, so an update is drawn only on the steps
// that draw no query.
//
// BucketWidth is the width of one time bucket of a run without an end, which
// only --duration 0 selects; zero means unset, and a bounded run ignores it.
type Chaos struct {
	Duration       Duration `yaml:"duration"`
	Interval       Interval `yaml:"interval"`
	Parallel       Parallel `yaml:"parallel"`
	ChurnRatio     float64  `yaml:"churn_ratio"`
	TargetFill     float64  `yaml:"target_fill"`
	QueryRatio     *float64 `yaml:"query_ratio"`
	LifecycleRatio *float64 `yaml:"lifecycle_ratio"`
	BucketWidth    Duration `yaml:"bucket_width"`
}

// Interval is the random delay range between scheduled churn actions.
type Interval struct {
	Min Duration `yaml:"min"`
	Max Duration `yaml:"max"`
}

// Parallel bounds the fan-out of a churn tick: the actual number of actions
// launched per tick is drawn randomly in [1, Max].
type Parallel struct {
	Max int `yaml:"max"`
}

// Duration is a time.Duration that decodes from a Go duration string (e.g.
// "30m", "200ms") under strict YAML, since yaml.v2 has no native duration
// decoding.
type Duration time.Duration

// UnmarshalYAML decodes a Go duration string into a Duration.
func (d *Duration) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("parsing duration %q: %w", s, err)
	}
	*d = Duration(parsed)
	return nil
}

// Resources holds the fixed counts of objects to create: custom resource
// classes and traits, resource providers across all trees, consumers with an
// allocation, and allocation-candidate queries.
type Resources struct {
	ResourceClasses int `yaml:"resource_classes"`
	Traits          int `yaml:"traits"`
	Providers       int `yaml:"providers"`
	Allocations     int `yaml:"allocations"`
	Queries         int `yaml:"queries"`
}

// Distribution holds the ranges and ratios that shape the provider trees, what
// each provider offers, and what the queries and claims ask for.
type Distribution struct {
	// ChildrenPerProvider is the child count drawn per provider above its
	// tree's depth.
	ChildrenPerProvider Range `yaml:"children_per_provider"`
	// TreeDepth is the depth drawn per tree; 1 is a root without children.
	TreeDepth Range `yaml:"tree_depth"`
	// InventoriesPerProvider is the number of distinct classes drawn per
	// provider.
	InventoriesPerProvider Range `yaml:"inventories_per_provider"`
	// InventoryTotal is the total drawn per inventory, and again per planned
	// update.
	InventoryTotal Range `yaml:"inventory_total"`
	// TraitsPerProvider is the number of distinct traits drawn per provider.
	TraitsPerProvider Range `yaml:"traits_per_provider"`
	// ResourcesPerQuery is the number of distinct classes drawn per query.
	ResourcesPerQuery Range `yaml:"resources_per_query"`
	// ClaimsPerAllocation is the number of (provider, class) pairs one consumer
	// claims.
	ClaimsPerAllocation Range `yaml:"claims_per_allocation"`
	// AmountPerClaim is the amount drawn per claim, and per class of a query.
	AmountPerClaim Range `yaml:"amount_per_claim"`
	// RequiredTraitRatio is the fraction of queries that require a trait.
	RequiredTraitRatio float64 `yaml:"required_trait_ratio"`
	// InventoryUpdateRatio is the fraction of inventories whose total is
	// changed in place later.
	InventoryUpdateRatio float64 `yaml:"inventory_update_ratio"`
}

// Range is an inclusive integer interval drawn from during generation.
type Range struct {
	Min int `yaml:"min"`
	Max int `yaml:"max"`
}

// Parse decodes a scenario from YAML. Unknown keys are rejected so that a typo
// in a scenario file fails loudly instead of being silently ignored. It does no
// semantic validation; call Validate for that.
func Parse(data []byte) (Scenario, error) {
	var s Scenario
	if err := yaml.UnmarshalStrict(data, &s); err != nil {
		return Scenario{}, fmt.Errorf("parsing scenario: %w", err)
	}
	return s, nil
}

// maxCount caps every resource count and every range maximum. It bounds the
// slice preallocations and guards randRange's interval arithmetic against
// integer overflow, mirroring the other services' scenarios' cap.
const maxCount = 1_000_000

// Validate checks the scenario for semantic consistency, returning an actionable
// error that names the offending field.
func (s Scenario) Validate() error {
	if s.Name == "" {
		return fmt.Errorf("name must not be empty")
	}

	for _, c := range []struct {
		key   string
		count int
	}{
		{"resources.resource_classes", s.Resources.ResourceClasses},
		{"resources.traits", s.Resources.Traits},
		{"resources.providers", s.Resources.Providers},
		{"resources.allocations", s.Resources.Allocations},
		{"resources.queries", s.Resources.Queries},
	} {
		if c.count < 0 {
			return fmt.Errorf("%s must not be negative, got %d", c.key, c.count)
		}
		if c.count > maxCount {
			return fmt.Errorf("%s exceeds the limit of %d, got %d", c.key, maxCount, c.count)
		}
	}

	d := s.Distribution
	for _, r := range []struct {
		key string
		r   Range
	}{
		{"distribution.children_per_provider", d.ChildrenPerProvider},
		{"distribution.tree_depth", d.TreeDepth},
		{"distribution.inventories_per_provider", d.InventoriesPerProvider},
		{"distribution.inventory_total", d.InventoryTotal},
		{"distribution.traits_per_provider", d.TraitsPerProvider},
		{"distribution.resources_per_query", d.ResourcesPerQuery},
		{"distribution.claims_per_allocation", d.ClaimsPerAllocation},
		{"distribution.amount_per_claim", d.AmountPerClaim},
	} {
		if err := validateRange(r.key, r.r); err != nil {
			return err
		}
	}
	if err := validateRatio("distribution.required_trait_ratio", d.RequiredTraitRatio); err != nil {
		return err
	}
	if err := validateRatio("distribution.inventory_update_ratio", d.InventoryUpdateRatio); err != nil {
		return err
	}

	if err := s.validateDependencies(); err != nil {
		return err
	}
	return s.Chaos.validate()
}

// validateDependencies checks the rules that tie one key to another. A minimum
// of 1, or a limit set by the number of classes or traits, applies only when the
// scenario asks for something that draws from the range, so a valid scenario
// stays valid when all its counts are set to 0. The two rules on
// inventory_total at the end always apply.
func (s Scenario) validateDependencies() error {
	res, d := s.Resources, s.Distribution

	for _, need := range []struct {
		countKey string
		count    int
		key      string
		value    int
	}{
		{"resources.providers", res.Providers, "resources.resource_classes", res.ResourceClasses},
		{"resources.providers", res.Providers, "distribution.tree_depth.min", d.TreeDepth.Min},
		{"resources.providers", res.Providers, "distribution.inventories_per_provider.min", d.InventoriesPerProvider.Min},
		{"resources.providers", res.Providers, "distribution.inventory_total.min", d.InventoryTotal.Min},
		{"resources.allocations", res.Allocations, "resources.providers", res.Providers},
		{"resources.allocations", res.Allocations, "distribution.claims_per_allocation.min", d.ClaimsPerAllocation.Min},
		{"resources.allocations", res.Allocations, "distribution.amount_per_claim.min", d.AmountPerClaim.Min},
		{"resources.queries", res.Queries, "resources.providers", res.Providers},
		{"resources.queries", res.Queries, "distribution.resources_per_query.min", d.ResourcesPerQuery.Min},
		{"resources.queries", res.Queries, "distribution.amount_per_claim.min", d.AmountPerClaim.Min},
	} {
		if need.count > 0 && need.value < 1 {
			return fmt.Errorf("%s must be at least 1 when %s is %d, got %d", need.key, need.countKey, need.count, need.value)
		}
	}

	// A provider's inventories and a query's resources are distinct classes, and
	// a provider's traits distinct traits, so neither can outnumber what exists.
	if res.Providers > 0 && d.InventoriesPerProvider.Max > res.ResourceClasses {
		return fmt.Errorf("distribution.inventories_per_provider.max (%d) exceeds resources.resource_classes (%d)", d.InventoriesPerProvider.Max, res.ResourceClasses)
	}
	if res.Providers > 0 && d.TraitsPerProvider.Max > res.Traits {
		return fmt.Errorf("distribution.traits_per_provider.max (%d) exceeds resources.traits (%d)", d.TraitsPerProvider.Max, res.Traits)
	}
	if res.Queries > 0 && d.ResourcesPerQuery.Max > res.ResourceClasses {
		return fmt.Errorf("distribution.resources_per_query.max (%d) exceeds resources.resource_classes (%d)", d.ResourcesPerQuery.Max, res.ResourceClasses)
	}

	// Every inventory can then serve every amount, so a query always matches the
	// provider it was drawn from.
	if d.AmountPerClaim.Max > d.InventoryTotal.Min {
		return fmt.Errorf("distribution.amount_per_claim.max (%d) exceeds distribution.inventory_total.min (%d)", d.AmountPerClaim.Max, d.InventoryTotal.Min)
	}

	// An update draws a total other than the current one, so the range must hold
	// at least two.
	if d.InventoryUpdateRatio > 0 && d.InventoryTotal.Min == d.InventoryTotal.Max {
		return fmt.Errorf("distribution.inventory_update_ratio is %v but distribution.inventory_total.min and distribution.inventory_total.max are both %d; an update needs a second total", d.InventoryUpdateRatio, d.InventoryTotal.Min)
	}
	return nil
}

// validate checks the chaos block for semantic consistency. A nil receiver (no
// chaos block) is valid. Duration is not required here because a CLI flag may
// supply it; only the values that are present must be sane.
func (c *Chaos) validate() error {
	if c == nil {
		return nil
	}
	if c.Duration < 0 {
		return fmt.Errorf("chaos.duration must not be negative, got %s", time.Duration(c.Duration))
	}
	if c.BucketWidth < 0 {
		return fmt.Errorf("chaos.bucket_width must not be negative, got %s", time.Duration(c.BucketWidth))
	}
	if c.Interval.Min < 0 {
		return fmt.Errorf("chaos.interval.min must not be negative, got %s", time.Duration(c.Interval.Min))
	}
	if c.Interval.Min > c.Interval.Max {
		return fmt.Errorf("chaos.interval.min (%s) must not exceed chaos.interval.max (%s)", time.Duration(c.Interval.Min), time.Duration(c.Interval.Max))
	}
	if c.Parallel.Max < 0 {
		return fmt.Errorf("chaos.parallel.max must not be negative, got %d", c.Parallel.Max)
	}
	if err := validateRatio("chaos.churn_ratio", c.ChurnRatio); err != nil {
		return err
	}
	if err := validateRatio("chaos.target_fill", c.TargetFill); err != nil {
		return err
	}
	if c.QueryRatio != nil {
		if err := validateRatio("chaos.query_ratio", *c.QueryRatio); err != nil {
			return err
		}
	}
	if c.LifecycleRatio != nil {
		if err := validateRatio("chaos.lifecycle_ratio", *c.LifecycleRatio); err != nil {
			return err
		}
	}
	return nil
}

// Set applies a single dotted-key override of the form key=value, matching the
// documented scenario fields. It returns an error for an unknown key or a value
// that does not parse to the field's type.
func (s *Scenario) Set(key, value string) error {
	res, d := &s.Resources, &s.Distribution
	switch key {
	case "seed":
		return setInt64(&s.Seed, key, value)
	case "distribution.required_trait_ratio":
		return setFloat(&d.RequiredTraitRatio, key, value)
	case "distribution.inventory_update_ratio":
		return setFloat(&d.InventoryUpdateRatio, key, value)
	}

	ints := map[string]*int{
		"resources.resource_classes":                &res.ResourceClasses,
		"resources.traits":                          &res.Traits,
		"resources.providers":                       &res.Providers,
		"resources.allocations":                     &res.Allocations,
		"resources.queries":                         &res.Queries,
		"distribution.children_per_provider.min":    &d.ChildrenPerProvider.Min,
		"distribution.children_per_provider.max":    &d.ChildrenPerProvider.Max,
		"distribution.tree_depth.min":               &d.TreeDepth.Min,
		"distribution.tree_depth.max":               &d.TreeDepth.Max,
		"distribution.inventories_per_provider.min": &d.InventoriesPerProvider.Min,
		"distribution.inventories_per_provider.max": &d.InventoriesPerProvider.Max,
		"distribution.inventory_total.min":          &d.InventoryTotal.Min,
		"distribution.inventory_total.max":          &d.InventoryTotal.Max,
		"distribution.traits_per_provider.min":      &d.TraitsPerProvider.Min,
		"distribution.traits_per_provider.max":      &d.TraitsPerProvider.Max,
		"distribution.resources_per_query.min":      &d.ResourcesPerQuery.Min,
		"distribution.resources_per_query.max":      &d.ResourcesPerQuery.Max,
		"distribution.claims_per_allocation.min":    &d.ClaimsPerAllocation.Min,
		"distribution.claims_per_allocation.max":    &d.ClaimsPerAllocation.Max,
		"distribution.amount_per_claim.min":         &d.AmountPerClaim.Min,
		"distribution.amount_per_claim.max":         &d.AmountPerClaim.Max,
	}
	dst, ok := ints[key]
	if !ok {
		return fmt.Errorf("unknown override key %q", key)
	}
	return setInt(dst, key, value)
}

// validateRange enforces 0 <= Min <= Max <= maxCount for a named range.
func validateRange(key string, r Range) error {
	if r.Min < 0 {
		return fmt.Errorf("%s.min must not be negative, got %d", key, r.Min)
	}
	if r.Min > r.Max {
		return fmt.Errorf("%s.min (%d) must not exceed %s.max (%d)", key, r.Min, key, r.Max)
	}
	if r.Max > maxCount {
		return fmt.Errorf("%s.max (%d) exceeds the limit of %d", key, r.Max, maxCount)
	}
	return nil
}

// validateRatio enforces 0 <= r <= 1 for a named ratio, refusing NaN too.
func validateRatio(key string, r float64) error {
	if !(r >= 0 && r <= 1) {
		return fmt.Errorf("%s must be between 0 and 1, got %v", key, r)
	}
	return nil
}

// setInt parses value as an int into dst, wrapping a parse failure with the key.
func setInt(dst *int, key, value string) error {
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return fmt.Errorf("override %s: %q is not an integer", key, value)
	}
	*dst = n
	return nil
}

// setInt64 parses value as an int64 into dst, wrapping a parse failure with the
// key.
func setInt64(dst *int64, key, value string) error {
	n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return fmt.Errorf("override %s: %q is not an integer", key, value)
	}
	*dst = n
	return nil
}

// setFloat parses value as a float64 into dst, wrapping a parse failure with the
// key.
func setFloat(dst *float64, key, value string) error {
	f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return fmt.Errorf("override %s: %q is not a number", key, value)
	}
	*dst = f
	return nil
}
