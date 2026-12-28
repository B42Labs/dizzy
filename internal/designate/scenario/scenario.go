// Package scenario defines the human-authored YAML scenario format for Designate
// (the zone suffix, the zone and recordset counts, the ranges of a recordset's
// records and TTL, the shares that are updated and looked up, the seed, and the
// optional chaos block of the churn mode) and the deterministic generator that
// expands a scenario plus its seed into a fully-enumerated plan. The same
// scenario and seed always yield a byte-identical plan. The chaos block
// configures designate chaos; generate and apply ignore it. Designate gets its
// own scenario schema rather than sharing another service's: the services share
// no resources, and separate schemas keep yaml.UnmarshalStrict failing loudly on
// a typo in any of them.
package scenario

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v2"

	"github.com/B42Labs/dizzy/internal/designate/plan"
)

// Scenario is the parametrized description of a desired Designate workload. It
// is parsed from YAML, validated, optionally overridden via Set, and expanded
// into a plan by Generate. dizzy creates every zone itself, so a run references
// no pre-existing one.
//
// ZoneSuffix is the name every zone is created below, with its trailing dot. It
// is the one value that depends on the cloud, which may allow only certain
// top-level domains, so it has no default here: the bundled profiles set it.
type Scenario struct {
	Name         string       `yaml:"name"`
	Seed         int64        `yaml:"seed"`
	ZoneSuffix   string       `yaml:"zone_suffix"`
	Resources    Resources    `yaml:"resources"`
	Distribution Distribution `yaml:"distribution"`
	// Chaos, when present, configures the random churn/soak mode (the designate
	// chaos subcommand). It is a pointer so an absent block stays nil and apply
	// and generate ignore it entirely. It mirrors the other services' scenario
	// chaos blocks, duplicated by design so a typo in any service's scenario keeps
	// failing loudly.
	Chaos *Chaos `yaml:"chaos,omitempty"`
}

// Chaos holds the churn-mode knobs read from a scenario's chaos block. Every
// field has a corresponding chaos CLI flag that overrides it; an unset field
// falls back to the command's default. Duration is intentionally not required
// here (a flag may supply it); the merged "duration must be set" check lives in
// the command. UpdateRatio is the DNS-specific knob: the per-step probability
// that designate chaos sends a live recordset its planned records and TTL. It is
// a pointer so an omitted key (nil) falls back to the command's default while an
// explicit update_ratio: 0 disables the updates; it is the one knob where 0
// reads as an on/off switch rather than a degenerate value.
//
// BucketWidth is the width of one time bucket of a run without an end, which
// only --duration 0 selects; zero means unset, and a bounded run ignores it.
type Chaos struct {
	Duration    Duration `yaml:"duration"`
	Interval    Interval `yaml:"interval"`
	Parallel    Parallel `yaml:"parallel"`
	ChurnRatio  float64  `yaml:"churn_ratio"`
	TargetFill  float64  `yaml:"target_fill"`
	UpdateRatio *float64 `yaml:"update_ratio"`
	BucketWidth Duration `yaml:"bucket_width"`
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

// Resources holds the fixed counts of resources to create.
type Resources struct {
	// Zones is the number of primary zones.
	Zones int `yaml:"zones"`
	// Recordsets is the number of recordsets, assigned round-robin over the zones.
	// The SOA and NS recordsets Designate adds to every zone are not among them.
	Recordsets int `yaml:"recordsets"`
}

// Distribution holds the ranges and shares drawn from per recordset.
type Distribution struct {
	// RecordsPerRecordset is the number of records, drawn once for the create and
	// once more for an update. A CNAME always has one.
	RecordsPerRecordset Range `yaml:"records_per_recordset"`
	// TTL is the TTL in seconds, drawn like the number of records.
	TTL Range `yaml:"ttl"`
	// UpdateRatio is the share of the recordsets that get new records and a new
	// TTL.
	UpdateRatio float64 `yaml:"update_ratio"`
	// LookupRatio is the share of the recordsets looked up on the zone's
	// nameservers after every write.
	LookupRatio float64 `yaml:"lookup_ratio"`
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

const (
	// maxCount caps both resource counts, mirroring the other services' cap.
	maxCount = 1_000_000
	// maxRecords caps the records of one recordset. A recordset and its update
	// draw distinct values, and the IPv4 documentation ranges hold 762 of them.
	maxRecords = 100
	// maxTTL is the largest TTL Designate takes, in seconds.
	maxTTL = 1<<31 - 1
)

// Validate checks the scenario for semantic consistency, returning an actionable
// error that names the offending key. Beyond the bounds of each value, it
// enforces what Generate relies on: recordsets have a zone to go to and, unlike
// a scenario without any, a minimum of one record and one second of TTL, which
// gophercloud would otherwise drop from the create; and the longest name a run
// can create still fits a DNS name. A chaos block, when present, is checked
// last.
func (s Scenario) Validate() error {
	if s.Name == "" {
		return fmt.Errorf("name must not be empty")
	}

	r := s.Resources
	for _, c := range []struct {
		key   string
		count int
	}{
		{"resources.zones", r.Zones},
		{"resources.recordsets", r.Recordsets},
	} {
		if c.count < 0 {
			return fmt.Errorf("%s must not be negative, got %d", c.key, c.count)
		}
		if c.count > maxCount {
			return fmt.Errorf("%s exceeds the limit of %d, got %d", c.key, maxCount, c.count)
		}
	}
	if r.Recordsets > 0 && r.Zones < 1 {
		return fmt.Errorf("resources.zones must be at least 1 when resources.recordsets > 0, got %d", r.Zones)
	}

	if err := plan.CheckDNSName(s.ZoneSuffix); err != nil {
		return fmt.Errorf("zone_suffix: %w", err)
	}
	if err := plan.CheckDNSName(s.longestName()); err != nil {
		return fmt.Errorf("zone_suffix is too long for the names below it: %w", err)
	}

	d := s.Distribution
	for _, c := range []struct {
		key   string
		value Range
		limit int
	}{
		{"distribution.records_per_recordset", d.RecordsPerRecordset, maxRecords},
		{"distribution.ttl", d.TTL, maxTTL},
	} {
		if err := validateRange(c.key, c.value, c.limit); err != nil {
			return err
		}
		if r.Recordsets > 0 && c.value.Min < 1 {
			return fmt.Errorf("%s.min must be at least 1 when resources.recordsets > 0, got %d", c.key, c.value.Min)
		}
	}
	if err := validateRatio("distribution.update_ratio", d.UpdateRatio); err != nil {
		return err
	}
	if err := validateRatio("distribution.lookup_ratio", d.LookupRatio); err != nil {
		return err
	}

	return s.Chaos.validate()
}

// longestName returns the longest DNS name a run of the scenario can create: the
// one with the highest zone and recordset number, at least 1 each, below the
// longer label of an SRV recordset, whether or not the plan gets one there.
func (s Scenario) longestName() string {
	zone, number := max(s.Resources.Zones, 1), 1
	if s.Resources.Recordsets > 0 {
		number = (s.Resources.Recordsets-1)/zone + 1
	}
	rs := plan.Recordset{Zone: zoneName(zone), Label: label("SRV", number)}
	return plan.RecordsetDNSName("00000000", rs, s.ZoneSuffix)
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
	if c.UpdateRatio != nil {
		return validateRatio("chaos.update_ratio", *c.UpdateRatio)
	}
	return nil
}

// Set applies a single dotted-key override of the form key=value, matching the
// documented scenario fields. It returns an error for an unknown key or a value
// that does not parse to the field's type. The chaos block has no override keys;
// the chaos command's flags override its values.
func (s *Scenario) Set(key, value string) error {
	switch key {
	case "seed":
		return setInt64(&s.Seed, key, value)
	case "zone_suffix":
		s.ZoneSuffix = value
		return nil
	case "resources.zones":
		return setInt(&s.Resources.Zones, key, value)
	case "resources.recordsets":
		return setInt(&s.Resources.Recordsets, key, value)
	case "distribution.records_per_recordset.min":
		return setInt(&s.Distribution.RecordsPerRecordset.Min, key, value)
	case "distribution.records_per_recordset.max":
		return setInt(&s.Distribution.RecordsPerRecordset.Max, key, value)
	case "distribution.ttl.min":
		return setInt(&s.Distribution.TTL.Min, key, value)
	case "distribution.ttl.max":
		return setInt(&s.Distribution.TTL.Max, key, value)
	case "distribution.update_ratio":
		return setFloat64(&s.Distribution.UpdateRatio, key, value)
	case "distribution.lookup_ratio":
		return setFloat64(&s.Distribution.LookupRatio, key, value)
	default:
		return fmt.Errorf("unknown override key %q", key)
	}
}

// validateRange enforces 0 <= Min <= Max <= limit for a named range.
func validateRange(key string, r Range, limit int) error {
	if r.Min < 0 {
		return fmt.Errorf("%s.min must not be negative, got %d", key, r.Min)
	}
	if r.Min > r.Max {
		return fmt.Errorf("%s.min (%d) must not exceed %s.max (%d)", key, r.Min, key, r.Max)
	}
	if r.Max > limit {
		return fmt.Errorf("%s.max exceeds the limit of %d, got %d", key, limit, r.Max)
	}
	return nil
}

// validateRatio enforces a value from 0 to 1 for a named ratio. NaN, which YAML
// and --set both accept as a number, compares false with everything, so it needs
// a check of its own.
func validateRatio(key string, v float64) error {
	if math.IsNaN(v) || v < 0 || v > 1 {
		return fmt.Errorf("%s must be between 0 and 1, got %v", key, v)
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

// setFloat64 parses value as a float64 into dst, wrapping a parse failure with
// the key.
func setFloat64(dst *float64, key, value string) error {
	f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil {
		return fmt.Errorf("override %s: %q is not a number", key, value)
	}
	*dst = f
	return nil
}
