package scenario

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"net/netip"
	"slices"

	"github.com/B42Labs/dizzy/internal/designate/plan"
)

// Generate expands the scenario and its seed into a fully-enumerated plan. The
// same scenario and seed always produce a byte-identical plan: the generator
// draws from math/rand v1 (whose sequence is frozen for compatibility) in a
// fixed order and emits every collection in a fixed order. The returned plan is
// validated before it is handed back. Every slice is allocated non-nil, so an
// empty collection encodes as [] rather than null.
//
// Zones draw nothing. Recordset i, counted from 0, goes to zone i % zones with
// the number i/zones + 1 and the type plan.Types[i % 6]. The draw order is
// fixed:
//
//  1. Each recordset draws its number of records, except for a CNAME, its TTL,
//     and its records, drawing a value again when it already has it.
//  2. Only when update_ratio > 0, it then draws whether it is updated, and if so
//     a new number of records, a new TTL, drawn again until it differs when the
//     range holds more than one, and new records that share no value with the
//     created ones.
//  3. Only when lookup_ratio > 0, a second pass over all recordsets draws which
//     of them are looked up. It comes last, so switching the lookup on changes
//     nothing else in the plan.
func (s Scenario) Generate() (*plan.Plan, error) {
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("invalid scenario: %w", err)
	}

	rng := rand.New(rand.NewSource(s.Seed))
	d := s.Distribution
	p := &plan.Plan{
		Scenario:   s.Name,
		Seed:       s.Seed,
		ZoneSuffix: s.ZoneSuffix,
		Zones:      make([]plan.Zone, 0, s.Resources.Zones),
		Recordsets: make([]plan.Recordset, 0, s.Resources.Recordsets),
	}
	for i := range s.Resources.Zones {
		p.Zones = append(p.Zones, plan.Zone{Name: zoneName(i + 1)})
	}

	for i := range s.Resources.Recordsets {
		zone, number := p.Zones[i%len(p.Zones)].Name, i/len(p.Zones)+1
		typ := plan.Types[i%len(plan.Types)]
		n := recordCount(rng, typ, d.RecordsPerRecordset)
		rs := plan.Recordset{
			Name:  plan.RecordsetName(zone, number),
			Zone:  zone,
			Label: label(typ, number),
			Type:  typ,
			TTL:   randRange(rng, d.TTL),
		}
		rs.Records = drawRecords(rng, typ, n, nil)
		if d.UpdateRatio > 0 && rng.Float64() < d.UpdateRatio {
			n := recordCount(rng, typ, d.RecordsPerRecordset)
			ttl := randRange(rng, d.TTL)
			for ttl == rs.TTL && d.TTL.Min < d.TTL.Max {
				ttl = randRange(rng, d.TTL)
			}
			rs.Update = &plan.Update{TTL: ttl, Records: drawRecords(rng, typ, n, rs.Records)}
		}
		p.Recordsets = append(p.Recordsets, rs)
	}

	if d.LookupRatio > 0 {
		for i := range p.Recordsets {
			p.Recordsets[i].Lookup = rng.Float64() < d.LookupRatio
		}
	}

	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("generated plan failed validation: %w", err)
	}
	return p, nil
}

// zoneName returns the logical name of the n-th zone, counted from 1.
func zoneName(n int) string {
	return fmt.Sprintf("zone-%04d", n)
}

// label returns the DNS name the n-th recordset of a zone has below it. An SRV
// recordset sits below the service and the protocol it is for.
func label(typ string, n int) string {
	if typ == "SRV" {
		return fmt.Sprintf("_sip._tcp.rs-%04d", n)
	}
	return fmt.Sprintf("rs-%04d", n)
}

// recordCount draws the number of records of a recordset of type typ. A CNAME
// has one and draws nothing.
func recordCount(rng *rand.Rand, typ string, r Range) int {
	if typ == "CNAME" {
		return 1
	}
	return randRange(rng, r)
}

// drawRecords draws n records of type typ, all different from each other and
// from those in taken. Every type has far more values than Validate lets a
// recordset and its update use, so the loop ends.
func drawRecords(rng *rand.Rand, typ string, n int, taken []string) []string {
	records := make([]string, 0, n)
	for len(records) < n {
		if r := drawRecord(rng, typ); !slices.Contains(records, r) && !slices.Contains(taken, r) {
			records = append(records, r)
		}
	}
	return records
}

// docNets are the IPv4 ranges reserved for documentation (RFC 5737), without
// their last octet.
var docNets = [...][3]byte{{192, 0, 2}, {198, 51, 100}, {203, 0, 113}}

// drawRecord draws one synthetic record of type typ: an address from a range
// reserved for documentation, a host below example.com, or a short text.
func drawRecord(rng *rand.Rand, typ string) string {
	host := func(prefix string) string { return fmt.Sprintf("%s-%04d.example.com.", prefix, rng.Intn(10000)) }
	priority := func() int { return 10 * (1 + rng.Intn(3)) }
	switch typ {
	case "A":
		net := docNets[rng.Intn(len(docNets))]
		return netip.AddrFrom4([4]byte{net[0], net[1], net[2], byte(1 + rng.Intn(254))}).String()
	case "AAAA":
		addr := [16]byte{0x20, 0x01, 0x0d, 0xb8} // 2001:db8::/32 (RFC 3849)
		binary.BigEndian.PutUint32(addr[12:], rng.Uint32())
		return netip.AddrFrom16(addr).String()
	case "CNAME":
		return host("host")
	case "TXT":
		return fmt.Sprintf(`"dizzy-%012x"`, rng.Int63n(1<<48))
	case "MX":
		return fmt.Sprintf("%d %s", priority(), host("mail"))
	default: // SRV
		return fmt.Sprintf("%d %d %d %s", priority(), rng.Intn(101), 1024+rng.Intn(65536-1024), host("sip"))
	}
}

// randRange returns a uniformly random integer in the inclusive interval
// [r.Min, r.Max]. The caller guarantees r.Min <= r.Max via Scenario.Validate.
func randRange(rng *rand.Rand, r Range) int {
	return r.Min + rng.Intn(r.Max-r.Min+1)
}
