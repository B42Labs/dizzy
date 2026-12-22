package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	placementplan "github.com/B42Labs/dizzy/internal/placement/plan"
	placementscenario "github.com/B42Labs/dizzy/internal/placement/scenario"
)

func TestPlacementMonitorFlags(t *testing.T) {
	flags := newPlacementMonitorCmd(&globalOptions{}).Flags()
	for name, want := range map[string]string{
		"interval":         "0s",
		"iterations":       "0",
		"error-wait":       "0s",
		"keep-run-records": "false",
		"reclaim-orphans":  "false",
		"privilege":        "auto",
	} {
		if f := flags.Lookup(name); f == nil || f.DefValue != want {
			t.Errorf("--%s = %+v, want default %q", name, f, want)
		}
	}
	if _, err := execRoot(t, "placement", "monitor"); err == nil {
		t.Error("placement monitor without --scenario: expected an error, got nil")
	}
}

// samplePlacementPlan is the plan of samplePlacementScenarioYAML.
func samplePlacementPlan(t *testing.T) *placementplan.Plan {
	t.Helper()
	s, err := placementscenario.Parse([]byte(samplePlacementScenarioYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	p, err := s.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	return p
}

// TestPlacementMonitorRuns confirms the pre-checks run once for all iterations,
// that each iteration cleans up after itself, and that no iteration lists
// anything before its first write without --reclaim-orphans.
func TestPlacementMonitorRuns(t *testing.T) {
	f := newFakePlacementCloud(t)
	f.seedRun("0badcafe")
	t.Chdir(t.TempDir())
	if _, err := execPlacement(context.Background(), t, "monitor", "--scenario", writeScenario(t, samplePlacementScenarioYAML), "--iterations", "2", "--keep-run-records"); err != nil {
		t.Fatalf("placement monitor: %v", err)
	}
	if n := len(f.log("GET /resource_providers?name=dizzy-precheck")); n != 1 {
		t.Errorf("%d privilege probes, want one for both iterations", n)
	}
	if paths, _ := filepath.Glob("run-*.json"); len(paths) != 2 {
		t.Errorf("run records = %v, want one per iteration", paths)
	}
	if n := f.live(); n != seededObjects {
		t.Errorf("the cloud holds %d objects, want the foreign run's %d", n, seededObjects)
	}
	all := f.log()
	first := slices.IndexFunc(all, func(line string) bool { return !strings.HasPrefix(line, "GET ") })
	if before := strings.Join(all[:first], "\n"); strings.Contains(before, "GET /resource_providers\n") {
		t.Errorf("a sweep listed the providers before the first write:\n%s", before)
	}
}

// TestPlacementMonitorReclaimOrphans confirms the opt-in sweep deletes another
// run's leftovers before the iteration applies.
func TestPlacementMonitorReclaimOrphans(t *testing.T) {
	f := newFakePlacementCloud(t)
	f.seedRun("0badcafe")
	t.Chdir(t.TempDir())
	if _, err := execPlacement(context.Background(), t, "monitor", "--scenario", writeScenario(t, samplePlacementScenarioYAML), "--iterations", "1", "--reclaim-orphans"); err != nil {
		t.Fatalf("placement monitor --reclaim-orphans: %v", err)
	}
	if n := f.live(); n != 0 {
		t.Errorf("the cloud still holds %d objects", n)
	}
	writes := f.writes()
	if len(writes) < seededObjects {
		t.Fatalf("writes = %q", writes)
	}
	for i, line := range writes[:seededObjects+1] {
		if sweep := i < seededObjects; sweep != strings.HasPrefix(line, "DELETE ") {
			t.Errorf("write %d is %s, want %d deletes of the sweep before the apply", i, line, seededObjects)
		}
	}
}

// TestPlacementMonitorSweepFailure confirms a sweep that cannot list the
// providers fails the iteration before it writes anything.
func TestPlacementMonitorSweepFailure(t *testing.T) {
	f := newFakePlacementCloud(t)
	f.seedRun("0badcafe")
	client := placementTestClient(t, "a1b2c3d4")
	f.setFault(deny("GET", "/resource_providers"))
	pending := &placementPendingCleanups{}
	res := runIteration(context.Background(), placementIterationDeps(client, samplePlacementPlan(t), "a1b2c3d4", true, pending, 2, time.Second))
	wantError(t, res.err, "pre-flight cleanup: ", "listing providers")
	if res.ok || len(f.writes()) != 0 {
		t.Errorf("ok %t with writes %q, want a failed iteration without any", res.ok, f.writes())
	}
}

// TestPlacementMonitorRetriesFailedCleanup drives two iterations: the first
// cannot delete its traits, and the second finishes that before its own apply.
func TestPlacementMonitorRetriesFailedCleanup(t *testing.T) {
	f := newFakePlacementCloud(t)
	t.Chdir(t.TempDir())
	opts := &globalOptions{osCloud: "tenant-ci", concurrency: 2, timeout: time.Second}
	pending := &placementPendingCleanups{}
	runOnce := placementMonitorRunOnce(opts, samplePlacementPlan(t), nil, true, false, pending)

	f.setFault(deny("DELETE", "/traits/"))
	if runOnce(context.Background(), 1) {
		t.Error("the iteration whose cleanup failed reported ok")
	}
	_, rec := onlyRecord(t)
	if !slices.Equal(pending.runIDs, []string{rec.RunID}) || !strings.Contains(rec.Error, "cleanup: ") {
		t.Fatalf("pending = %v, record %s with error %q", pending.runIDs, rec.RunID, rec.Error)
	}
	f.setFault(nil)
	before := len(f.writes())
	if !runOnce(context.Background(), 2) {
		t.Error("the second iteration failed")
	}
	left := []string{"DELETE /traits/CUSTOM_DIZZY_" + strings.ToUpper(rec.RunID) + "_TR", "DELETE /resource_classes/CUSTOM_DIZZY_" + strings.ToUpper(rec.RunID) + "_RC"}
	for i, line := range f.writes()[before : before+4] {
		if !strings.HasPrefix(line, left[i/2]) {
			t.Errorf("write %d of the second iteration is %s, want the rest of run %s first", i, line, rec.RunID)
		}
	}
	if len(pending.runIDs) != 0 || f.live() != 0 {
		t.Errorf("pending = %v with %d objects left, want neither", pending.runIDs, f.live())
	}
}

// TestPlacementMonitorLogsPendingAtShutdown confirms the command names the run
// its last iteration could not clean up, which no later iteration will.
func TestPlacementMonitorLogsPendingAtShutdown(t *testing.T) {
	f := newFakePlacementCloud(t)
	f.fault = deny("DELETE", "/traits/")
	logs := captureCommandLogs(t)
	t.Chdir(t.TempDir())
	if _, err := execPlacement(context.Background(), t, "monitor", "--scenario", writeScenario(t, samplePlacementScenarioYAML), "--iterations", "1", "--keep-run-records"); err != nil {
		t.Fatalf("placement monitor: %v", err)
	}
	_, rec := onlyRecord(t)
	if got, want := logs(), `reclaim="dizzy placement cleanup --run-id `+rec.RunID; !strings.Contains(got, want) {
		t.Errorf("log lacks %s:\n%s", want, got)
	}
}

// TestPlacementMonitorRetriesTimedOutApply confirms an iteration whose create
// timed out is cleaned up once more, since the create lands after the cleanup.
func TestPlacementMonitorRetriesTimedOutApply(t *testing.T) {
	f := newFakePlacementCloud(t)
	client := placementTestClient(t, "a1b2c3d4")
	f.fault = func(r *http.Request) int {
		if r.Method == http.MethodPost {
			_, _ = io.Copy(io.Discard, r.Body) // the server sees a hang-up only after the body
			<-r.Context().Done()
		}
		return 0
	}
	pending := &placementPendingCleanups{}
	res := runIteration(context.Background(), placementIterationDeps(client, samplePlacementPlan(t), "a1b2c3d4", false, pending, 1, 50*time.Millisecond))
	if !errors.Is(res.err, context.DeadlineExceeded) || !slices.Equal(pending.runIDs, []string{"a1b2c3d4"}) {
		t.Errorf("iteration = %v with pending %v, want a timeout and the run pending", res.err, pending.runIDs)
	}
}

// TestPlacementMonitorStopsOnSignal confirms a signal during an iteration ends
// the loop, and that the iteration still cleans up, the claims under way when the
// signal landed included.
func TestPlacementMonitorStopsOnSignal(t *testing.T) {
	f := newFakePlacementCloud(t)
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.fault = func(r *http.Request) int {
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/allocations/") {
			cancel()
		}
		return 0
	}
	if _, err := execPlacement(ctx, t, "monitor", "--scenario", writeScenario(t, samplePlacementScenarioYAML)); err != nil {
		t.Fatalf("placement monitor: %v", err)
	}
	if n := f.live(); n != 0 {
		t.Errorf("the cloud still holds %d objects", n)
	}
}

// TestPlacementMonitorSignalDuringReclaim confirms a signal that lands while an
// earlier run is cleaned up ends the iteration before it creates anything.
func TestPlacementMonitorSignalDuringReclaim(t *testing.T) {
	f := newFakePlacementCloud(t)
	f.seedRun("0badcafe")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.fault = func(r *http.Request) int {
		if r.Method == http.MethodDelete {
			cancel()
		}
		return 0
	}
	opts := &globalOptions{osCloud: "tenant-ci", concurrency: 1, timeout: time.Second}
	pending := &placementPendingCleanups{runIDs: []string{"0badcafe", "a1b2c3d4"}}
	if placementMonitorRunOnce(opts, samplePlacementPlan(t), nil, false, false, pending)(ctx, 1) {
		t.Error("the interrupted iteration reported ok")
	}
	if want := []string{"0badcafe", "a1b2c3d4"}; !slices.Equal(pending.runIDs, want) {
		t.Errorf("pending = %v, want %v", pending.runIDs, want)
	}
	if got := f.log("PUT ", "POST "); len(got) != 0 {
		t.Errorf("the iteration sent %q after the signal", got)
	}
}

// TestPlacementPendingCleanupsCap confirms the 21st failure drops the oldest
// with the command that reclaims it, and that the shutdown names the rest.
func TestPlacementPendingCleanupsCap(t *testing.T) {
	logs := captureLogs(t)
	pending := &placementPendingCleanups{}
	for i := range maxPendingPlacementCleanups + 1 {
		pending.add(fmt.Sprintf("%08x", i))
	}
	if len(pending.runIDs) != maxPendingPlacementCleanups || pending.runIDs[0] != "00000001" {
		t.Errorf("pending = %v, want the newest %d", pending.runIDs, maxPendingPlacementCleanups)
	}
	if got := logs.String(); strings.Count(got, "level=ERROR") != 1 || !strings.Contains(got, `reclaim="dizzy placement cleanup --run-id 00000000"`) {
		t.Errorf("log = %s, want one error that names the dropped run", got)
	}
	pending.logRemaining()
	if got := logs.String(); strings.Count(got, "level=ERROR") != 1+maxPendingPlacementCleanups || !strings.Contains(got, `reclaim="dizzy placement cleanup --run-id 00000014"`) {
		t.Errorf("log = %s, want every pending run named", got)
	}
}

// TestPlacementExport scrapes each command that records while it runs: its
// operations are exported with their kind and under service=placement.
func TestPlacementExport(t *testing.T) {
	for name, build := range map[string]func(*globalOptions) *cobra.Command{
		"apply": newPlacementApplyCmd, "chaos": newPlacementChaosCmd, "monitor": newPlacementMonitorCmd,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakePlacementCloud(t)
			t.Chdir(t.TempDir())
			opts := &globalOptions{osCloud: "tenant-ci", concurrency: 1, timeout: time.Second, listenAddress: "127.0.0.1:0", healthStallTimeout: time.Minute}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var claims int
			var scraped string
			f.fault = func(r *http.Request) int {
				if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/allocations/") {
					return 0
				}
				if claims++; claims != 2 {
					return 0
				}
				defer cancel()
				resp, err := http.Get("http://" + opts.server.Addr() + "/metrics")
				if err != nil {
					t.Errorf("scraping: %v", err)
					return 0
				}
				defer func() { _ = resp.Body.Close() }()
				body, _ := io.ReadAll(resp.Body)
				scraped = string(body)
				return 0
			}
			cmd := build(opts)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			args := []string{"--scenario", writeScenario(t, samplePlacementScenarioYAML)}
			if name == "chaos" {
				args = append(args, "--duration", "1m", "--min-interval", "1ms", "--max-interval", "5ms")
			}
			cmd.SetArgs(args)
			_ = cmd.ExecuteContext(ctx) // the interrupted apply fails, the others end well

			var found bool
			for line := range strings.Lines(scraped) {
				found = found || (strings.HasPrefix(line, "dizzy_operation_duration_seconds_count{") &&
					strings.Contains(line, `kind="allocation"`) && strings.Contains(line, `operation="claim"`) && strings.Contains(line, `service="placement"`))
			}
			if !found {
				t.Errorf("no claim series with service=placement in %d bytes of metrics", len(scraped))
			}
		})
	}
}
