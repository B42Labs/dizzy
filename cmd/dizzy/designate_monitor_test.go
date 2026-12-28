package main

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/B42Labs/dizzy/internal/config"
	"github.com/B42Labs/dizzy/internal/designate"
	"github.com/B42Labs/dizzy/internal/designate/dnstest"
	designateplan "github.com/B42Labs/dizzy/internal/designate/plan"
	designatescenario "github.com/B42Labs/dizzy/internal/designate/scenario"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/run"
)

// sampleDesignatePlan is the plan of sampleDesignateScenarioYAML with the given
// lookup ratio.
func sampleDesignatePlan(t *testing.T, lookupRatio string) *designateplan.Plan {
	t.Helper()
	s, err := designatescenario.Parse([]byte(sampleDesignateScenarioYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if err := s.Set("distribution.lookup_ratio", lookupRatio); err != nil {
		t.Fatalf("Set: %v", err)
	}
	p, err := s.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	return p
}

// TestDesignateMonitorHelpWarnsOnePerProject confirms the help says that the
// sweep hits a concurrent run in the same project.
func TestDesignateMonitorHelpWarnsOnePerProject(t *testing.T) {
	long := newDesignateMonitorCmd(&globalOptions{}).Long
	for _, want := range []string{"Run only one dizzy process per project", "sweep is always on", "torn down mid-flight"} {
		if !strings.Contains(long, want) {
			t.Errorf("the help lacks %q:\n%s", want, long)
		}
	}
}

// TestDesignateMonitorStartupRefusesWithoutProject confirms a token without a
// project ends the command before it sends Designate anything.
func TestDesignateMonitorStartupRefusesWithoutProject(t *testing.T) {
	f := newFakeDesignateCloud(t)
	f.token = `"domain":{"id":"default"}`
	_, err := execDesignate(context.Background(), t, "monitor", "--scenario", writeScenario(t, sampleDesignateScenarioYAML), "--iterations", "1")
	if err == nil || err.Error() != errDesignateMonitorNoProject.Error() {
		t.Errorf("error = %v, want %v", err, errDesignateMonitorNoProject)
	}
	if n, got := f.logins(), f.log(); n != 1 || len(got) != 0 {
		t.Errorf("logged in %d times and sent %q, want one login and nothing", n, got)
	}
}

// TestDesignateMonitorStartupPrecheckAborts confirms a plan over the limits, and
// a quota that cannot be read, end the command before the first iteration.
func TestDesignateMonitorStartupPrecheckAborts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeDesignateCloud)
		want  string
	}{
		{"over the limit", func(f *fakeDesignateCloud) { f.zoneQuota = 1 }, "zones need 2, quota 1"},
		{"unreadable", func(f *fakeDesignateCloud) {
			f.fault = func(*http.Request) (int, string) { return http.StatusServiceUnavailable, `{}` }
		}, "reading Designate quotas for pre-check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeDesignateCloud(t)
			tc.setup(f)
			_, err := execDesignate(context.Background(), t, "monitor", "--scenario", writeScenario(t, sampleDesignateScenarioYAML), "--iterations", "1")
			wantError(t, err, tc.want)
			if got, want := f.log(), []string{"GET /quotas/pid"}; f.logins() != 1 || !slices.Equal(got, want) {
				t.Errorf("logged in %d times and sent %q, want one login and %q", f.logins(), got, want)
			}
		})
	}
}

// TestDesignateMonitorIterations confirms each iteration sweeps, applies and
// cleans up with a token of its own, and that the sweep takes what another run
// left but no zone without dizzy's stamp.
func TestDesignateMonitorIterations(t *testing.T) {
	f := newFakeDesignateCloud(t)
	orphan := f.addRunZone("0badcafe", "dizzy.example.org.")
	f.addZone("dizzy-notes.example.com.", "somebody else's")
	t.Chdir(t.TempDir())
	if _, err := execDesignate(context.Background(), t, "monitor", "--scenario", writeScenario(t, sampleDesignateScenarioYAML), "--iterations", "2", "--keep-run-records", "--concurrency", "1"); err != nil {
		t.Fatalf("designate monitor: %v", err)
	}
	if n := f.logins(); n != 3 {
		t.Errorf("%d logins, want one at startup and one per iteration", n)
	}
	f.wantLive(1, 0)

	paths, _ := filepath.Glob("run-*.json")
	if len(paths) != 2 {
		t.Fatalf("run records = %v, want one per iteration", paths)
	}
	for _, path := range paths {
		rec, err := run.Load(path)
		if err != nil {
			t.Fatalf("loading %s: %v", path, err)
		}
		if rec.Service != "designate" || rec.Error != "" || len(rec.Created) != sampleDesignateZones+sampleDesignateRecordsets {
			t.Errorf("record %s: service %q, error %q, %d created", path, rec.Service, rec.Error, len(rec.Created))
		}
	}

	// The writes in order, without those to recordsets: the sweep of the orphan,
	// then two zones created and deleted per iteration.
	var got []string
	for _, line := range f.writes() {
		switch method, path, _ := strings.Cut(line, " "); {
		case strings.Contains(path, "/recordsets"):
		case line == "DELETE /zones/"+orphan:
			got = append(got, "sweep")
		default:
			got = append(got, method)
		}
	}
	want := []string{"sweep", "POST", "POST", "DELETE", "DELETE", "POST", "POST", "DELETE", "DELETE"}
	if !slices.Equal(got, want) {
		t.Errorf("zone writes = %q, want %q", got, want)
	}
}

// TestDesignateMonitorRecoversFullQuota confirms a monitor starts, and reclaims
// what a killed run left, although that fills the zone quota.
func TestDesignateMonitorRecoversFullQuota(t *testing.T) {
	f := newFakeDesignateCloud(t)
	f.zoneQuota = 2
	f.addRunZone("0badcafe", "dizzy.test.")
	f.addRunZone("deadbeef", "dizzy.test.")
	t.Chdir(t.TempDir())
	if _, err := execDesignate(context.Background(), t, "monitor", "--scenario", writeScenario(t, sampleDesignateScenarioYAML), "--iterations", "1", "--keep-run-records"); err != nil {
		t.Fatalf("designate monitor: %v", err)
	}
	if _, rec := onlyRecord(t); rec.Error != "" || len(rec.Created) != sampleDesignateZones+sampleDesignateRecordsets {
		t.Errorf("record: error %q, %d created; want a complete iteration", rec.Error, len(rec.Created))
	}
	f.wantLive(0, 0)
}

// designateTestDeps builds the three phases of an iteration of run a1b2c3d4 on
// the tenant-ci cloud.
func designateTestDeps(t *testing.T) iterationDeps {
	t.Helper()
	gc, err := config.NewDNSClient(context.Background(), "tenant-ci")
	if err != nil {
		t.Fatalf("creating a dns client: %v", err)
	}
	client := designate.New(gc, "a1b2c3d4", metrics.NewCollector(), designate.Options{})
	return designateIterationDeps(gc, client, sampleDesignatePlan(t, "0"), "a1b2c3d4", 2, time.Second)
}

// TestDesignateIterationPrecheckAbortsBeforeCreate confirms an iteration counts
// the zones the sweep leaves alone, and fails before its first create when the
// plan does not fit next to them.
func TestDesignateIterationPrecheckAbortsBeforeCreate(t *testing.T) {
	f := newFakeDesignateCloud(t)
	f.zoneQuota = 2
	f.addZone("example.com.", "")
	res := runIteration(context.Background(), designateTestDeps(t))
	wantError(t, res.err, "apply: ", "zones need 2, available 1 (limit 2, used 1)")
	if got := f.writes(); res.ok || len(got) != 0 {
		t.Errorf("ok %t with writes %q, want a failed iteration without any", res.ok, got)
	}
}

// TestDesignateIterationSweepFailureSkipsApply confirms an iteration whose sweep
// fails creates nothing.
func TestDesignateIterationSweepFailureSkipsApply(t *testing.T) {
	f := newFakeDesignateCloud(t)
	f.addRunZone("0badcafe", "dizzy.test.")
	f.fault = func(r *http.Request) (int, string) {
		if r.Method == http.MethodDelete {
			return http.StatusForbidden, `{}`
		}
		return 0, ""
	}
	res := runIteration(context.Background(), designateTestDeps(t))
	wantError(t, res.err, "pre-flight cleanup: ", "403")
	if got := f.log("POST "); res.ok || len(got) != 0 {
		t.Errorf("ok %t with creates %q, want a failed iteration without any", res.ok, got)
	}
}

// TestDesignateIterationLogsFailedCleanup confirms a cleanup that fails after a
// failed apply is logged with its run id: the iteration keeps the error of the
// apply alone, and no later sweep follows the last iteration.
func TestDesignateIterationLogsFailedCleanup(t *testing.T) {
	f := newFakeDesignateCloud(t)
	f.fault = func(r *http.Request) (int, string) {
		if r.Method == http.MethodDelete || r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/recordsets") {
			return http.StatusForbidden, `{}`
		}
		return 0, ""
	}
	logs := captureLogs(t)
	res := runIteration(context.Background(), designateTestDeps(t))
	wantError(t, res.err, "apply: ", "creating recordset")
	for _, want := range []string{"cleanup failed", "deleting zone", "designate cleanup --run-id a1b2c3d4"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, logs.String())
		}
	}
	f.wantLive(2, 0)
}

// TestDesignateMonitorLookupFailureGoesOn confirms a failed lookup fails its
// iteration, which still cleans up, and that the loop goes on after the pause of
// a failed iteration.
func TestDesignateMonitorLookupFailureGoesOn(t *testing.T) {
	f := newFakeDesignateCloud(t)
	dns := dnstest.New(t, func(q dnsmessage.Message, _ string) []dnsmessage.Message {
		return []dnsmessage.Message{dnstest.Reply(q)} // the zone is served without the record
	})
	nameservers, err := designate.ParseNameservers([]string{dns.Addr()})
	if err != nil {
		t.Fatalf("ParseNameservers: %v", err)
	}
	t.Chdir(t.TempDir())
	opts := &globalOptions{osCloud: "tenant-ci", concurrency: 2, timeout: 100 * time.Millisecond}
	runOnce := designateMonitorRunOnce(opts, sampleDesignatePlan(t, "1"), designate.Options{Nameservers: nameservers}, nil, true)
	clk := &fakeClock{now: time.Unix(0, 0)}

	iterations, failures := runMonitorLoop(context.Background(), monitorConfig{iterations: 2}, clk, runOnce)
	if iterations != 2 || failures != 2 {
		t.Errorf("%d iterations with %d failures, want 2 with 2", iterations, failures)
	}
	if want := []time.Duration{5 * time.Second}; !slices.Equal(clk.sleeps, want) {
		t.Errorf("sleeps = %v, want %v", clk.sleeps, want)
	}
	paths, _ := filepath.Glob("run-*.json")
	if len(paths) != 2 {
		t.Fatalf("run records = %v, want one per iteration", paths)
	}
	for _, path := range paths {
		rec, err := run.Load(path)
		if err != nil {
			t.Fatalf("loading %s: %v", path, err)
		}
		if !strings.HasPrefix(rec.Error, "apply: ") || !strings.Contains(rec.Error, designate.ErrMismatch.Error()) {
			t.Errorf("record %s has the error %q, want the lookup's", path, rec.Error)
		}
	}
	f.wantLive(0, 0)
}

// TestDesignateMonitorStopsOnSignal confirms a signal during an iteration ends
// the loop, and that the iteration still deletes its zones.
func TestDesignateMonitorStopsOnSignal(t *testing.T) {
	f := newFakeDesignateCloud(t)
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.fault = func(r *http.Request) (int, string) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/recordsets") {
			cancel()
		}
		return 0, ""
	}
	if _, err := execDesignate(ctx, t, "monitor", "--scenario", writeScenario(t, sampleDesignateScenarioYAML)); err != nil {
		t.Fatalf("designate monitor: %v", err)
	}
	f.wantLive(0, 0)
	wantNoRecord(t)
}
