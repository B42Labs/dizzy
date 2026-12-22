package main

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/B42Labs/dizzy/internal/placement"
	placementscenario "github.com/B42Labs/dizzy/internal/placement/scenario"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/run"
)

func TestPlacementChaosFlagErrors(t *testing.T) {
	t.Setenv("OS_CLOUD", "")
	t.Setenv("OS_CLIENT_CONFIG_FILE", "/nonexistent/clouds.yaml")
	path := writeScenario(t, samplePlacementScenarioYAML)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no scenario", nil, `required flag(s) "scenario" not set`},
		{"no duration", []string{"--scenario", path}, "duration"},
		{"query ratio", []string{"--scenario", path, "--duration", "1m", "--query-ratio", "2"}, "chaos query-ratio must be between 0 and 1, got 2"},
		{"lifecycle ratio", []string{"--scenario", path, "--duration", "1m", "--lifecycle-ratio", "2"}, "resize-ratio"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := execRoot(t, append([]string{"placement", "chaos"}, tc.args...)...)
			wantError(t, err, tc.want)
		})
	}
}

// TestPlacementChaosShippedProfiles confirms each profile's chaos block is
// enough to start a churn, and that --duration 0 overrides its duration: both
// get as far as looking for the cloud.
func TestPlacementChaosShippedProfiles(t *testing.T) {
	t.Setenv("OS_CLOUD", "")
	t.Setenv("OS_CLIENT_CONFIG_FILE", "/nonexistent/clouds.yaml")
	for _, name := range []string{"small", "medium", "large"} {
		path := shippedPlacementProfile(t, name)
		for _, args := range [][]string{nil, {"--duration", "0"}} {
			_, err := execRoot(t, append([]string{"placement", "chaos", "--scenario", path}, args...)...)
			wantError(t, err, "creating placement client")
		}
	}
}

// TestPlacementChaosMergeRatios proves the two pointer-valued ratios merge
// correctly: an explicit 0 in the chaos block switches the draw off, an omitted
// key falls back to the default, and the flag overrides either.
func TestPlacementChaosMergeRatios(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		block                     string
		flags                     map[string]string
		wantQuery, wantLifecycles float64
	}{
		{"omitted", "", nil, 0.5, 0.3},
		{"explicit zero", "  query_ratio: 0\n  lifecycle_ratio: 0\n", nil, 0, 0},
		{"block", "  query_ratio: 0.2\n  lifecycle_ratio: 0.9\n", nil, 0.2, 0.9},
		{"flag over block", "  query_ratio: 0\n  lifecycle_ratio: 0\n", map[string]string{"query-ratio": "0.7", "lifecycle-ratio": "0.8"}, 0.7, 0.8},
		{"zero flag over default", "", map[string]string{"query-ratio": "0", "lifecycle-ratio": "0"}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := placementscenario.Parse([]byte(samplePlacementScenarioYAML + "chaos:\n  duration: 1m\n" + tc.block))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			opts := &globalOptions{concurrency: 8}
			cmd := newPlacementChaosCmd(opts)
			for name, value := range tc.flags {
				if err := cmd.Flags().Set(name, value); err != nil {
					t.Fatalf("setting --%s %s: %v", name, value, err)
				}
			}
			query, _ := cmd.Flags().GetFloat64("query-ratio")
			lifecycle, _ := cmd.Flags().GetFloat64("lifecycle-ratio")
			cfg := mergePlacementChaosConfig(cmd, opts, s, chaosFlags{}, query, lifecycle)
			if cfg.QueryRatio != tc.wantQuery || cfg.ResizeRatio != tc.wantLifecycles {
				t.Errorf("merged ratios = %v and %v, want %v and %v", cfg.QueryRatio, cfg.ResizeRatio, tc.wantQuery, tc.wantLifecycles)
			}
		})
	}
}

func TestPlacementChaosMergeDurationAndBucketWidth(t *testing.T) {
	for _, tc := range chaosModeCases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := placementscenario.Parse([]byte(samplePlacementScenarioYAML + tc.block))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			opts := &globalOptions{concurrency: 8}
			cmd := newPlacementChaosCmd(opts)
			cfg := mergePlacementChaosConfig(cmd, opts, s, setChaosFlags(t, cmd, tc.flags), 0, 0)
			checkChaosMode(t, cfg, tc.wantUnbounded, tc.wantDuration, tc.wantWidth)
		})
	}
}

// chaosArgs are the arguments of a churn that acts every few milliseconds.
func chaosArgs(t *testing.T, more ...string) []string {
	t.Helper()
	return append([]string{"chaos", "--scenario", writeScenario(t, samplePlacementScenarioYAML), "--min-interval", "1ms", "--max-interval", "5ms"}, more...)
}

// TestPlacementChaosRun churns until the duration is over or a signal ends it,
// with and without teardown. The record starts with the scaffold in every case.
func TestPlacementChaosRun(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		interrupt bool
		want      string
	}{
		{"complete", []string{"--duration", "300ms"}, false, "leak check: no run-named resources remain"},
		{"interrupted", []string{"--duration", "0"}, true, "leak check: no run-named resources remain"},
		{"complete, kept", []string{"--duration", "300ms", "--no-cleanup"}, false, "churn complete; resources left in place"},
		{"interrupted, kept", []string{"--duration", "1m", "--no-cleanup"}, true, "churn interrupted; resources left in place"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakePlacementCloud(t)
			t.Chdir(t.TempDir())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.interrupt {
				var claims int
				f.fault = func(r *http.Request) int {
					if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/allocations/") {
						if claims++; claims == 3 {
							cancel()
						}
					}
					return 0
				}
			}

			out, err := execPlacement(ctx, t, chaosArgs(t, tc.args...)...)
			if err != nil {
				t.Fatalf("placement chaos: %v", err)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, out)
			}
			_, rec := onlyRecord(t)
			var kinds []resource.Kind
			for _, r := range rec.Created[:min(4, len(rec.Created))] {
				kinds = append(kinds, r.Kind)
			}
			if want := []resource.Kind{placement.KindResourceClass, placement.KindResourceClass, placement.KindTrait, placement.KindTrait}; !slices.Equal(kinds, want) {
				t.Errorf("the record starts with %v, want the scaffold %v", kinds, want)
			}
			if rec.Incomplete || rec.Chaos == nil || rec.Chaos.Creates == 0 {
				t.Errorf("record: incomplete %t, chaos %+v; want a finished churn with creates", rec.Incomplete, rec.Chaos)
			}
			if n := rec.Metrics.Overall.Failed; n != 0 {
				t.Errorf("%d operations failed, want none", n)
			}
			if len(f.log("GET /allocation_candidates")) == 0 {
				t.Error("the churn sent no candidate query")
			}
			if kept := slices.Contains(tc.args, "--no-cleanup"); kept != (f.live() > 0) {
				t.Errorf("the cloud holds %d objects, --no-cleanup %t", f.live(), kept)
			}
		})
	}
}

// TestPlacementChaosCheckpoint confirms the record of a running churn is written
// before its end and starts with the scaffold.
func TestPlacementChaosCheckpoint(t *testing.T) {
	interval := chaosCheckpointInterval
	chaosCheckpointInterval = 5 * time.Millisecond
	t.Cleanup(func() { chaosCheckpointInterval = interval })
	f := newFakePlacementCloud(t)
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var checkpoint *run.Record
	f.fault = func(*http.Request) int {
		if paths, _ := filepath.Glob("run-*.json"); checkpoint == nil && len(paths) == 1 {
			checkpoint, _ = run.Load(paths[0])
			cancel()
		}
		return 0
	}
	if _, err := execPlacement(ctx, t, chaosArgs(t, "--duration", "10s")...); err != nil {
		t.Fatalf("placement chaos: %v", err)
	}
	if checkpoint == nil || !checkpoint.Incomplete || len(checkpoint.Created) < 4 {
		t.Fatalf("checkpoint = %+v, want an incomplete record with the scaffold", checkpoint)
	}
	for i, want := range []resource.Kind{placement.KindResourceClass, placement.KindResourceClass, placement.KindTrait, placement.KindTrait} {
		if got := checkpoint.Created[i].Kind; got != want {
			t.Errorf("created[%d] of the checkpoint is a %s, want a %s", i, got, want)
		}
	}
}

// TestPlacementChaosBrokenOutput confirms a stdout that cannot be written costs
// neither the run record nor the teardown, and is still reported.
func TestPlacementChaosBrokenOutput(t *testing.T) {
	f := newFakePlacementCloud(t)
	t.Chdir(t.TempDir())
	root := newRootCmd()
	root.SetOut(brokenOutput{})
	root.SetErr(io.Discard)
	root.SetArgs(append([]string{"placement", "--os-cloud", "tenant-ci"}, chaosArgs(t, "--duration", "50ms")...))
	wantError(t, root.ExecuteContext(context.Background()), "broken pipe")
	onlyRecord(t)
	if n := f.live(); n != 0 {
		t.Errorf("the cloud still holds %d objects", n)
	}
}

// TestPlacementChaosScaffoldInterrupted confirms a signal while the classes and
// traits are created still deletes them, although no churn ran and no record
// names them.
func TestPlacementChaosScaffoldInterrupted(t *testing.T) {
	f := newFakePlacementCloud(t)
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.fault = func(r *http.Request) int {
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/traits/") {
			cancel()
		}
		return 0
	}
	_, err := execPlacement(ctx, t, chaosArgs(t, "--duration", "1m")...)
	wantError(t, err, "creating the classes and traits", "context canceled")
	if n := f.live(); n != 0 {
		t.Errorf("the cloud still holds %d objects", n)
	}
	wantNoRecord(t)
}

// TestPlacementChaosScaffoldFailure confirms a churn whose classes and traits
// cannot all be created never starts, and leaves nothing behind.
func TestPlacementChaosScaffoldFailure(t *testing.T) {
	f := newFakePlacementCloud(t)
	f.fault = deny("PUT", "/traits/")
	t.Chdir(t.TempDir())
	_, err := execPlacement(context.Background(), t, chaosArgs(t, "--duration", "1m")...)
	wantError(t, err, "creating the classes and traits", "placement: forbidden")
	if got := f.log("DELETE /resource_classes/"); len(got) != 2 || f.live() != 0 {
		t.Errorf("deletes = %q with %d objects left, want both classes gone", got, f.live())
	}
	if got := f.log("POST "); len(got) != 0 {
		t.Errorf("creates = %q, want no churn", got)
	}
	wantNoRecord(t)

	f.setFault(func(r *http.Request) int {
		return max(deny("PUT", "/traits/")(r), deny("DELETE", "/resource_classes/")(r))
	})
	_, err = execPlacement(context.Background(), t, chaosArgs(t, "--duration", "1m")...)
	wantError(t, err, "creating the classes and traits", "teardown incomplete", "reclaim the rest with: placement cleanup --run-id ")
}

// TestPlacementChaosTeardown covers a teardown whose deletes answer 204 without
// an effect, which only the leak check sees, one that fails, and a leak check
// that fails.
func TestPlacementChaosTeardown(t *testing.T) {
	f := newFakePlacementCloud(t)
	t.Chdir(t.TempDir())
	f.setFault(func(r *http.Request) int {
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/traits/") {
			return http.StatusNoContent
		}
		return 0
	})
	out, err := execPlacement(context.Background(), t, chaosArgs(t, "--duration", "50ms")...)
	if want := "leak check: 2 run-named resource(s) still present after teardown"; err != nil || !strings.Contains(out, want) {
		t.Errorf("placement chaos (%v) lacks %q:\n%s", err, want, out)
	}

	f.setFault(deny("DELETE", "/traits/"))
	_, err = execPlacement(context.Background(), t, chaosArgs(t, "--duration", "50ms")...)
	wantError(t, err, "tearing down run ", "deleting trait ")

	var lists int
	f.setFault(func(r *http.Request) int {
		if r.Method == http.MethodGet && r.URL.Path == "/resource_classes" {
			if lists++; lists == 2 {
				return http.StatusForbidden
			}
		}
		return 0
	})
	_, err = execPlacement(context.Background(), t, chaosArgs(t, "--duration", "50ms")...)
	wantError(t, err, "leak check listing resource classes")
}
