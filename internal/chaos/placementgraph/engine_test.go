package placementgraph

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/B42Labs/dizzy/internal/chaos"
	"github.com/B42Labs/dizzy/internal/placement"
	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/placement/scenario"
	"github.com/B42Labs/dizzy/scenarios"
)

// update, when set via `go test -update`, rewrites the golden decision-schedule
// file instead of comparing against it.
var update = flag.Bool("update", false, "rewrite golden files instead of comparing")

// fakeClock is a virtual clock whose Sleep advances time instantly, so the
// offsets of a schedule do not depend on how long the operations take.
type fakeClock struct{ cur time.Time }

func (c *fakeClock) Now() time.Time { return c.cur }

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.cur = c.cur.Add(d)
	return ctx.Err()
}

// smallProfile returns the plan of the small profile and the churn config its
// chaos block sets, wired as the command wires it.
func smallProfile(t *testing.T) (*plan.Plan, chaos.Config) {
	t.Helper()
	data, err := scenarios.Files.ReadFile("placement/small.yaml")
	if err != nil {
		t.Fatalf("reading the small profile: %v", err)
	}
	s, err := scenario.Parse(data)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	p, err := s.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	c := s.Chaos
	if c == nil || c.QueryRatio == nil || c.LifecycleRatio == nil {
		t.Fatal("the small profile has no chaos block with both ratios")
	}
	return p, chaos.Config{
		Duration:    time.Duration(c.Duration),
		MinInterval: time.Duration(c.Interval.Min),
		MaxInterval: time.Duration(c.Interval.Max),
		MaxParallel: c.Parallel.Max,
		ChurnRatio:  c.ChurnRatio,
		TargetFill:  c.TargetFill,
		QueryRatio:  *c.QueryRatio,
		ResizeRatio: *c.LifecycleRatio,
		Concurrency: 8,
		Classify:    placement.ClassifyOperationError,
	}
}

// run churns p against f. The caller runs it in a synctest bubble, where the
// fake's delays and the retry backoff take no real time.
func run(t *testing.T, p *plan.Plan, f *fakePlacement, cfg chaos.Config) *chaos.Result {
	t.Helper()
	nodes, queries := mustBuild(t, p, f)
	cfg.Queries = queries
	r, err := chaos.Run(t.Context(), nodes, p.Seed, cfg, &fakeClock{cur: time.Unix(0, 0)})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return r
}

// TestRunNeverDeletesInUse churns a long run of the small profile and asserts
// that no delete ever meets the 409 Placement answers for a provider with a live
// child or allocation, and that what the result calls live is what the cloud
// holds.
func TestRunNeverDeletesInUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, cfg := smallProfile(t)
		cfg.Duration = time.Hour
		cfg.TargetFill = 0.5
		f := newFakePlacement()
		r := run(t, p, f, cfg)
		if f.inUse != 0 {
			t.Errorf("%d deletes of a provider in use, want 0", f.inUse)
		}
		var got, want []string
		for _, res := range r.Created {
			got = append(got, res.Logical)
		}
		for name := range f.providers {
			want = append(want, name)
		}
		for name := range f.consumers {
			want = append(want, name)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("Created = %q, the cloud holds %q", got, want)
		}
		if r.Cycles < 50 || f.conflicts == 0 {
			t.Errorf("%d cycles and %d generation conflicts; the run exercises too little", r.Cycles, f.conflicts)
		}
		for _, b := range r.Buckets {
			for _, e := range b.Errors {
				if e.Kind != placement.ErrKindGenerationConflict {
					t.Errorf("bucket at %s holds %d %s errors", b.Start, e.Count, e.Kind)
				}
			}
		}
	})
}

// TestRunKeepsUnstockedProviderInCreated asserts a provider that exists but
// never got its inventories stays in Created, so cleanup reaches it, and that
// nothing is claimed from it.
func TestRunKeepsUnstockedProviderInCreated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, cfg := smallProfile(t)
		cfg.ChurnRatio, cfg.TargetFill = 1, 1 // never delete
		f := newFakePlacement()
		f.fail["inventories:rp-0001"] = []error{status(403)}
		r := run(t, testPlan(), f, cfg)
		if len(r.Created) != 1 || r.Created[0].ID != "id-rp-0001" {
			t.Errorf("Created = %+v, want rp-0001 alone", r.Created)
		}
		if slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "claim:") }) {
			t.Errorf("claimed from a provider without inventory: %q", f.calls)
		}
	})
}

// TestGoldenDecisionSchedule locks the exact decision schedule the engine draws
// for the small profile under its own chaos config and a virtual clock, and
// asserts that a second run draws the same one and that it holds every action.
func TestGoldenDecisionSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, cfg := smallProfile(t)
		var schedules [2]string
		perAction := map[string]int{}
		for i := range schedules {
			var b strings.Builder
			for _, d := range run(t, p, newFakePlacement(), cfg).Decisions {
				fmt.Fprintf(&b, "%s\t%s\t%s\t%s\n", d.Offset, d.Action, d.Kind, d.Key)
				perAction[d.Action]++
			}
			schedules[i] = b.String()
		}
		if schedules[0] != schedules[1] {
			t.Error("two runs with the same seed and config drew different schedules")
		}
		for _, action := range []string{"create", "delete", "mutate", "query"} {
			if perAction[action] == 0 {
				t.Errorf("the schedule holds no %s decision", action)
			}
		}

		golden := filepath.Join("testdata", "golden", "decisions.txt")
		if *update {
			if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
				t.Fatalf("creating golden dir: %v", err)
			}
			if err := os.WriteFile(golden, []byte(schedules[0]), 0o644); err != nil {
				t.Fatalf("writing golden: %v", err)
			}
		}
		want, err := os.ReadFile(golden)
		if err != nil {
			t.Fatalf("reading golden (run with -update to create it): %v", err)
		}
		if schedules[0] != string(want) {
			t.Errorf("decision schedule differs from golden %s; rerun with -update only if the change is intended", golden)
		}
	})
}
