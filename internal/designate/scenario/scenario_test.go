package scenario

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

// floatPtr returns a pointer to f, for building the *float64 chaos field
// (UpdateRatio) in test fixtures.
func floatPtr(f float64) *float64 { return &f }

// smallScenario is the compact scenario backing the golden test; it mirrors the
// shipped scenarios/designate/small.yaml without its chaos block, so the profile
// test can tie to it.
func smallScenario() Scenario {
	return Scenario{
		Name:       "small",
		Seed:       42,
		ZoneSuffix: "dizzy.test.",
		Resources:  Resources{Zones: 5, Recordsets: 25},
		Distribution: Distribution{
			RecordsPerRecordset: Range{Min: 1, Max: 3},
			TTL:                 Range{Min: 300, Max: 3600},
			UpdateRatio:         0.3,
		},
	}
}

// smallYAML is smallScenario as a file spells it, without a chaos block.
const smallYAML = `name: small
seed: 42
zone_suffix: dizzy.test.
resources:
  zones: 5
  recordsets: 25
distribution:
  records_per_recordset: { min: 1, max: 3 }
  ttl: { min: 300, max: 3600 }
  update_ratio: 0.3
  lookup_ratio: 0
`

// TestParse confirms a scenario spelling out every key decodes into the matching
// fields and validates, without a chaos block as well, which then stays nil.
func TestParse(t *testing.T) {
	want := smallScenario()
	withChaos := smallScenario()
	withChaos.Chaos = &Chaos{
		Duration:    Duration(5 * time.Minute),
		Interval:    Interval{Min: Duration(200 * time.Millisecond), Max: Duration(3 * time.Second)},
		Parallel:    Parallel{Max: 4},
		ChurnRatio:  0.5,
		TargetFill:  0.8,
		UpdateRatio: floatPtr(0.3),
		BucketWidth: Duration(30 * time.Minute),
	}
	chaos := `chaos:
  duration: 5m
  interval: { min: 200ms, max: 3s }
  parallel: { max: 4 }
  churn_ratio: 0.5
  target_fill: 0.8
  update_ratio: 0.3
  bucket_width: 30m
`
	for _, tc := range []struct {
		name, yaml string
		want       Scenario
	}{
		{"without a chaos block", smallYAML, want},
		{"with a chaos block", smallYAML + chaos, withChaos},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Parse([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("Parse() = %v, want nil", err)
			}
			if !reflect.DeepEqual(s, tc.want) {
				t.Errorf("Parse() = %+v (chaos %+v), want %+v (chaos %+v)", s, s.Chaos, tc.want, tc.want.Chaos)
			}
			if err := s.Validate(); err != nil {
				t.Errorf("Validate() = %v, want nil", err)
			}
		})
	}
}

// TestParseRejectsUnknownKey confirms strict unmarshal fails loudly on a key the
// schema does not know, at every level.
func TestParseRejectsUnknownKey(t *testing.T) {
	for yaml, field := range map[string]string{
		"zone_sufix: dizzy.test.\n":                        "zone_sufix",
		"resources:\n  records: 3\n":                       "records",
		"distribution:\n  ttl: { min: 1, max: 2, avg: 1 }": "avg",
		"chaos:\n  retrieve_ratio: 0.3\n":                  "retrieve_ratio",
	} {
		_, err := Parse([]byte("name: x\n" + yaml))
		if want := "field " + field + " not found"; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) = %v, want an error containing %q", yaml, err, want)
		}
	}
}

// TestParseChaosMalformedDuration confirms every duration key of the chaos
// block fails Parse on a string time.ParseDuration rejects, naming the string.
func TestParseChaosMalformedDuration(t *testing.T) {
	for _, block := range []string{
		"  duration: soon\n",
		"  interval: { min: soon, max: 3s }\n",
		"  interval: { min: 200ms, max: soon }\n",
		"  bucket_width: soon\n",
	} {
		_, err := Parse([]byte("name: x\nchaos:\n" + block))
		if want := `parsing duration "soon"`; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse() of %q = %v, want an error containing %q", block, err, want)
		}
	}
}

// TestParseChaosUpdateRatio confirms the chaos block's update_ratio keeps an
// omitted key apart from an explicit zero: omitted parses to nil, so the command
// falls back to its default, while update_ratio: 0 parses to a pointer to 0,
// which disables the updates.
func TestParseChaosUpdateRatio(t *testing.T) {
	for line, want := range map[string]*float64{
		"":                      nil,
		"  update_ratio: 0\n":   floatPtr(0),
		"  update_ratio: 0.7\n": floatPtr(0.7),
	} {
		s, err := Parse([]byte("name: x\nchaos:\n  duration: 5m\n" + line))
		if err != nil {
			t.Fatalf("Parse() with %q = %v, want nil", line, err)
		}
		if got := s.Chaos.UpdateRatio; !reflect.DeepEqual(got, want) {
			t.Errorf("chaos.update_ratio with %q = %s, want %s", line, describeRatio(got), describeRatio(want))
		}
	}
}

// describeRatio renders an optional ratio for a test failure message, since
// %v on a *float64 prints the address rather than the value.
func describeRatio(r *float64) string {
	if r == nil {
		return "nil"
	}
	return fmt.Sprintf("&%v", *r)
}

// suffixOfLength returns a valid zone suffix of n characters with the trailing
// dot, for n from 194 to 256.
func suffixOfLength(n int) string {
	label := strings.Repeat("a", 63) + "."
	return strings.Repeat(label, 2) + strings.Repeat("b", n-2*64-64-1) + "." + label
}

// TestValidate asserts Validate accepts the fixture and its edge cases and
// rejects each malformed variant with a message that names the offending key.
// Every case starts from smallScenario.
func TestValidate(t *testing.T) {
	// The longest name of smallScenario below its suffix is
	// _sip._tcp.rs-0005.dizzy-00000000-zone-0005. with 43 characters.
	const below = 43

	tests := []struct {
		name   string
		mutate func(*Scenario)
		// wantErr is the start of the expected error; empty means valid.
		wantErr string
	}{
		{"valid", func(*Scenario) {}, ""},
		{"empty name", func(s *Scenario) { s.Name = "" }, "name must not be empty"},

		{"no resources", func(s *Scenario) { s.Resources = Resources{} }, ""},
		{"zones without recordsets", func(s *Scenario) { s.Resources.Recordsets = 0 }, ""},
		{"recordsets without a zone", func(s *Scenario) { s.Resources.Zones = 0 }, "resources.zones must be at least 1 when resources.recordsets > 0, got 0"},
		{"fewer recordsets than zones", func(s *Scenario) { s.Resources = Resources{Zones: 9, Recordsets: 2} }, ""},
		{"negative zones", func(s *Scenario) { s.Resources.Zones = -1 }, "resources.zones must not be negative, got -1"},
		{"too many zones", func(s *Scenario) { s.Resources.Zones = 1_000_001 }, "resources.zones exceeds the limit of 1000000, got 1000001"},
		{"negative recordsets", func(s *Scenario) { s.Resources.Recordsets = -1 }, "resources.recordsets must not be negative, got -1"},
		{"too many recordsets", func(s *Scenario) { s.Resources.Recordsets = 1_000_001 }, "resources.recordsets exceeds the limit of 1000000, got 1000001"},
		{"counts at their limit", func(s *Scenario) { s.Resources = Resources{Zones: 1_000_000, Recordsets: 1_000_000} }, ""},

		{"suffix absent or empty", func(s *Scenario) { s.ZoneSuffix = "" }, `zone_suffix: name "" has no trailing dot`},
		{"suffix without a trailing dot", func(s *Scenario) { s.ZoneSuffix = "dizzy.test" }, `zone_suffix: name "dizzy.test" has no trailing dot`},
		{"suffix in upper case", func(s *Scenario) { s.ZoneSuffix = "Dizzy.test." }, `zone_suffix: label "Dizzy" of name "Dizzy.test." may hold only`},
		{"suffix with a label of 64 characters", func(s *Scenario) { s.ZoneSuffix = strings.Repeat("a", 64) + ".test." }, "zone_suffix: label "},
		{"suffix with an empty label", func(s *Scenario) { s.ZoneSuffix = "." }, `zone_suffix: name "." has an empty label`},
		{"longest suffix", func(s *Scenario) { s.ZoneSuffix = suffixOfLength(254 - below) }, ""},
		{"suffix one character too long", func(s *Scenario) { s.ZoneSuffix = suffixOfLength(255 - below) }, `zone_suffix is too long for the names below it: name "_sip._tcp.rs-0005.dizzy-00000000-zone-0005.`},
		{"recordset number that makes the name too long", func(s *Scenario) {
			s.ZoneSuffix = suffixOfLength(254 - below)
			s.Resources.Recordsets = 5*9999 + 1
		}, "zone_suffix is too long for the names below it: "},
		{"zone number that makes the name too long", func(s *Scenario) {
			s.ZoneSuffix = suffixOfLength(254 - below)
			s.Resources.Zones = 10000
		}, "zone_suffix is too long for the names below it: "},
		{"suffix too long without any resource", func(s *Scenario) {
			s.ZoneSuffix = suffixOfLength(255 - below)
			s.Resources = Resources{}
		}, "zone_suffix is too long for the names below it: "},

		{"negative records", func(s *Scenario) { s.Distribution.RecordsPerRecordset.Min = -1 }, "distribution.records_per_recordset.min must not be negative, got -1"},
		{"no records", func(s *Scenario) { s.Distribution.RecordsPerRecordset.Min = 0 }, "distribution.records_per_recordset.min must be at least 1 when resources.recordsets > 0, got 0"},
		{"inverted records", func(s *Scenario) { s.Distribution.RecordsPerRecordset.Min = 4 }, "distribution.records_per_recordset.min (4) must not exceed distribution.records_per_recordset.max (3)"},
		{"too many records", func(s *Scenario) { s.Distribution.RecordsPerRecordset.Max = 101 }, "distribution.records_per_recordset.max exceeds the limit of 100, got 101"},
		{"most records", func(s *Scenario) { s.Distribution.RecordsPerRecordset = Range{Min: 100, Max: 100} }, ""},
		{"negative TTL", func(s *Scenario) { s.Distribution.TTL.Min = -1 }, "distribution.ttl.min must not be negative, got -1"},
		{"TTL 0", func(s *Scenario) { s.Distribution.TTL.Min = 0 }, "distribution.ttl.min must be at least 1 when resources.recordsets > 0, got 0"},
		{"inverted TTL", func(s *Scenario) { s.Distribution.TTL.Max = 299 }, "distribution.ttl.min (300) must not exceed distribution.ttl.max (299)"},
		{"TTL too large", func(s *Scenario) { s.Distribution.TTL.Max = 1 << 31 }, "distribution.ttl.max exceeds the limit of 2147483647, got 2147483648"},
		{"largest TTL", func(s *Scenario) { s.Distribution.TTL = Range{Min: 1<<31 - 1, Max: 1<<31 - 1} }, ""},
		{"ranges left out without recordsets", func(s *Scenario) {
			s.Resources.Recordsets = 0
			s.Distribution = Distribution{}
		}, ""},
	}
	for key, set := range map[string]func(*Scenario, float64){
		"distribution.update_ratio": func(s *Scenario, v float64) { s.Distribution.UpdateRatio = v },
		"distribution.lookup_ratio": func(s *Scenario, v float64) { s.Distribution.LookupRatio = v },
	} {
		for v, wantErr := range ratioCases(key) {
			tests = append(tests, struct {
				name    string
				mutate  func(*Scenario)
				wantErr string
			}{fmt.Sprintf("%s %v", key, v), func(s *Scenario) { set(s, v) }, wantErr})
		}
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := smallScenario()
			tc.mutate(&s)
			checkError(t, s.Validate(), tc.wantErr)
		})
	}
}

// ratioCases maps values of the ratio key to the error Validate has for each,
// empty for a valid one.
func ratioCases(key string) map[float64]string {
	return map[float64]string{
		0:          "",
		1:          "",
		-0.1:       key + " must be between 0 and 1, got -0.1",
		1.1:        key + " must be between 0 and 1, got 1.1",
		math.NaN(): key + " must be between 0 and 1, got NaN",
	}
}

// checkError fails the test unless err starts with want, or is nil when want is
// empty.
func checkError(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Errorf("Validate() = %v, want nil", err)
	case want != "" && (err == nil || !strings.HasPrefix(err.Error(), want)):
		t.Errorf("Validate() = %v, want an error starting with %q", err, want)
	}
}

// TestValidateChaosBlock asserts Validate checks every key of the chaos block
// and names it, and accepts a block that sets nothing.
func TestValidateChaosBlock(t *testing.T) {
	type tc struct {
		name    string
		chaos   Chaos
		wantErr string
	}
	tests := []tc{
		{"empty block", Chaos{}, ""},
		{"negative duration", Chaos{Duration: -1}, "chaos.duration must not be negative, got -1ns"},
		{"negative bucket width", Chaos{BucketWidth: -1}, "chaos.bucket_width must not be negative, got -1ns"},
		{"negative interval", Chaos{Interval: Interval{Min: -1}}, "chaos.interval.min must not be negative, got -1ns"},
		{"inverted interval", Chaos{Interval: Interval{Min: 2, Max: 1}}, "chaos.interval.min (2ns) must not exceed chaos.interval.max (1ns)"},
		{"negative fan-out", Chaos{Parallel: Parallel{Max: -1}}, "chaos.parallel.max must not be negative, got -1"},
	}
	for key, block := range map[string]func(float64) Chaos{
		"chaos.churn_ratio":  func(v float64) Chaos { return Chaos{ChurnRatio: v} },
		"chaos.target_fill":  func(v float64) Chaos { return Chaos{TargetFill: v} },
		"chaos.update_ratio": func(v float64) Chaos { return Chaos{UpdateRatio: &v} },
	} {
		for v, wantErr := range ratioCases(key) {
			tests = append(tests, tc{fmt.Sprintf("%s %v", key, v), block(v), wantErr})
		}
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := smallScenario()
			s.Chaos = &tc.chaos
			checkError(t, s.Validate(), tc.wantErr)
		})
	}
}

// TestSet asserts every documented override key reaches its field, and that a
// NaN, which parses as a number, is left for Validate to refuse.
func TestSet(t *testing.T) {
	var s Scenario
	for key, value := range map[string]string{
		"seed":                                   "7",
		"zone_suffix":                            "example.org.",
		"resources.zones":                        " 2 ",
		"resources.recordsets":                   "3",
		"distribution.records_per_recordset.min": "4",
		"distribution.records_per_recordset.max": "5",
		"distribution.ttl.min":                   "60",
		"distribution.ttl.max":                   "61",
		"distribution.update_ratio":              "0.25",
		"distribution.lookup_ratio":              "1",
	} {
		if err := s.Set(key, value); err != nil {
			t.Errorf("Set(%q, %q) = %v, want nil", key, value, err)
		}
	}
	want := Scenario{
		Seed:       7,
		ZoneSuffix: "example.org.",
		Resources:  Resources{Zones: 2, Recordsets: 3},
		Distribution: Distribution{
			RecordsPerRecordset: Range{Min: 4, Max: 5},
			TTL:                 Range{Min: 60, Max: 61},
			UpdateRatio:         0.25,
			LookupRatio:         1,
		},
	}
	if s != want {
		t.Errorf("scenario after Set = %+v, want %+v", s, want)
	}

	s = smallScenario()
	if err := s.Set("distribution.lookup_ratio", "NaN"); err != nil {
		t.Fatalf("Set(NaN) = %v, want nil", err)
	}
	checkError(t, s.Validate(), "distribution.lookup_ratio must be between 0 and 1, got NaN")
}

// TestSetErrors asserts an unknown key, the chaos keys among them, and a value
// that does not parse are errors that leave the scenario as it was.
func TestSetErrors(t *testing.T) {
	for _, tc := range []struct{ key, value, wantErr string }{
		{"zone_sufix", "x.", `unknown override key "zone_sufix"`},
		{"chaos.update_ratio", "0", `unknown override key "chaos.update_ratio"`},
		{"", "1", `unknown override key ""`},
		{"seed", "x", `override seed: "x" is not an integer`},
		{"resources.zones", "1.5", `override resources.zones: "1.5" is not an integer`},
		{"distribution.ttl.max", "", `override distribution.ttl.max: "" is not an integer`},
		{"distribution.update_ratio", "half", `override distribution.update_ratio: "half" is not a number`},
	} {
		s := smallScenario()
		if err := s.Set(tc.key, tc.value); err == nil || err.Error() != tc.wantErr {
			t.Errorf("Set(%q, %q) = %v, want %q", tc.key, tc.value, err, tc.wantErr)
		}
		if s != smallScenario() {
			t.Errorf("Set(%q, %q) changed the scenario to %+v", tc.key, tc.value, s)
		}
	}
}
