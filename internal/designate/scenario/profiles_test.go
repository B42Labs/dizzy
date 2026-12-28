package scenario

import (
	"io/fs"
	"reflect"
	"testing"
	"time"

	"github.com/B42Labs/dizzy/scenarios"
)

// profiles are the built-in Designate scenario profiles shipped under
// scenarios/designate/, smallest first, with the values they differ in.
var profiles = []struct {
	name              string
	zones, recordsets int
	duration          time.Duration
	parallel          int
}{
	{"small", 5, 25, 5 * time.Minute, 4},
	{"medium", 20, 200, 30 * time.Minute, 6},
	{"large", 50, 1000, time.Hour, 8},
}

// readProfile reads and parses a shipped Designate profile by name from the
// embedded scenarios filesystem, so the test does not depend on the process
// working directory.
func readProfile(t *testing.T, name string) Scenario {
	t.Helper()
	data, err := scenarios.Files.ReadFile("designate/" + name + ".yaml")
	if err != nil {
		t.Fatalf("reading profile designate/%s.yaml: %v", name, err)
	}
	s, err := Parse(data)
	if err != nil {
		t.Fatalf("parsing profile designate/%s.yaml: %v", name, err)
	}
	return s
}

// TestProfilesEmbedded asserts exactly the profiles this file knows are embedded
// under their service-scoped path.
func TestProfilesEmbedded(t *testing.T) {
	entries, err := fs.ReadDir(scenarios.Files, "designate")
	if err != nil {
		t.Fatalf("scenarios.Files lacks designate: %v", err)
	}
	if len(entries) != len(profiles) {
		t.Errorf("%d embedded profiles, want %d", len(entries), len(profiles))
	}
	for _, p := range profiles {
		if _, err := fs.Stat(scenarios.Files, "designate/"+p.name+".yaml"); err != nil {
			t.Errorf("scenarios.Files lacks the profile %s: %v", p.name, err)
		}
	}
}

// TestProfilesShipDefaults asserts the profiles differ only in their name and
// their counts, chaos block aside, and that all of them leave the lookup off.
func TestProfilesShipDefaults(t *testing.T) {
	for _, p := range profiles {
		want := smallScenario()
		want.Name = p.name
		want.Resources = Resources{Zones: p.zones, Recordsets: p.recordsets}
		got := readProfile(t, p.name)
		got.Chaos = nil
		if got != want {
			t.Errorf("scenarios/designate/%s.yaml = %+v, want %+v", p.name, got, want)
		}
		if got.Distribution.LookupRatio != 0 {
			t.Errorf("scenarios/designate/%s.yaml has lookup_ratio %v, want 0", p.name, got.Distribution.LookupRatio)
		}
	}
}

// TestProfilesShipChaosBlock asserts every profile carries a full chaos block,
// so `designate chaos` runs on it without further flags.
func TestProfilesShipChaosBlock(t *testing.T) {
	for _, p := range profiles {
		want := &Chaos{
			Duration:    Duration(p.duration),
			Interval:    Interval{Min: Duration(200 * time.Millisecond), Max: Duration(3 * time.Second)},
			Parallel:    Parallel{Max: p.parallel},
			ChurnRatio:  0.5,
			TargetFill:  0.8,
			UpdateRatio: floatPtr(0.3),
		}
		if got := readProfile(t, p.name).Chaos; !reflect.DeepEqual(got, want) {
			t.Errorf("chaos block of scenarios/designate/%s.yaml = %+v, want %+v", p.name, got, want)
		}
	}
}

// TestProfilesGenerateValidPlans asserts every profile expands into a valid plan
// with its counts, which stays within Designate's default quotas of 500
// recordsets and 500 records per zone and 20 records per recordset.
func TestProfilesGenerateValidPlans(t *testing.T) {
	for _, p := range profiles {
		t.Run(p.name, func(t *testing.T) {
			got := generate(t, readProfile(t, p.name))
			if len(got.Zones) != p.zones || len(got.Recordsets) != p.recordsets {
				t.Errorf("%d zones and %d recordsets, want %d and %d", len(got.Zones), len(got.Recordsets), p.zones, p.recordsets)
			}
			recordsets, records := make(map[string]int), make(map[string]int)
			for _, rs := range got.Recordsets {
				most := len(rs.Records)
				if rs.Update != nil {
					most = max(most, len(rs.Update.Records))
				}
				if most > 20 {
					t.Errorf("recordset %s has %d records, more than the default quota of 20", rs.Name, most)
				}
				recordsets[rs.Zone]++
				records[rs.Zone] += most
			}
			for zone, n := range recordsets {
				if n+2 > 500 || records[zone] > 500 {
					t.Errorf("zone %s has %d recordsets and %d records, more than a default quota of 500", zone, n+2, records[zone])
				}
			}
		})
	}
}

// TestProfilesGrowStrictly asserts zones, recordsets, and the planned updates
// grow from small to medium to large, so no two profiles have the same scale.
func TestProfilesGrowStrictly(t *testing.T) {
	var prev [3]int
	for _, p := range profiles {
		got := generate(t, readProfile(t, p.name))
		counts := [3]int{len(got.Zones), len(got.Recordsets), got.Updates()}
		for i, resource := range []string{"zones", "recordsets", "updates"} {
			if counts[i] <= prev[i] {
				t.Errorf("%s has %d %s, want more than the %d of the profile before it", p.name, counts[i], resource, prev[i])
			}
		}
		prev = counts
	}
}
