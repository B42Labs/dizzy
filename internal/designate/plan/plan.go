// Package plan defines the expanded, fully-enumerated set of Designate
// resources (primary zones and their recordsets): the expected-state source of
// truth produced deterministically from a scenario plus a seed. Like the other
// services' plans it is pure data: every collection is a slice (never a map) so
// that encoding the plan to JSON yields byte-identical output for the same
// input. A recordset can carry the records and the TTL one update gives it, and
// a mark that asks for a lookup on the zone's nameservers.
package plan

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Types is the order in which the generator deals the recordset types.
var Types = []string{"A", "AAAA", "CNAME", "TXT", "MX", "SRV"}

// Plan is the fully-expanded expected state for one Designate run. Scenario and
// Seed record the provenance that produced it. ZoneSuffix is the name every zone
// is created below, with its trailing dot. A recordset references its zone by
// logical name, resolved by Validate.
type Plan struct {
	Scenario   string      `json:"scenario"`
	Seed       int64       `json:"seed"`
	ZoneSuffix string      `json:"zoneSuffix"`
	Zones      []Zone      `json:"zones"`
	Recordsets []Recordset `json:"recordsets"`
}

// Zone is one primary zone. ZoneDNSName turns its logical name into the name it
// has in the cloud.
type Zone struct {
	Name string `json:"name"` // logical name, zone-0001
}

// Recordset is one recordset of Zone. Its name is RecordsetName(Zone, n), so
// RecordsetZone recovers the zone from the name alone.
type Recordset struct {
	Name    string   `json:"name"` // logical name, zone-0001-rs-0001
	Zone    string   `json:"zone"`
	Label   string   `json:"label"` // DNS name below the zone: rs-0001, or _sip._tcp.rs-0001 for SRV
	Type    string   `json:"type"`
	TTL     int      `json:"ttl"`
	Records []string `json:"records"`
	Update  *Update  `json:"update,omitempty"` // set for the planned share
	Lookup  bool     `json:"lookup,omitempty"`
}

// Update is the TTL and the full set of records one update gives a recordset.
type Update struct {
	TTL     int      `json:"ttl"`
	Records []string `json:"records"`
}

// recordsetSeparator joins a zone's logical name and a recordset number in a
// recordset's logical name.
const recordsetSeparator = "-rs-"

// Inclusive bounds of a recordset's TTL in seconds. The upper one is Designate's
// own.
const (
	minTTL = 1
	maxTTL = 1<<31 - 1
)

// RecordsetName returns the logical name of the n-th recordset of zone, counted
// from 1: the zone's name, "-rs-", and n with at least four digits.
func RecordsetName(zone string, n int) string {
	return fmt.Sprintf("%s%s%04d", zone, recordsetSeparator, n)
}

// RecordsetZone returns the logical name of the zone a recordset's logical name
// belongs to: the part before the last "-rs-". It returns false when the name
// holds no "-rs-" or nothing precedes it. A run record does not carry a
// recordset's zone, so status recovers it from the name this way.
func RecordsetZone(recordset string) (string, bool) {
	i := strings.LastIndex(recordset, recordsetSeparator)
	if i <= 0 {
		return "", false
	}
	return recordset[:i], true
}

// ZoneDNSName returns the name the zone with the given logical name has in the
// cloud: dizzy-<runid>-<zone>.<suffix>.
func ZoneDNSName(runID, zone, suffix string) string {
	return "dizzy-" + runID + "-" + zone + "." + suffix
}

// RecordsetDNSName returns the name rs has in the cloud, its label below the
// name of its zone.
func RecordsetDNSName(runID string, rs Recordset, suffix string) string {
	return rs.Label + "." + ZoneDNSName(runID, rs.Zone, suffix)
}

// Updated returns rs as its update leaves it, with the update's TTL and records
// and no update of its own. A recordset without an update is returned unchanged.
func (rs Recordset) Updated() Recordset {
	if rs.Update != nil {
		rs.TTL, rs.Records, rs.Update = rs.Update.TTL, rs.Update.Records, nil
	}
	return rs
}

// Updates returns the number of recordsets with an update.
func (p *Plan) Updates() int {
	var n int
	for _, rs := range p.Recordsets {
		if rs.Update != nil {
			n++
		}
	}
	return n
}

// Lookups returns the number of lookups an apply makes: one per marked
// recordset, and one more when that recordset is updated.
func (p *Plan) Lookups() int {
	var n int
	for _, rs := range p.Recordsets {
		if rs.Lookup {
			n++
			if rs.Update != nil {
				n++
			}
		}
	}
	return n
}

// Validate checks the plan for well-formedness: every zone and recordset has a
// non-empty logical name no other one has; every recordset references a known
// zone, is named RecordsetName(<its zone>, n) for an n of at least 1, and has a
// type from Types; and its created state and its update both hold a TTL from 1
// to 2147483647 and at least one record, exactly one for a CNAME, each a value
// ParseRecord accepts, with no value twice across the two. Two spellings of one
// value count as the same. Empty collections are valid. It returns an error
// naming the first offender.
func (p *Plan) Validate() error {
	names := make(map[string]bool, len(p.Zones)+len(p.Recordsets))
	addName := func(kind, name string) error {
		if name == "" {
			return fmt.Errorf("%s with an empty name", kind)
		}
		if names[name] {
			return fmt.Errorf("duplicate name %q", name)
		}
		names[name] = true
		return nil
	}

	zones := make(map[string]bool, len(p.Zones))
	for _, z := range p.Zones {
		if err := addName("zone", z.Name); err != nil {
			return err
		}
		zones[z.Name] = true
	}
	for _, rs := range p.Recordsets {
		if err := addName("recordset", rs.Name); err != nil {
			return err
		}
		if !zones[rs.Zone] {
			return fmt.Errorf("recordset %q references unknown zone %q", rs.Name, rs.Zone)
		}
		if !isRecordsetName(rs.Name, rs.Zone) {
			return fmt.Errorf("recordset %q is not named %s<number> after its zone", rs.Name, rs.Zone+recordsetSeparator)
		}
		if !slices.Contains(Types, rs.Type) {
			return fmt.Errorf("recordset %q has unknown type %q", rs.Name, rs.Type)
		}
		seen := make(map[Record]bool)
		if err := checkData(rs.Type, rs.TTL, rs.Records, seen); err != nil {
			return fmt.Errorf("recordset %q: %w", rs.Name, err)
		}
		if rs.Update != nil {
			if err := checkData(rs.Type, rs.Update.TTL, rs.Update.Records, seen); err != nil {
				return fmt.Errorf("update of recordset %q: %w", rs.Name, err)
			}
		}
	}
	return nil
}

// checkData checks one state of a recordset of type typ and adds its records to
// seen, refusing one that is already there.
func checkData(typ string, ttl int, records []string, seen map[Record]bool) error {
	if ttl < minTTL || ttl > maxTTL {
		return fmt.Errorf("ttl must be between %d and %d, got %d", minTTL, maxTTL, ttl)
	}
	if len(records) == 0 {
		return fmt.Errorf("no records")
	}
	if typ == "CNAME" && len(records) != 1 {
		return fmt.Errorf("a CNAME has exactly one record, got %d", len(records))
	}
	for _, value := range records {
		r, err := ParseRecord(typ, value)
		if err != nil {
			return err
		}
		if seen[r] {
			return fmt.Errorf("duplicate record %q", value)
		}
		seen[r] = true
	}
	return nil
}

// isRecordsetName reports whether recordset is RecordsetName(zone, n) for an n
// of at least 1. Comparing against RecordsetName rejects every other spelling of
// the number, such as "1" or "00001" for n = 1.
func isRecordsetName(recordset, zone string) bool {
	number, ok := strings.CutPrefix(recordset, zone+recordsetSeparator)
	if !ok {
		return false
	}
	n, err := strconv.Atoi(number)
	return err == nil && n >= 1 && RecordsetName(zone, n) == recordset
}

// Summary returns a deterministic, human-readable count of the plan, used by
// "designate apply --dry-run" to preview a scenario without touching a cloud. It
// counts the recordsets per type, in the order of Types, when there are any.
func (p *Plan) Summary() string {
	recordsets := strconv.Itoa(len(p.Recordsets))
	if len(p.Recordsets) > 0 {
		count := make(map[string]int, len(Types))
		for _, rs := range p.Recordsets {
			count[rs.Type]++
		}
		perType := make([]string, len(Types))
		for i, typ := range Types {
			perType[i] = fmt.Sprintf("%s %d", typ, count[typ])
		}
		recordsets += " (" + strings.Join(perType, ", ") + ")"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Plan for scenario %q (seed %d)\n", p.Scenario, p.Seed)
	fmt.Fprintf(&b, "  zone suffix:  %s\n", p.ZoneSuffix)
	fmt.Fprintf(&b, "  zones:        %d\n", len(p.Zones))
	fmt.Fprintf(&b, "  recordsets:   %s\n", recordsets)
	fmt.Fprintf(&b, "  updates:      %d\n", p.Updates())
	fmt.Fprintf(&b, "  lookups:      %d\n", p.Lookups())
	return b.String()
}
