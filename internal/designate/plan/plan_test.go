package plan

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// wellFormed returns a valid plan with two zones and one recordset of each type.
func wellFormed() *Plan {
	return &Plan{
		Scenario:   "test",
		Seed:       42,
		ZoneSuffix: "dizzy.test.",
		Zones:      []Zone{{Name: "zone-0001"}, {Name: "zone-0002"}},
		Recordsets: []Recordset{
			{
				Name: "zone-0001-rs-0001", Zone: "zone-0001", Label: "rs-0001", Type: "A", TTL: 300,
				Records: []string{"192.0.2.1", "192.0.2.2"},
				Update:  &Update{TTL: 600, Records: []string{"192.0.2.3"}},
				Lookup:  true,
			},
			{Name: "zone-0002-rs-0001", Zone: "zone-0002", Label: "rs-0001", Type: "AAAA", TTL: 300, Records: []string{"2001:db8::1"}},
			{Name: "zone-0001-rs-0002", Zone: "zone-0001", Label: "rs-0002", Type: "CNAME", TTL: 300, Records: []string{"host-0001.example.com."}, Lookup: true},
			{
				Name: "zone-0002-rs-0002", Zone: "zone-0002", Label: "rs-0002", Type: "TXT", TTL: 300, Records: []string{`"dizzy-0123456789ab"`},
				Update: &Update{TTL: 300, Records: []string{`"dizzy-ba9876543210"`}},
			},
			{Name: "zone-0001-rs-0003", Zone: "zone-0001", Label: "rs-0003", Type: "MX", TTL: 300, Records: []string{"10 mail-0001.example.com."}},
			{Name: "zone-0002-rs-0003", Zone: "zone-0002", Label: "_sip._tcp.rs-0003", Type: "SRV", TTL: 300, Records: []string{"10 5 5060 sip-0001.example.com."}},
		},
	}
}

// TestValidate asserts Validate accepts a well-formed plan and empty
// collections, and names the offender for each of its rules.
func TestValidate(t *testing.T) {
	for name, p := range map[string]*Plan{
		"well-formed":        wellFormed(),
		"empty":              {},
		"zones alone":        {Zones: []Zone{{Name: "zone-0001"}}},
		"largest TTL":        withRecordset(func(rs *Recordset) { rs.TTL = 2147483647 }),
		"smallest TTL":       withRecordset(func(rs *Recordset) { rs.TTL = 1 }),
		"update of a CNAME":  withCNAMEUpdate("host-0002.example.com."),
		"five-digit numbers": withRecordset(func(rs *Recordset) { rs.Name = "zone-0001-rs-12345" }),
	} {
		t.Run(name, func(t *testing.T) {
			if err := p.Validate(); err != nil {
				t.Errorf("Validate() = %v, want nil", err)
			}
		})
	}

	for _, tc := range []struct {
		name    string
		plan    *Plan
		wantErr string
	}{
		{"zone without a name", withPlan(func(p *Plan) { p.Zones[1].Name = "" }), `zone with an empty name`},
		{"duplicate zone", withPlan(func(p *Plan) { p.Zones[1].Name = "zone-0001" }), `duplicate name "zone-0001"`},
		{"recordset without a name", withRecordset(func(rs *Recordset) { rs.Name = "" }), `recordset with an empty name`},
		{"duplicate recordset", withPlan(func(p *Plan) { p.Recordsets[2].Name = "zone-0001-rs-0001" }), `duplicate name "zone-0001-rs-0001"`},
		{
			"recordset named like a zone",
			withPlan(func(p *Plan) { p.Zones = append(p.Zones, Zone{Name: "zone-0001-rs-0001"}) }),
			`duplicate name "zone-0001-rs-0001"`,
		},
		{"unknown zone", withRecordset(func(rs *Recordset) { rs.Zone = "zone-0009" }), `recordset "zone-0001-rs-0001" references unknown zone "zone-0009"`},
		{"name of another zone", withRecordset(func(rs *Recordset) { rs.Zone = "zone-0002" }), `recordset "zone-0001-rs-0001" is not named zone-0002-rs-<number> after its zone`},
		{"number 0", withRecordset(func(rs *Recordset) { rs.Name = "zone-0001-rs-0000" }), `recordset "zone-0001-rs-0000" is not named zone-0001-rs-<number> after its zone`},
		{"number without padding", withRecordset(func(rs *Recordset) { rs.Name = "zone-0001-rs-1" }), `recordset "zone-0001-rs-1" is not named zone-0001-rs-<number> after its zone`},
		{"unknown type", withRecordset(func(rs *Recordset) { rs.Type = "PTR" }), `recordset "zone-0001-rs-0001" has unknown type "PTR"`},
		{"TTL 0", withRecordset(func(rs *Recordset) { rs.TTL = 0 }), `recordset "zone-0001-rs-0001": ttl must be between 1 and 2147483647, got 0`},
		{"TTL too large", withRecordset(func(rs *Recordset) { rs.TTL = 2147483648 }), `recordset "zone-0001-rs-0001": ttl must be between 1 and 2147483647, got 2147483648`},
		{"no records", withRecordset(func(rs *Recordset) { rs.Records = nil }), `recordset "zone-0001-rs-0001": no records`},
		{
			"CNAME with two records",
			withPlan(func(p *Plan) {
				p.Recordsets[2].Records = []string{"host-0001.example.com.", "host-0002.example.com."}
			}),
			`recordset "zone-0001-rs-0002": a CNAME has exactly one record, got 2`,
		},
		{"record of another type", withRecordset(func(rs *Recordset) { rs.Records = []string{"2001:db8::1"} }), `recordset "zone-0001-rs-0001": A record "2001:db8::1": not an IPv4 address`},
		{"duplicate record", withRecordset(func(rs *Recordset) { rs.Records = []string{"192.0.2.1", "192.0.2.1"} }), `recordset "zone-0001-rs-0001": duplicate record "192.0.2.1"`},
		{
			"duplicate record in another spelling",
			withPlan(func(p *Plan) { p.Recordsets[1].Records = []string{"2001:db8::1", "2001:db8:0:0::1"} }),
			`recordset "zone-0002-rs-0001": duplicate record "2001:db8:0:0::1"`,
		},
		{"update with TTL 0", withRecordset(func(rs *Recordset) { rs.Update.TTL = 0 }), `update of recordset "zone-0001-rs-0001": ttl must be between 1 and 2147483647, got 0`},
		{"update without records", withRecordset(func(rs *Recordset) { rs.Update.Records = nil }), `update of recordset "zone-0001-rs-0001": no records`},
		{"update with a bad record", withRecordset(func(rs *Recordset) { rs.Update.Records = []string{"x"} }), `update of recordset "zone-0001-rs-0001": A record "x": not an IPv4 address`},
		{
			"update that shares a record",
			withRecordset(func(rs *Recordset) { rs.Update.Records = []string{"192.0.2.3", "192.0.2.2"} }),
			`update of recordset "zone-0001-rs-0001": duplicate record "192.0.2.2"`,
		},
		{"update that keeps a CNAME", withCNAMEUpdate("host-0001.example.com."), `update of recordset "zone-0001-rs-0002": duplicate record "host-0001.example.com."`},
		{
			"first of two offenders",
			withPlan(func(p *Plan) { p.Recordsets[3].TTL, p.Recordsets[5].TTL = -1, -2 }),
			`recordset "zone-0002-rs-0002": ttl must be between 1 and 2147483647, got -1`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.plan.Validate()
			if err == nil || err.Error() != tc.wantErr {
				t.Errorf("Validate() = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// withPlan returns the well-formed plan as mutate leaves it.
func withPlan(mutate func(*Plan)) *Plan {
	p := wellFormed()
	mutate(p)
	return p
}

// withRecordset returns the well-formed plan with its first recordset, an A
// recordset with an update, as mutate leaves it.
func withRecordset(mutate func(*Recordset)) *Plan {
	return withPlan(func(p *Plan) { mutate(&p.Recordsets[0]) })
}

// withCNAMEUpdate returns the well-formed plan with an update of its CNAME to
// target.
func withCNAMEUpdate(target string) *Plan {
	return withPlan(func(p *Plan) { p.Recordsets[2].Update = &Update{TTL: 300, Records: []string{target}} })
}

func TestRecordsetName(t *testing.T) {
	for n, want := range map[int]string{1: "zone-0001-rs-0001", 20: "zone-0001-rs-0020", 12345: "zone-0001-rs-12345"} {
		if got := RecordsetName("zone-0001", n); got != want {
			t.Errorf("RecordsetName(%d) = %q, want %q", n, got, want)
		}
	}
}

// TestRecordsetZone asserts RecordsetZone returns the part before the last
// "-rs-" and false when there is none or it is empty.
func TestRecordsetZone(t *testing.T) {
	for _, tc := range []struct {
		recordset string
		wantZone  string
		wantOK    bool
	}{
		{"zone-0001-rs-0001", "zone-0001", true},
		{RecordsetName("zone-rs-0004", 12), "zone-rs-0004", true},
		{"x-rs-", "x", true},
		{"zone-0001", "", false},
		{"zone-0001-rs0001", "", false},
		{"-rs-0001", "", false},
		{"", "", false},
	} {
		zone, ok := RecordsetZone(tc.recordset)
		if zone != tc.wantZone || ok != tc.wantOK {
			t.Errorf("RecordsetZone(%q) = (%q, %v), want (%q, %v)", tc.recordset, zone, ok, tc.wantZone, tc.wantOK)
		}
	}
}

func TestDNSNames(t *testing.T) {
	if got, want := ZoneDNSName("a1b2c3d4", "zone-0001", "dizzy.test."), "dizzy-a1b2c3d4-zone-0001.dizzy.test."; got != want {
		t.Errorf("ZoneDNSName() = %q, want %q", got, want)
	}
	srv := wellFormed().Recordsets[5]
	if got, want := RecordsetDNSName("a1b2c3d4", srv, "dizzy.test."), "_sip._tcp.rs-0003.dizzy-a1b2c3d4-zone-0002.dizzy.test."; got != want {
		t.Errorf("RecordsetDNSName() = %q, want %q", got, want)
	}
}

// TestUpdated asserts Updated takes over the TTL and the records of the update,
// drops the update, keeps the rest, and leaves the plan as it was.
func TestUpdated(t *testing.T) {
	p := wellFormed()
	got := p.Recordsets[0].Updated()
	want := Recordset{
		Name: "zone-0001-rs-0001", Zone: "zone-0001", Label: "rs-0001", Type: "A",
		TTL: 600, Records: []string{"192.0.2.3"}, Lookup: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Updated() = %+v, want %+v", got, want)
	}
	if got := p.Recordsets[1].Updated(); !reflect.DeepEqual(got, p.Recordsets[1]) {
		t.Errorf("Updated() without an update = %+v, want it unchanged", got)
	}
	if !reflect.DeepEqual(p, wellFormed()) {
		t.Error("Updated() changed the plan")
	}
}

// TestCounts asserts a marked recordset with an update counts for two lookups.
func TestCounts(t *testing.T) {
	p := wellFormed()
	if got := p.Updates(); got != 2 {
		t.Errorf("Updates() = %d, want 2", got)
	}
	if got := p.Lookups(); got != 3 {
		t.Errorf("Lookups() = %d, want 3", got)
	}
	if u, l := (&Plan{}).Updates(), (&Plan{}).Lookups(); u != 0 || l != 0 {
		t.Errorf("empty plan counts %d updates and %d lookups, want 0 and 0", u, l)
	}
}

// TestSummary pins the bytes "designate apply --dry-run" prints, with and
// without recordsets.
func TestSummary(t *testing.T) {
	for _, tc := range []struct {
		plan *Plan
		want string
	}{
		{wellFormed(), `Plan for scenario "test" (seed 42)
  zone suffix:  dizzy.test.
  zones:        2
  recordsets:   6 (A 1, AAAA 1, CNAME 1, TXT 1, MX 1, SRV 1)
  updates:      2
  lookups:      3
`},
		{&Plan{Scenario: "empty", Seed: 7, ZoneSuffix: "example.org."}, `Plan for scenario "empty" (seed 7)
  zone suffix:  example.org.
  zones:        0
  recordsets:   0
  updates:      0
  lookups:      0
`},
	} {
		if got := tc.plan.Summary(); got != tc.want {
			t.Errorf("Summary() =\n%s\nwant\n%s", got, tc.want)
		}
	}
}

// TestJSONEncoding pins the JSON field names and their order, the shape of the
// plan file and of the golden plan. The update and the lookup mark are left out
// when a recordset has none.
func TestJSONEncoding(t *testing.T) {
	p := wellFormed()
	p.Zones, p.Recordsets = p.Zones[:1], p.Recordsets[:2]
	got, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("encoding the plan: %v", err)
	}
	want := `{"scenario":"test","seed":42,"zoneSuffix":"dizzy.test.","zones":[{"name":"zone-0001"}],"recordsets":[` +
		`{"name":"zone-0001-rs-0001","zone":"zone-0001","label":"rs-0001","type":"A","ttl":300,"records":["192.0.2.1","192.0.2.2"],"update":{"ttl":600,"records":["192.0.2.3"]},"lookup":true},` +
		`{"name":"zone-0002-rs-0001","zone":"zone-0002","label":"rs-0001","type":"AAAA","ttl":300,"records":["2001:db8::1"]}]}`
	if string(got) != want {
		t.Errorf("plan encodes as\n%s\nwant\n%s", got, want)
	}
	if strings.Contains(string(got), "null") {
		t.Error("plan encodes a null")
	}
}
