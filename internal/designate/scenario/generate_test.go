package scenario

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/B42Labs/dizzy/internal/designate/plan"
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

// busyScenario is a larger scenario than small in which every recordset is
// updated and holds many records, for the properties a handful of them would not
// show.
func busyScenario() Scenario {
	s := smallScenario()
	s.Resources = Resources{Zones: 7, Recordsets: 600}
	s.Distribution.RecordsPerRecordset = Range{Min: 1, Max: 100}
	s.Distribution.UpdateRatio = 1
	return s
}

func TestGenerateInvalidScenario(t *testing.T) {
	s := smallScenario()
	s.ZoneSuffix = ""
	if _, err := s.Generate(); err == nil || !strings.HasPrefix(err.Error(), "invalid scenario: zone_suffix: ") {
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
	if reflect.DeepEqual(generate(t, s).Recordsets, generate(t, other).Recordsets) {
		t.Error("seeds 42 and 43 produced identical recordsets")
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

// TestGenerateZeroResourcesEncodeEmptyArrays confirms a scenario without zones
// and recordsets yields a valid plan whose collections encode as [], never null.
func TestGenerateZeroResourcesEncodeEmptyArrays(t *testing.T) {
	s := smallScenario()
	s.Resources = Resources{}
	want := `{
  "scenario": "small",
  "seed": 42,
  "zoneSuffix": "dizzy.test.",
  "zones": [],
  "recordsets": []
}
`
	if got := string(marshal(t, generate(t, s))); got != want {
		t.Errorf("plan JSON =\n%s\nwant\n%s", got, want)
	}
}

// TestGenerateDealsTypesRoundRobin asserts recordset i goes to zone i % zones,
// is numbered there from 1 without a gap, has type i % 6, and sits below
// _sip._tcp when it is an SRV.
func TestGenerateDealsTypesRoundRobin(t *testing.T) {
	p := generate(t, smallScenario())
	if len(p.Zones) != 5 || p.Zones[0].Name != "zone-0001" || p.Zones[4].Name != "zone-0005" {
		t.Fatalf("zones = %+v, want zone-0001 to zone-0005", p.Zones)
	}
	numbers := make(map[string]int)
	for i, rs := range p.Recordsets {
		if want := p.Zones[i%5].Name; rs.Zone != want {
			t.Errorf("recordset %d is in %s, want %s", i, rs.Zone, want)
		}
		numbers[rs.Zone]++
		if want := plan.RecordsetName(rs.Zone, numbers[rs.Zone]); rs.Name != want {
			t.Errorf("recordset %d is named %s, want %s", i, rs.Name, want)
		}
		if want := plan.Types[i%6]; rs.Type != want {
			t.Errorf("recordset %d has type %s, want %s", i, rs.Type, want)
		}
		wantLabel := rs.Name[len("zone-0001-"):]
		if rs.Type == "SRV" {
			wantLabel = "_sip._tcp." + wantLabel
		}
		if rs.Label != wantLabel {
			t.Errorf("recordset %d has label %s, want %s", i, rs.Label, wantLabel)
		}
	}
	if len(p.Recordsets) != 25 {
		t.Errorf("%d recordsets, want 25", len(p.Recordsets))
	}
}

// TestGenerateValuesAreSynthetic asserts no record can point at a real host:
// every address lies in a documentation range and every host name below
// example.com.
func TestGenerateValuesAreSynthetic(t *testing.T) {
	var ranges []netip.Prefix
	for _, r := range []string{"192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24", "2001:db8::/32"} {
		ranges = append(ranges, netip.MustParsePrefix(r))
	}
	seen := make(map[string]int)
	for _, rs := range generate(t, busyScenario()).Recordsets {
		for _, value := range slices.Concat(rs.Records, rs.Update.Records) {
			r, err := plan.ParseRecord(rs.Type, value)
			if err != nil {
				t.Fatalf("recordset %s: %v", rs.Name, err)
			}
			seen[rs.Type]++
			ok := false
			switch rs.Type {
			case "A":
				octet := r.Addr.As4()[3]
				ok = octet >= 1 && octet <= 254 && slices.ContainsFunc(ranges, func(p netip.Prefix) bool { return p.Contains(r.Addr) })
			case "AAAA":
				ok = ranges[3].Contains(r.Addr) && value == r.Addr.String()
			case "TXT":
				ok = strings.HasPrefix(r.Text, "dizzy-") && len(r.Text) == len("dizzy-")+12 && !strings.Contains(r.Text, " ")
			case "CNAME":
				ok = strings.HasPrefix(r.Host, "host-")
			case "MX":
				ok = strings.HasPrefix(r.Host, "mail-") && slices.Contains([]uint16{10, 20, 30}, r.Priority)
			case "SRV":
				ok = strings.HasPrefix(r.Host, "sip-") && slices.Contains([]uint16{10, 20, 30}, r.Priority) && r.Weight <= 100 && r.Port >= 1024
			}
			if r.Host != "" && !strings.HasSuffix(r.Host, ".example.com.") {
				ok = false
			}
			if !ok {
				t.Errorf("recordset %s has the %s record %q", rs.Name, rs.Type, value)
			}
		}
	}
	for _, typ := range plan.Types {
		if seen[typ] < 100 {
			t.Errorf("the scenario drew %d %s records, too few to judge them", seen[typ], typ)
		}
	}
}

// TestGenerateUpdatesDiffer asserts an update shares no record with the created
// set and has another TTL when the range holds more than one, that both sets
// keep to their ranges, and that a range of a single TTL still generates.
func TestGenerateUpdatesDiffer(t *testing.T) {
	narrow := busyScenario()
	narrow.Distribution.TTL = Range{Min: 300, Max: 301}
	single := busyScenario()
	single.Distribution.TTL = Range{Min: 300, Max: 300}
	for _, s := range []Scenario{busyScenario(), narrow, single} {
		p := generate(t, s)
		if got := p.Updates(); got != 600 {
			t.Fatalf("%d updates at update_ratio 1, want 600", got)
		}
		d := s.Distribution
		for _, rs := range p.Recordsets {
			for _, r := range rs.Update.Records {
				if slices.Contains(rs.Records, r) {
					t.Errorf("update of %s keeps the record %q", rs.Name, r)
				}
			}
			if d.TTL.Min < d.TTL.Max && rs.Update.TTL == rs.TTL {
				t.Errorf("update of %s keeps the TTL %d", rs.Name, rs.TTL)
			}
			for _, state := range []plan.Recordset{rs, rs.Updated()} {
				if state.TTL < d.TTL.Min || state.TTL > d.TTL.Max {
					t.Errorf("%s has TTL %d, want %d to %d", rs.Name, state.TTL, d.TTL.Min, d.TTL.Max)
				}
				most := d.RecordsPerRecordset.Max
				if rs.Type == "CNAME" {
					most = 1
				}
				if n := len(state.Records); n < d.RecordsPerRecordset.Min || n > most {
					t.Errorf("%s has %d records, want %d to %d", rs.Name, n, d.RecordsPerRecordset.Min, most)
				}
			}
		}
	}
	s := smallScenario()
	s.Distribution.UpdateRatio = 0
	if got := generate(t, s).Updates(); got != 0 {
		t.Errorf("%d updates at update_ratio 0, want 0", got)
	}
}

// TestGenerateLookupRatioChangesOnlyMarks asserts the marks are drawn after
// everything else, so runs with and without lookups stay comparable.
func TestGenerateLookupRatioChangesOnlyMarks(t *testing.T) {
	plain := generate(t, smallScenario())
	if got := plain.Lookups(); got != 0 {
		t.Fatalf("%d lookups at lookup_ratio 0, want 0", got)
	}
	for ratio, wantAll := range map[float64]bool{0.5: false, 1: true} {
		s := smallScenario()
		s.Distribution.LookupRatio = ratio
		p := generate(t, s)
		var marked int
		for i := range p.Recordsets {
			if p.Recordsets[i].Lookup {
				marked++
				p.Recordsets[i].Lookup = false
			}
		}
		if wantAll && marked != 25 || !wantAll && (marked == 0 || marked == 25) {
			t.Errorf("%d of 25 recordsets marked at lookup_ratio %v", marked, ratio)
		}
		if !reflect.DeepEqual(p, plain) {
			t.Errorf("lookup_ratio %v changed more than the marks", ratio)
		}
	}
}
