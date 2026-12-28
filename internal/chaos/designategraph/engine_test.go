package designategraph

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
	"github.com/B42Labs/dizzy/internal/designate"
	"github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/designate/scenario"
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

// smallProfile returns the plan of the small profile with every recordset marked
// for a lookup, and the churn config its chaos block sets, wired as the command
// wires it.
func smallProfile(t *testing.T) (*plan.Plan, chaos.Config) {
	t.Helper()
	data, err := scenarios.Files.ReadFile("designate/small.yaml")
	if err != nil {
		t.Fatalf("reading the small profile: %v", err)
	}
	s, err := scenario.Parse(data)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	s.Distribution.LookupRatio = 1
	p, err := s.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	c := s.Chaos
	if c == nil || c.UpdateRatio == nil {
		t.Fatal("the small profile has no chaos block with an update_ratio")
	}
	return p, chaos.Config{
		Duration:    time.Duration(c.Duration),
		MinInterval: time.Duration(c.Interval.Min),
		MaxInterval: time.Duration(c.Interval.Max),
		MaxParallel: c.Parallel.Max,
		ChurnRatio:  c.ChurnRatio,
		TargetFill:  c.TargetFill,
		ResizeRatio: *c.UpdateRatio,
		Concurrency: 8,
		Classify:    Classify,
	}
}

// run churns p against f. The caller runs it in a synctest bubble, where the
// fake's delays and the retry backoff take no real time.
func run(t *testing.T, p *plan.Plan, f *fakeDesignate, cfg chaos.Config) *chaos.Result {
	t.Helper()
	r, err := chaos.Run(t.Context(), mustBuild(t, p, f), p.Seed, cfg, &fakeClock{cur: time.Unix(0, 0)})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return r
}

// TestRunLifecycleInvariants churns a long run of the small profile and asserts
// that no recordset is written without its zone or outlives it, that every
// lookup finds the data of the last write, that the live objects stay within the
// plan's envelope, and that what the result calls live is what the cloud holds.
func TestRunLifecycleInvariants(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, cfg := smallProfile(t)
		cfg.Duration = time.Hour
		cfg.TargetFill = 0.5
		f := newFakeDesignate()
		r := run(t, p, f, cfg)
		if len(f.orphaned) != 0 {
			t.Errorf("%d recordsets lost their zone while live: %q", len(f.orphaned), f.orphaned)
		}
		if f.maxZones > len(p.Zones) || f.maxRecordsets > len(p.Recordsets) {
			t.Errorf("at most %d zones and %d recordsets were live, want no more than the plan's %d and %d", f.maxZones, f.maxRecordsets, len(p.Zones), len(p.Recordsets))
		}
		var got, want []string
		for _, res := range r.Created {
			got = append(got, res.Logical)
		}
		for _, o := range f.live {
			want = append(want, o.logical)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("Created = %q, the cloud holds %q", got, want)
		}
		if r.Cycles < 50 || r.Mutates == 0 || r.Deletes == 0 {
			t.Errorf("%d cycles, %d updates, and %d deletes; the run exercises too little", r.Cycles, r.Mutates, r.Deletes)
		}
		for _, b := range r.Buckets {
			for _, e := range b.Errors {
				t.Errorf("bucket at %s holds %d %s errors", b.Start, e.Count, e.Kind)
			}
		}
	})
}

// TestRunKeepsFailedZoneInCreated asserts a zone that never became ACTIVE stays
// in Created, so cleanup reaches it, and that no recordset is written to it.
func TestRunKeepsFailedZoneInCreated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, cfg := smallProfile(t)
		cfg.ChurnRatio, cfg.TargetFill = 1, 1 // never delete
		f, p := newFakeDesignate(), testPlan()
		p.Zones, p.Recordsets = p.Zones[:1], p.Recordsets[:2]
		f.fail["wait:zone-0001"] = []error{fmt.Errorf("%w: x", designate.ErrPropagation)}
		r := run(t, p, f, cfg)
		if len(r.Created) != 1 || r.Created[0].Logical != "zone-0001" {
			t.Errorf("Created = %+v, want zone-0001 alone", r.Created)
		}
		f.wantCalls(t, "create:zone-0001", "wait:zone-0001")
	})
}

func TestRunUpdateRatioZeroNeverUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, cfg := smallProfile(t)
		cfg.ResizeRatio = 0
		f := newFakeDesignate()
		r := run(t, p, f, cfg)
		if i := slices.IndexFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "update:") }); r.Mutates != 0 || i >= 0 {
			t.Errorf("%d updates were drawn and call %d was one, want none", r.Mutates, i)
		}
		if r.Creates == 0 || r.Deletes == 0 {
			t.Errorf("%d creates and %d deletes, want both", r.Creates, r.Deletes)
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
			for _, d := range run(t, p, newFakeDesignate(), cfg).Decisions {
				fmt.Fprintf(&b, "%s\t%s\t%s\t%s\n", d.Offset, d.Action, d.Kind, d.Key)
				perAction[d.Action]++
			}
			schedules[i] = b.String()
		}
		if schedules[0] != schedules[1] {
			t.Error("two runs with the same seed and config drew different schedules")
		}
		for _, action := range []string{"create", "delete", "mutate"} {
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
