package scenario

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	mixplan "github.com/B42Labs/dizzy/internal/mix/plan"
	novaplan "github.com/B42Labs/dizzy/internal/nova/plan"
	novascenario "github.com/B42Labs/dizzy/internal/nova/scenario"
	octaviaplan "github.com/B42Labs/dizzy/internal/octavia/plan"
)

var update = flag.Bool("update", false, "update golden files")

// smallScenario equals the shipped small profile: six servers, three for the
// CI persona on two networks, two for the Gardener persona in one cluster and
// one for the Legacy persona on one network, and four disabled lanes on the
// small profiles. It backs the golden tests.
func smallScenario() Scenario {
	return Scenario{
		Name:      "small",
		Seed:      42,
		Image:     "cirros",
		Flavor:    "m1.tiny",
		Services:  []string{},
		Resources: Resources{Servers: 6},
		Personas: Personas{
			CI: CI{
				Share:            0.5,
				Networks:         2,
				VolumesPerServer: novascenario.Range{Min: 0, Max: 1},
				VolumeGiB:        novascenario.Range{Min: 1, Max: 2},
				Interval: novascenario.Interval{
					Min: novascenario.Duration(100 * time.Millisecond),
					Max: novascenario.Duration(time.Second),
				},
				ChurnRatio: 0.5,
				TargetFill: 0.6,
			},
			Gardener: gardenerBlock(),
			Legacy:   legacyBlock(),
		},
		Lanes: Lanes{
			Cinder:   CinderLane{Lane: Lane{Profile: "small"}},
			Glance:   Lane{Profile: "small"},
			Keystone: KeystoneLane{Lane: Lane{Profile: "small"}},
			Neutron:  NeutronLane{Lane: Lane{Profile: "small"}},
		},
		Chaos: &Chaos{
			Duration: novascenario.Duration(5 * time.Minute),
			Parallel: novascenario.Parallel{Max: 4},
		},
	}
}

// legacyBlock is the legacy block of the shipped small profile.
func legacyBlock() Legacy {
	return Legacy{
		Share:            0.2,
		Networks:         1,
		ResizeFlavor:     "m1.small",
		VolumesPerServer: novascenario.Range{Min: 1, Max: 2},
		VolumeGiB:        novascenario.Range{Min: 1, Max: 2},
		PortsPerServer:   novascenario.Range{Min: 0, Max: 1},
		Interval: novascenario.Interval{
			Min: novascenario.Duration(10 * time.Second),
			Max: novascenario.Duration(time.Minute),
		},
	}
}

// gardenerBlock is the gardener block of the shipped small profile, with its
// octavia block, which only services: [octavia] reads.
func gardenerBlock() Gardener {
	return Gardener{
		Share:     0.3,
		Clusters:  1,
		Policy:    "soft-anti-affinity",
		VolumeGiB: novascenario.Range{Min: 1, Max: 2},
		Interval: novascenario.Interval{
			Min: novascenario.Duration(10 * time.Second),
			Max: novascenario.Duration(time.Minute),
		},
		Octavia: profileOctavia(),
	}
}

// profileOctavia is the octavia block every shipped profile carries: the
// cloud's default provider, one load balancer per cluster with two listeners,
// a health monitor on every pool, and TLS on half of the load balancers without
// a read grant.
func profileOctavia() GardenerOctavia {
	return GardenerOctavia{LoadBalancers: 1, Listeners: 2, HealthMonitors: true, TLSShare: 0.5}
}

// marshal encodes v as the indented JSON mix generate writes.
func marshal(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return append(data, '\n')
}

func TestGenerateDeterministic(t *testing.T) {
	p1, err := smallScenario().Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	p2, err := smallScenario().Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	if !bytes.Equal(marshal(t, p1), marshal(t, p2)) {
		t.Error("the same scenario and seed produced different plans")
	}
}

func TestGenerateSeedChangesPlan(t *testing.T) {
	s := smallScenario()
	p1, err := s.Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	s.Seed = 7
	p2, err := s.Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	if bytes.Equal(marshal(t, p1), marshal(t, p2)) {
		t.Error("different seeds produced identical plans")
	}
}

func TestGenerateGolden(t *testing.T) {
	p, err := smallScenario().Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	got := marshal(t, p)
	if bytes.Contains(got, []byte(`"lanes"`)) {
		t.Errorf("plan without an enabled lane has a lanes key:\n%s", got)
	}
	checkGolden(t, filepath.Join("testdata", "golden", "small.plan.json"), got)
}

// checkGolden compares got with the golden file at path, or writes it there
// with -update.
func checkGolden(t *testing.T, path string, got []byte) {
	t.Helper()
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

// TestGenerateWithLanesGolden confirms the small scenario with every lane on
// the bundled small profile emits the four lanes in canonical order, each
// under its derived seed, byte-identically on a second call.
func TestGenerateWithLanesGolden(t *testing.T) {
	s := smallScenario()
	enableAllLanes(&s)
	generate := func() []byte {
		ls, err := s.LoadLanes(noRead(t))
		if err != nil {
			t.Fatalf("LoadLanes: %v", err)
		}
		p, err := s.Generate(ls)
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		var names []string
		for _, l := range p.Lanes {
			names = append(names, l.Name)
			if l.Seed != PersonaSeed(42, l.Name) || l.Scenario() != "small/"+l.Name {
				t.Errorf("lane %s seed/scenario = %d/%s, want %d/small/%s", l.Name, l.Seed, l.Scenario(), PersonaSeed(42, l.Name), l.Name)
			}
		}
		if want := []string{"cinder", "glance", "keystone", "neutron"}; !reflect.DeepEqual(names, want) {
			t.Errorf("lanes = %v, want %v", names, want)
		}
		return marshal(t, p)
	}
	first := generate()
	if second := generate(); !bytes.Equal(first, second) {
		t.Error("the same scenario and lanes produced different plans")
	}
	checkGolden(t, filepath.Join("testdata", "golden", "small-lanes.plan.json"), first)
}

func TestGenerateEnabledLaneNotLoaded(t *testing.T) {
	s := smallScenario()
	s.Lanes.Cinder.Lane = Lane{Enabled: true, Profile: "small"}
	_, err := s.Generate(LaneScenarios{})
	if want := "lanes.cinder is enabled but its scenario was not loaded"; err == nil || err.Error() != want {
		t.Errorf("Generate() = %v, want %q", err, want)
	}
}

// loadLaneFile loads the scenarios of s with the lane named by lane switched
// on and moved from its profile to a scenario file, reading data as that file.
func loadLaneFile(t *testing.T, s Scenario, lane, data string) (Scenario, LaneScenarios) {
	t.Helper()
	for key, value := range map[string]string{"enabled": "true", "profile": "", "scenario": lane + ".yaml"} {
		if err := s.Set("lanes."+lane+"."+key, value); err != nil {
			t.Fatalf("Set: %v", err)
		}
	}
	var paths []string
	ls, err := s.LoadLanes(fileRead(data, &paths))
	if err != nil {
		t.Fatalf("LoadLanes: %v", err)
	}
	return s, ls
}

// TestGenerateWithLanesEmptyPlan confirms a lane whose scenario plans nothing
// to churn fails, under the emptiness rule of each service.
func TestGenerateWithLanesEmptyPlan(t *testing.T) {
	tests := []struct {
		name, lane, data string
	}{
		{"empty cinder file", "cinder", ""},
		{"no volumes", "cinder", "resources: { volumes: 0 }\n"},
		{"empty glance file", "glance", ""},
		{"keystone without projects and users", "keystone", "resources: { domains: 1, roles: 1 }\n"},
		{"empty neutron file", "neutron", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, ls := loadLaneFile(t, smallScenario(), tc.lane, tc.data)
			_, err := s.Generate(ls)
			if want := "lanes." + tc.lane + ": the scenario plans no resources to churn"; err == nil || err.Error() != want {
				t.Errorf("Generate = %v, want %q", err, want)
			}
		})
	}
}

func TestGenerateWithLanesWrapsScenarioError(t *testing.T) {
	s, ls := loadLaneFile(t, smallScenario(), "cinder", "resources: { volumes: -1 }\n")
	_, err := s.Generate(ls)
	if want := "lanes.cinder: invalid scenario: resources.volumes must not be negative, got -1"; err == nil || err.Error() != want {
		t.Errorf("Generate = %v, want %q", err, want)
	}
}

// TestGenerateWithLanesIgnoresDisabledPointer confirms the scenario of a
// disabled lane is ignored, so the plan equals the one without lanes.
func TestGenerateWithLanesIgnoresDisabledPointer(t *testing.T) {
	_, ls := loadLaneFile(t, smallScenario(), "cinder", "resources: { volumes: 2 }\ndistribution: { volume_size_gib: { min: 1, max: 1 } }\n")
	p, err := smallScenario().Generate(ls)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	want, err := smallScenario().Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	if !bytes.Equal(marshal(t, p), marshal(t, want)) {
		t.Errorf("plan with a disabled lane's scenario = %s, want the plan without lanes", marshal(t, p))
	}
}

// TestGenerateSmallPlanShape confirms the small scenario divides its servers
// 3, 2 and 1 among the CI, the Gardener and the Legacy persona, in canonical
// order, each under its derived seed, and that only the Gardener persona is
// rolling and only the Legacy persona long-lived.
func TestGenerateSmallPlanShape(t *testing.T) {
	p, err := smallScenario().Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	if p.Scenario != "small" || p.Seed != 42 {
		t.Fatalf("plan = %s/%d, want small/42", p.Scenario, p.Seed)
	}
	type entry struct {
		name      string
		servers   int
		planned   int
		share     float64
		longLived bool
		rolling   bool
	}
	var got []entry
	for _, ps := range p.Personas {
		got = append(got, entry{ps.Name, ps.Servers, len(ps.Nova.Servers), ps.Share, ps.LongLived, ps.Rolling})
	}
	want := []entry{{"ci", 3, 3, 0.5, false, false}, {"gardener", 2, 2, 0.3, false, true}, {"legacy", 1, 1, 0.2, true, false}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("personas = %+v, want %+v", got, want)
	}
	for _, ps := range p.Personas {
		if ps.Seed != PersonaSeed(42, ps.Name) || ps.Nova.Scenario != "small/"+ps.Name || ps.Nova.Seed != ps.Seed ||
			ps.Nova.Image != "cirros" || ps.Nova.Flavor != "m1.tiny" {
			t.Errorf("%s compute plan provenance = %s/%d %s/%s, want small/%s with the persona seed, cirros and m1.tiny",
				ps.Name, ps.Nova.Scenario, ps.Nova.Seed, ps.Nova.Image, ps.Nova.Flavor, ps.Name)
		}
		for i, srv := range ps.Nova.Servers {
			if want := fmt.Sprintf("srv-%04d", i+1); srv.Name != want {
				t.Errorf("%s server %d = %q, want %q", ps.Name, i, srv.Name, want)
			}
		}
	}
	if ci, gardener, legacy := p.Personas[0].Nova, p.Personas[1].Nova, p.Personas[2].Nova; len(ci.Networks) != 2 || len(gardener.Networks) != 1 ||
		len(legacy.Networks) != 1 || legacy.ResizeFlavor != "m1.small" {
		t.Errorf("networks ci/gardener/legacy = %d/%d/%d, legacy resize flavor %q, want 2/1/1 and m1.small",
			len(ci.Networks), len(gardener.Networks), len(legacy.Networks), legacy.ResizeFlavor)
	}
}

// TestCIPersonaShape confirms a CI server has exactly one network, no extra
// port and no lifecycle operation, so its churn node is never mutated.
func TestCIPersonaShape(t *testing.T) {
	s := smallScenario()
	s.Resources.Servers = 40
	s.Personas.CI.VolumesPerServer.Max = 3
	p, err := s.Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	np := p.Personas[0].Nova
	if len(np.Ports) != 0 || np.ResizeFlavor != "" {
		t.Errorf("compute plan has %d ports and resize flavor %q, want none", len(np.Ports), np.ResizeFlavor)
	}
	for _, srv := range np.Servers {
		if len(srv.Networks) != 1 || srv.StopStart != "" || srv.Resize || srv.LiveMigrate || srv.Delete || srv.BootFromVolume || srv.UserData {
			t.Errorf("server %+v is not a plain CI server", srv)
		}
	}
	if len(np.Volumes) == 0 {
		t.Error("forty servers with up to three volumes each drew no volume")
	}
}

func TestGenerateZeroServers(t *testing.T) {
	s := smallScenario()
	s.Resources.Servers = 0
	_, err := s.Generate(LaneScenarios{})
	if want := "generated plan failed validation: plan has no persona with at least one server"; err == nil || err.Error() != want {
		t.Errorf("Generate() = %v, want %q", err, want)
	}
}

func TestGenerateInvalidScenario(t *testing.T) {
	s := smallScenario()
	s.Name = ""
	_, err := s.Generate(LaneScenarios{})
	if err == nil || !strings.HasPrefix(err.Error(), "invalid scenario: ") {
		t.Errorf("Generate() = %v, want an error starting with %q", err, "invalid scenario: ")
	}
}

// TestGenerateServicesNonNil confirms a scenario without services still emits
// "services": [] rather than null.
func TestGenerateServicesNonNil(t *testing.T) {
	s := smallScenario()
	s.Services = nil
	p, err := s.Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	if !bytes.Contains(marshal(t, p), []byte(`"services": []`)) {
		t.Errorf("plan JSON lacks \"services\": []:\n%s", marshal(t, p))
	}
}

func TestPersonaSeed(t *testing.T) {
	h := fnv.New64a()
	_, _ = h.Write([]byte("ci"))
	if got, want := PersonaSeed(42, "ci"), 42^int64(h.Sum64()); got != want {
		t.Errorf("PersonaSeed(42, ci) = %d, want %d", got, want)
	}
	if PersonaSeed(42, "ci") == PersonaSeed(42, "legacy") {
		t.Error("PersonaSeed gives ci and legacy the same seed")
	}
}

// TestLegacyPersonaShape confirms a Legacy server carries every operation the
// persona exercises, on one network, and that every Legacy volume and port is
// detached and re-attached.
func TestLegacyPersonaShape(t *testing.T) {
	s := smallScenario()
	s.Resources.Servers = 40
	p, err := s.Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	np := p.Personas[2].Nova
	for _, srv := range np.Servers {
		if srv.StopStart != "soft" || !srv.Resize || !srv.LiveMigrate || !srv.ColdMigrate || len(srv.Networks) != 1 {
			t.Errorf("server %+v, want soft stop/start, resize, live and cold migration and one network", srv)
		}
		if srv.Delete || srv.BootFromVolume || srv.UserData {
			t.Errorf("server %+v carries an operation the Legacy persona does not use", srv)
		}
	}
	if len(np.Volumes) == 0 || len(np.Ports) == 0 {
		t.Fatalf("eight servers drew %d volumes and %d ports, want some of each", len(np.Volumes), len(np.Ports))
	}
	for _, v := range np.Volumes {
		if !v.Detach {
			t.Errorf("volume %+v is not detached", v)
		}
	}
	for _, pt := range np.Ports {
		if !pt.Detach {
			t.Errorf("port %+v is not detached", pt)
		}
	}
}

// TestLegacyWithoutResizeFlavor confirms an empty resize flavor turns resize
// off, and that zero volume and port ranges give empty lists.
func TestLegacyWithoutResizeFlavor(t *testing.T) {
	s := smallScenario()
	s.Personas.Legacy.ResizeFlavor = ""
	s.Personas.Legacy.VolumesPerServer = novascenario.Range{}
	s.Personas.Legacy.PortsPerServer = novascenario.Range{}
	p, err := s.Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	np := p.Personas[2].Nova
	for _, srv := range np.Servers {
		if srv.Resize || !srv.ColdMigrate {
			t.Errorf("server %+v, want no resize and a cold migration", srv)
		}
	}
	data := string(marshal(t, np))
	if strings.Contains(data, `"resizeFlavor"`) || !strings.Contains(data, `"volumes": []`) || !strings.Contains(data, `"ports": []`) {
		t.Errorf("legacy compute plan = %s, want no resizeFlavor and empty volumes and ports", data)
	}
}

// TestLegacyWithoutColdMigration confirms cold_migration: false removes the
// cold migration from every Legacy server and changes nothing else in the
// plan, that cold_migration: true generates the plan of an omitted key, and
// that a Legacy persona without a server drops out with the key false.
func TestLegacyWithoutColdMigration(t *testing.T) {
	on, off := true, false
	generate := func(t *testing.T, cold *bool, share float64) *mixplan.Plan {
		t.Helper()
		s := smallScenario()
		s.Resources.Servers = 40
		s.Personas.Legacy.ColdMigration = cold
		s.Personas.Legacy.Share = share
		p, err := s.Generate(LaneScenarios{})
		if err != nil {
			t.Fatalf("Generate(): %v", err)
		}
		return p
	}
	legacyOf := func(p *mixplan.Plan) *novaplan.Plan {
		for _, ps := range p.Personas {
			if ps.Name == "legacy" {
				return ps.Nova
			}
		}
		return nil
	}

	t.Run("off", func(t *testing.T) {
		p := generate(t, &off, 0.2)
		np := legacyOf(p)
		if np == nil || len(np.Servers) == 0 {
			t.Fatalf("plan has no legacy server: %+v", p.Personas)
		}
		for _, srv := range np.Servers {
			if srv.ColdMigrate || !srv.LiveMigrate || !srv.Resize || srv.StopStart != "soft" {
				t.Errorf("server %+v, want soft stop/start, resize and live migration without cold migration", srv)
			}
		}
		if got := np.ColdMigrations(); got != 0 {
			t.Errorf("ColdMigrations() = %d, want 0", got)
		}
		if got, want := np.LiveMigrations(), len(np.Servers); got != want {
			t.Errorf("LiveMigrations() = %d, want %d", got, want)
		}
		if bytes.Contains(marshal(t, p), []byte(`"coldMigrate"`)) {
			t.Error(`plan with cold_migration: false contains "coldMigrate"`)
		}
	})

	t.Run("off equals the default without coldMigrate", func(t *testing.T) {
		def := generate(t, nil, 0.2)
		np := legacyOf(def)
		if np == nil || len(np.Servers) == 0 {
			t.Fatalf("default plan has no legacy server: %+v", def.Personas)
		}
		for i := range np.Servers {
			np.Servers[i].ColdMigrate = false
		}
		if got, want := marshal(t, generate(t, &off, 0.2)), marshal(t, def); !bytes.Equal(got, want) {
			t.Errorf("plan with cold_migration: false differs from the default plan without coldMigrate:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("true equals omitted", func(t *testing.T) {
		if got, want := marshal(t, generate(t, &on, 0.2)), marshal(t, generate(t, nil, 0.2)); !bytes.Equal(got, want) {
			t.Errorf("plan with cold_migration: true differs from the plan without the key:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("off without a legacy server", func(t *testing.T) {
		if p := generate(t, &off, 0); legacyOf(p) != nil {
			t.Errorf("personas = %+v, want no legacy persona with share 0", p.Personas)
		}
	})
}

// TestGenerateLegacyOnly confirms a scenario whose CI and Gardener shares are
// 0 gives the Legacy persona every server.
func TestGenerateLegacyOnly(t *testing.T) {
	s := smallScenario()
	s.Personas.CI.Share, s.Personas.Gardener.Share = 0, 0
	s.Personas.Legacy.Share = 1
	p, err := s.Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	if len(p.Personas) != 1 || p.Personas[0].Name != "legacy" || p.Personas[0].Servers != 6 || p.Personas[0].Share != 1 {
		t.Errorf("personas = %+v, want legacy alone with 6 servers and share 1", p.Personas)
	}
}

// TestCIPlanJSONUnchangedKeys confirms the CI persona's entry carries neither
// longLived nor coldMigrate, so its plan JSON keeps its bytes, while the
// Legacy entry carries both, and that only the Gardener entry carries the
// rolling, serverGroups and group keys.
func TestCIPlanJSONUnchangedKeys(t *testing.T) {
	p, err := smallScenario().Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	for _, ps := range p.Personas {
		data := string(marshal(t, ps))
		want := ps.Name == "legacy"
		if strings.Contains(data, `"longLived"`) != want || strings.Contains(data, `"coldMigrate"`) != want {
			t.Errorf("persona %s JSON has longLived=%v coldMigrate=%v, want both %v",
				ps.Name, strings.Contains(data, `"longLived"`), strings.Contains(data, `"coldMigrate"`), want)
		}
		want = ps.Name == "gardener"
		for _, key := range []string{`"rolling"`, `"serverGroups"`, `"group"`} {
			if strings.Contains(data, key) != want {
				t.Errorf("persona %s JSON has %s = %v, want %v", ps.Name, key, !want, want)
			}
		}
	}
}

// TestGardenerPersonaShape confirms the Gardener persona of the small
// scenario is one cluster: one network, one soft-anti-affinity group, and two
// workers that each name both and have one data volume, with no port, and
// that the persona is the only rolling one.
func TestGardenerPersonaShape(t *testing.T) {
	p, err := smallScenario().Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	var names []string
	for _, ps := range p.Personas {
		names = append(names, ps.Name)
		if ps.Rolling != (ps.Name == "gardener") {
			t.Errorf("persona %s rolling = %v", ps.Name, ps.Rolling)
		}
	}
	if want := []string{"ci", "gardener", "legacy"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("personas = %v, want %v", names, want)
	}
	g := p.Personas[1]
	np := g.Nova
	if g.Servers != 2 || np.Scenario != "small/gardener" || g.Seed != PersonaSeed(42, "gardener") {
		t.Errorf("gardener = %d servers, scenario %s, seed %d, want 2, small/gardener and the persona seed", g.Servers, np.Scenario, g.Seed)
	}
	if len(np.Networks) != 1 || np.Networks[0].Name != "net-0001" {
		t.Errorf("networks = %+v, want net-0001 alone", np.Networks)
	}
	if want := []novaplan.ServerGroup{{Name: "grp-0001", Policy: "soft-anti-affinity"}}; !reflect.DeepEqual(np.ServerGroups, want) {
		t.Errorf("server groups = %+v, want %+v", np.ServerGroups, want)
	}
	for _, srv := range np.Servers {
		if !reflect.DeepEqual(srv.Networks, []string{"net-0001"}) || srv.Group != "grp-0001" ||
			srv.StopStart != "" || srv.Resize || srv.LiveMigrate || srv.ColdMigrate || srv.Delete || srv.BootFromVolume {
			t.Errorf("server %+v, want a plain worker on net-0001 in grp-0001", srv)
		}
	}
	perServer := map[string]int{}
	for _, v := range np.Volumes {
		perServer[v.Server]++
	}
	if len(np.Volumes) != 2 || perServer["srv-0001"] != 1 || perServer["srv-0002"] != 1 || len(np.Ports) != 0 {
		t.Errorf("volumes = %+v, ports = %d, want one volume per worker and no port", np.Volumes, len(np.Ports))
	}
}

// TestGardenerClustersRoundRobin confirms the workers are spread over the
// clusters round-robin, so cluster sizes differ by at most one, and that each
// worker's network and group belong to the same cluster.
func TestGardenerClustersRoundRobin(t *testing.T) {
	s := smallScenario()
	s.Resources.Servers = 7
	s.Personas.CI.Share, s.Personas.Legacy.Share = 0, 0
	s.Personas.Gardener.Clusters = 3
	p, err := s.Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	np := p.Personas[0].Nova
	if len(np.Networks) != 3 || len(np.ServerGroups) != 3 {
		t.Fatalf("%d networks and %d groups, want 3 of each", len(np.Networks), len(np.ServerGroups))
	}
	size := map[string]int{}
	for _, srv := range np.Servers {
		size[srv.Group]++
		if len(srv.Networks) != 1 || strings.TrimPrefix(srv.Networks[0], "net-") != strings.TrimPrefix(srv.Group, "grp-") {
			t.Errorf("server %s is on %v in %s, want the network and group of one cluster", srv.Name, srv.Networks, srv.Group)
		}
	}
	if want := map[string]int{"grp-0001": 3, "grp-0002": 2, "grp-0003": 2}; !reflect.DeepEqual(size, want) {
		t.Errorf("cluster sizes = %v, want %v", size, want)
	}
}

// TestGenerateGardenerOnly confirms a scenario whose only share above 0 is the
// Gardener persona's gives it every server.
func TestGenerateGardenerOnly(t *testing.T) {
	s := smallScenario()
	s.Personas.CI.Share, s.Personas.Legacy.Share = 0, 0
	p, err := s.Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	if len(p.Personas) != 1 || p.Personas[0].Name != "gardener" || p.Personas[0].Servers != 6 || !p.Personas[0].Rolling {
		t.Errorf("personas = %+v, want gardener alone, rolling, with 6 servers", p.Personas)
	}
}

// octaviaScenario returns the small fixture with octavia opted in.
func octaviaScenario() Scenario {
	s := smallScenario()
	s.Services = []string{"octavia"}
	return s
}

// gardenerOf returns the gardener persona of p, failing the test without one.
func gardenerOf(t *testing.T, p *mixplan.Plan) mixplan.Persona {
	t.Helper()
	for _, ps := range p.Personas {
		if ps.Name == "gardener" {
			return ps
		}
	}
	t.Fatalf("personas = %+v, want a gardener persona", p.Personas)
	return mixplan.Persona{}
}

// TestGenerateGardenerFrontendSmall confirms the small fixture with octavia
// opted in gives its one cluster one load balancer on the cluster's network
// with listeners on 80 and 443, a pool of both workers behind each on one
// NodePort per pool, and a health monitor per pool, and that the CI and
// Legacy personas get no frontend.
func TestGenerateGardenerFrontendSmall(t *testing.T) {
	p, err := octaviaScenario().Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	if !reflect.DeepEqual(p.Services, []string{"octavia"}) {
		t.Errorf("services = %v, want [octavia]", p.Services)
	}
	want := &octaviaplan.Frontend{
		LoadBalancers: []octaviaplan.LoadBalancer{{Name: "lb-0001", Network: "net-0001"}},
		Listeners: []octaviaplan.Listener{
			{Name: "lsn-0001", LoadBalancer: "lb-0001", Port: 80},
			{Name: "lsn-0002", LoadBalancer: "lb-0001", Port: 443},
		},
		Pools: []octaviaplan.Pool{{Name: "pool-0001", Listener: "lsn-0001"}, {Name: "pool-0002", Listener: "lsn-0002"}},
		Members: []octaviaplan.ServerMember{
			{Name: "pool-0001-member-01", Pool: "pool-0001", Server: "srv-0001", Port: 30000},
			{Name: "pool-0001-member-02", Pool: "pool-0001", Server: "srv-0002", Port: 30000},
			{Name: "pool-0002-member-01", Pool: "pool-0002", Server: "srv-0001", Port: 30001},
			{Name: "pool-0002-member-02", Pool: "pool-0002", Server: "srv-0002", Port: 30001},
		},
		HealthMonitors: []octaviaplan.HealthMonitor{{Name: "hm-0001", Pool: "pool-0001"}, {Name: "hm-0002", Pool: "pool-0002"}},
	}
	g := gardenerOf(t, p)
	if !reflect.DeepEqual(g.Octavia, want) {
		t.Errorf("gardener frontend = %+v, want %+v", g.Octavia, want)
	}
	if workers := []string{g.Nova.Servers[0].Name, g.Nova.Servers[1].Name}; len(g.Nova.Servers) != 2 || !reflect.DeepEqual(workers, []string{"srv-0001", "srv-0002"}) {
		t.Errorf("gardener workers = %+v, want srv-0001 and srv-0002", g.Nova.Servers)
	}
	for _, ps := range p.Personas {
		if ps.Name == "gardener" {
			continue
		}
		if ps.Octavia != nil || bytes.Contains(marshal(t, ps), []byte(`"octavia"`)) {
			t.Errorf("persona %s has an octavia frontend: %s", ps.Name, marshal(t, ps))
		}
	}
}

// TestGenerateGardenerFrontendClusters confirms a frontend over several
// clusters: two load balancers per cluster on its network, three listeners
// each on 80, 443 and 8080, and every pool holding exactly the workers of its
// load balancer's cluster, in plan order, on a NodePort of its own.
func TestGenerateGardenerFrontendClusters(t *testing.T) {
	s := octaviaScenario()
	s.Resources.Servers = 7
	s.Personas.CI.Share, s.Personas.Legacy.Share = 0, 0
	s.Personas.Gardener.Clusters = 3
	s.Personas.Gardener.Octavia.LoadBalancers = 2
	s.Personas.Gardener.Octavia.Listeners = 3
	p, err := s.Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	g := gardenerOf(t, p)
	f := g.Octavia
	if f == nil {
		t.Fatal("gardener persona has no frontend")
	}
	if len(f.LoadBalancers) != 6 || len(f.Listeners) != 18 || len(f.Pools) != 18 || len(f.HealthMonitors) != 18 {
		t.Fatalf("frontend has %d load balancers, %d listeners, %d pools and %d health monitors, want 6, 18, 18 and 18",
			len(f.LoadBalancers), len(f.Listeners), len(f.Pools), len(f.HealthMonitors))
	}

	lbNetwork := map[string]string{}
	for _, lb := range f.LoadBalancers {
		lbNetwork[lb.Name] = lb.Network
	}
	wantNetworks := map[string]string{
		"lb-0001": "net-0001", "lb-0002": "net-0001",
		"lb-0003": "net-0002", "lb-0004": "net-0002",
		"lb-0005": "net-0003", "lb-0006": "net-0003",
	}
	if !reflect.DeepEqual(lbNetwork, wantNetworks) {
		t.Errorf("load balancer networks = %v, want %v", lbNetwork, wantNetworks)
	}

	listenerLB := map[string]string{}
	lbPorts := map[string][]int{}
	for _, l := range f.Listeners {
		listenerLB[l.Name] = l.LoadBalancer
		lbPorts[l.LoadBalancer] = append(lbPorts[l.LoadBalancer], l.Port)
	}
	for lb, ports := range lbPorts {
		if !reflect.DeepEqual(ports, []int{80, 443, 8080}) {
			t.Errorf("load balancer %s listens on %v, want [80 443 8080]", lb, ports)
		}
	}

	workers := map[string][]string{} // network to its cluster's workers, in plan order
	for _, srv := range g.Nova.Servers {
		workers[srv.Networks[0]] = append(workers[srv.Networks[0]], srv.Name)
	}
	if got := map[string]int{"net-0001": len(workers["net-0001"]), "net-0002": len(workers["net-0002"]), "net-0003": len(workers["net-0003"])}; !reflect.DeepEqual(got, map[string]int{"net-0001": 3, "net-0002": 2, "net-0003": 2}) {
		t.Fatalf("cluster sizes = %v, want 3, 2 and 2", got)
	}

	poolServers := map[string][]string{}
	poolPorts := map[string][]int{}
	for _, m := range f.Members {
		poolServers[m.Pool] = append(poolServers[m.Pool], m.Server)
		poolPorts[m.Pool] = append(poolPorts[m.Pool], m.Port)
	}
	var ports []int
	for _, pl := range f.Pools {
		network := lbNetwork[listenerLB[pl.Listener]]
		if !reflect.DeepEqual(poolServers[pl.Name], workers[network]) {
			t.Errorf("pool %s members are %v, want the workers %v of %s", pl.Name, poolServers[pl.Name], workers[network], network)
		}
		port := poolPorts[pl.Name][0]
		for _, other := range poolPorts[pl.Name] {
			if other != port {
				t.Errorf("pool %s members listen on %v, want one port", pl.Name, poolPorts[pl.Name])
			}
		}
		ports = append(ports, port)
	}
	var wantPorts []int
	for port := 30000; port <= 30017; port++ {
		wantPorts = append(wantPorts, port)
	}
	if !reflect.DeepEqual(ports, wantPorts) {
		t.Errorf("member ports by pool = %v, want 30000 to 30017", ports)
	}
}

// TestGenerateGardenerFrontendWithoutHealthMonitors confirms health_monitors:
// false gives an empty, non-nil health monitor list that encodes as [], and
// that the frontend carries the block's provider.
func TestGenerateGardenerFrontendWithoutHealthMonitors(t *testing.T) {
	s := octaviaScenario()
	s.Personas.Gardener.Octavia.HealthMonitors = false
	s.Personas.Gardener.Octavia.Provider = "ovn"
	p, err := s.Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	f := gardenerOf(t, p).Octavia
	if f == nil || f.HealthMonitors == nil || len(f.HealthMonitors) != 0 {
		t.Fatalf("frontend = %+v, want an empty, non-nil health monitor list", f)
	}
	if f.Provider != "ovn" || len(f.Pools) != 2 {
		t.Errorf("frontend provider %q with %d pools, want ovn with 2", f.Provider, len(f.Pools))
	}
	if data := marshal(t, f); !bytes.Contains(data, []byte(`"healthMonitors": []`)) || !bytes.Contains(data, []byte(`"provider": "ovn"`)) {
		t.Errorf("frontend JSON = %s, want \"healthMonitors\": [] and provider ovn", data)
	}
}

// TestGenerateOctaviaWithoutGardenerServer confirms octavia with a gardener
// persona that receives no server fails, instead of a plan that claims
// Octavia load it cannot produce.
func TestGenerateOctaviaWithoutGardenerServer(t *testing.T) {
	s := octaviaScenario()
	s.Resources.Servers = 1
	_, err := s.Generate(LaneScenarios{})
	want := `opt-in service "octavia" gives the gardener persona load balancers, but the gardener persona received no server of resources.servers (1)`
	if err == nil || err.Error() != want {
		t.Errorf("Generate() = %v, want %q", err, want)
	}
}

// TestGenerateOctaviaDeterministic confirms two runs with octavia opted in
// produce byte-identical plans, and that the opt-in adds the gardener's
// frontend and changes nothing else: the frontend draws nothing, so the
// compute plans stay those of the plan without it.
func TestGenerateOctaviaDeterministic(t *testing.T) {
	p1, err := octaviaScenario().Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	p2, err := octaviaScenario().Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	if !bytes.Equal(marshal(t, p1), marshal(t, p2)) {
		t.Error("the same scenario with octavia produced different plans")
	}

	without, err := smallScenario().Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	if bytes.Contains(marshal(t, without), []byte(`"octavia"`)) {
		t.Errorf("plan without the opt-in has an octavia key:\n%s", marshal(t, without))
	}
	p1.Services = []string{}
	for i := range p1.Personas {
		p1.Personas[i].Octavia = nil
	}
	if !bytes.Equal(marshal(t, p1), marshal(t, without)) {
		t.Errorf("plan with octavia, its frontend removed, = %s, want the plan without the opt-in", marshal(t, p1))
	}
}

// TestListenerPort confirms the listener ports of a Gardener load balancer:
// 80, 443, then consecutive ports from 8080 up to the tenth listener.
func TestListenerPort(t *testing.T) {
	var got []int
	for l := range maxGardenerListeners {
		got = append(got, listenerPort(l))
	}
	if want := []int{80, 443, 8080, 8081, 8082, 8083, 8084, 8085, 8086, 8087}; !reflect.DeepEqual(got, want) {
		t.Errorf("listener ports = %v, want %v", got, want)
	}
}

// TestGenerateOneServerDropsGardener confirms a Gardener persona that receives
// no server is left out of the plan without an error, though its cluster
// count exceeds its servers.
func TestGenerateOneServerDropsGardener(t *testing.T) {
	s := smallScenario()
	s.Resources.Servers = 1
	p, err := s.Generate(LaneScenarios{})
	if err != nil {
		t.Fatalf("Generate(): %v", err)
	}
	for _, ps := range p.Personas {
		if ps.Name == "gardener" {
			t.Errorf("personas = %+v, want no gardener persona", p.Personas)
		}
	}
}

// TestTLSLoadBalancers confirms the share is rounded up to whole load balancers,
// at least one, and that the binary error of a product does not add one.
func TestTLSLoadBalancers(t *testing.T) {
	for _, tc := range []struct {
		share float64
		n     int
		want  int
	}{
		{0.5, 1, 1}, {0.5, 2, 1}, {0.5, 3, 2}, {1, 3, 3}, {0.07, 100, 7}, {1e-12, 3, 1},
	} {
		if got := tlsLoadBalancers(tc.share, tc.n); got != tc.want {
			t.Errorf("tlsLoadBalancers(%v, %d) = %d, want %d", tc.share, tc.n, got, tc.want)
		}
	}
}

// TestGenerateTLSDeterministic confirms the certificates go to the port-443
// listeners of the first load balancers in plan order, that the plan carries the
// service user, that a second call and the services in the other order choose the
// same, and that without barbican the block's TLS keys leave no trace.
func TestGenerateTLSDeterministic(t *testing.T) {
	scenario := func(services ...string) Scenario {
		s := smallScenario()
		s.Services = services
		s.Resources.Servers = 20
		s.Personas.Gardener.Clusters = 3
		s.Personas.Gardener.Octavia.LoadBalancers = 2
		s.Personas.Gardener.Octavia.Listeners = 3
		s.Personas.Gardener.Octavia.ServiceUser = "u-octavia"
		return s
	}
	generate := func(s Scenario) *mixplan.Plan {
		p, err := s.Generate(LaneScenarios{})
		if err != nil {
			t.Fatalf("Generate(): %v", err)
		}
		return p
	}

	p := generate(scenario("octavia", "barbican"))
	f := gardenerOf(t, p).Octavia
	if f.ServiceUser != "u-octavia" {
		t.Errorf("service user = %q, want u-octavia", f.ServiceUser)
	}
	got := map[string]string{}
	for _, l := range f.Listeners {
		if l.Certificate != "" {
			got[l.Certificate] = fmt.Sprintf("%s:%d", l.LoadBalancer, l.Port)
		}
	}
	if want := map[string]string{"crt-0001": "lb-0001:443", "crt-0002": "lb-0002:443", "crt-0003": "lb-0003:443"}; !reflect.DeepEqual(got, want) {
		t.Errorf("certificates = %v, want %v", got, want)
	}

	if again := generate(scenario("octavia", "barbican")); !bytes.Equal(marshal(t, p), marshal(t, again)) {
		t.Error("the same scenario and seed produced different plans")
	}
	swapped := generate(scenario("barbican", "octavia"))
	if !reflect.DeepEqual(p.Personas, swapped.Personas) {
		t.Error("the order of services changed the personas of the plan")
	}

	without := marshal(t, generate(scenario("octavia")))
	for _, key := range []string{`"certificate"`, `"serviceUser"`} {
		if bytes.Contains(without, []byte(key)) {
			t.Errorf("the plan without barbican has a %s key", key)
		}
	}
}
