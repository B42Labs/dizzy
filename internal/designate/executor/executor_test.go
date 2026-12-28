package executor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gophercloud/gophercloud/v2"

	"github.com/B42Labs/dizzy/internal/designate"
	"github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// The errors the fakes return, as the client wraps them.
var (
	errTransient   = fmt.Errorf("x: %w", gophercloud.ErrUnexpectedResponseCode{Actual: 503})
	errGone        = fmt.Errorf("x: %w", gophercloud.ErrUnexpectedResponseCode{Actual: 404})
	errDuplicate   = fmt.Errorf("x: %w", gophercloud.ErrUnexpectedResponseCode{Actual: 409})
	errOverQuota   = fmt.Errorf("x: %w: %w", designate.ErrQuota, gophercloud.ErrUnexpectedResponseCode{Actual: 413})
	errPropagation = fmt.Errorf("%w: recordset x reached ERROR", designate.ErrPropagation)
	errMismatch    = fmt.Errorf("%w: recordset x", designate.ErrMismatch)
)

// res returns the resource the fakes know as logical, whose ID is "id-<logical>".
func res(kind resource.Kind, logical string) resource.Resource {
	return resource.Resource{Kind: kind, Logical: logical, Name: logical + ".dizzy.test.", ID: "id-" + logical}
}

// testPlan is a plan of 3 zones: the first with 3 recordsets, the first and the
// last of which have an update, the second with none, and the third with one
// that has an update.
func testPlan(t *testing.T) *plan.Plan {
	t.Helper()
	update := &plan.Update{TTL: 600, Records: []string{"192.0.2.9"}}
	rs := func(name, zone, label string, update *plan.Update) plan.Recordset {
		return plan.Recordset{Name: name, Zone: zone, Label: label, Type: "A", TTL: 300, Records: []string{"192.0.2.1"}, Update: update}
	}
	p := &plan.Plan{
		ZoneSuffix: "dizzy.test.",
		Zones:      []plan.Zone{{Name: "zone-0001"}, {Name: "zone-0002"}, {Name: "zone-0003"}},
		Recordsets: []plan.Recordset{
			rs("zone-0001-rs-0001", "zone-0001", "rs-0001", update),
			rs("zone-0001-rs-0002", "zone-0001", "rs-0002", nil),
			rs("zone-0001-rs-0003", "zone-0001", "rs-0003", update),
			rs("zone-0003-rs-0001", "zone-0003", "rs-0001", update),
		},
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("the test plan is invalid: %v", err)
	}
	return p
}

// fakeDesignate records every call the executor makes as "verb:logical". Like
// the real client it answers a call on a done context with the context's error.
type fakeDesignate struct {
	// onCall runs at the start of every call, outside the lock, and its error is
	// what the call returns.
	onCall func(ctx context.Context, op string) error
	fail   map[string][]error // op → the errors of its next calls

	mu      sync.Mutex
	events  []string
	writes  [][]designate.Write // of every WaitForRecordsets
	lookups []string            // the data and the ACTIVE time of every LookupRecordset
}

func (f *fakeDesignate) call(ctx context.Context, op string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	f.events = append(f.events, op)
	var err error
	if errs := f.fail[op]; len(errs) > 0 {
		err, f.fail[op] = errs[0], errs[1:]
	}
	f.mu.Unlock()
	if err == nil && f.onCall != nil {
		err = f.onCall(ctx, op)
	}
	return err
}

func (f *fakeDesignate) CreateZone(ctx context.Context, z plan.Zone, suffix string) (resource.Resource, error) {
	if suffix != "dizzy.test." {
		return resource.Resource{}, fmt.Errorf("suffix %q", suffix)
	}
	if err := f.call(ctx, "create:"+z.Name); err != nil {
		return resource.Resource{}, err
	}
	return res(designate.KindZone, z.Name), nil
}

func (f *fakeDesignate) WaitForZone(ctx context.Context, r resource.Resource) error {
	return f.call(ctx, "wait:"+r.Logical)
}

func (f *fakeDesignate) CreateRecordset(ctx context.Context, rs plan.Recordset, zoneID, suffix string) (resource.Resource, error) {
	if zoneID != "id-"+rs.Zone || suffix != "dizzy.test." {
		return resource.Resource{}, fmt.Errorf("recordset %q created in zone %q below %q", rs.Name, zoneID, suffix)
	}
	if err := f.call(ctx, "create:"+rs.Name); err != nil {
		return resource.Resource{}, err
	}
	return res(designate.KindRecordset, rs.Name), nil
}

func (f *fakeDesignate) UpdateRecordset(ctx context.Context, r resource.Resource, zoneID string, want plan.Recordset) error {
	if r != res(designate.KindRecordset, want.Name) || zoneID != "id-"+want.Zone || want.Update != nil || want.TTL != 600 {
		return fmt.Errorf("update of %+v in zone %q to %+v", r, zoneID, want)
	}
	return f.call(ctx, "update:"+r.Logical)
}

func (f *fakeDesignate) WaitForRecordsets(ctx context.Context, zoneID string, writes []designate.Write) ([]time.Time, error) {
	f.mu.Lock()
	f.writes = append(f.writes, writes)
	f.mu.Unlock()
	if err := f.call(ctx, "wait-recordsets:"+strings.TrimPrefix(zoneID, "id-")); err != nil {
		return nil, err
	}
	active := make([]time.Time, len(writes))
	for i := range active {
		active[i] = time.Unix(int64(i), 0) // tells the writes apart
	}
	return active, nil
}

func (f *fakeDesignate) LookupRecordset(ctx context.Context, r resource.Resource, zoneID string, want plan.Recordset, active time.Time) error {
	if r != res(designate.KindRecordset, want.Name) || zoneID != "id-"+want.Zone {
		return fmt.Errorf("lookup of %+v in zone %q for %+v", r, zoneID, want)
	}
	f.mu.Lock()
	f.lookups = append(f.lookups, fmt.Sprintf("%s TTL %d ACTIVE at %d", r.Logical, want.TTL, active.Unix()))
	f.mu.Unlock()
	return f.call(ctx, "lookup:"+r.Logical)
}

// everything is what a run of testPlan does, in the order of one worker.
var everything = []string{
	"create:zone-0001", "wait:zone-0001", "create:zone-0002", "wait:zone-0002", "create:zone-0003", "wait:zone-0003",
	"create:zone-0001-rs-0001", "create:zone-0001-rs-0002", "create:zone-0001-rs-0003", "wait-recordsets:zone-0001",
	"create:zone-0003-rs-0001", "wait-recordsets:zone-0003",
	"update:zone-0001-rs-0001", "update:zone-0001-rs-0003", "wait-recordsets:zone-0001",
	"update:zone-0003-rs-0001", "wait-recordsets:zone-0003",
}

// allCreated is what a run of testPlan creates.
var allCreated = []string{"zone-0001", "zone-0002", "zone-0003", "zone-0001-rs-0001", "zone-0001-rs-0002", "zone-0001-rs-0003", "zone-0003-rs-0001"}

func wantEqual(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

// logicals returns the logical names of rs.
func logicals(rs []resource.Resource) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Logical)
	}
	return out
}

func TestApplyRunsThreeStagesInOrder(t *testing.T) {
	f := &fakeDesignate{}
	got, err := Apply(t.Context(), f, testPlan(t), 1, time.Second)
	if err != nil {
		t.Fatalf("Apply() = %v, want nil", err)
	}
	wantEqual(t, "calls", f.events, everything)
	wantEqual(t, "created", logicals(got.Created), allCreated)

	// With several workers the zones interleave, but no stage starts before the one
	// before it is done, and what was created keeps its order.
	f = &fakeDesignate{}
	got, err = Apply(t.Context(), f, testPlan(t), 4, time.Second)
	if err != nil {
		t.Fatalf("Apply() with 4 workers = %v, want nil", err)
	}
	for start, end := 0, 0; end < len(everything); start = end {
		end = map[int]int{0: 6, 6: 12, 12: 17}[start]
		stage, want := slices.Clone(f.events[start:end]), slices.Clone(everything[start:end])
		slices.Sort(stage)
		slices.Sort(want)
		wantEqual(t, fmt.Sprintf("calls %d to %d", start, end), stage, want)
	}
	wantEqual(t, "created with 4 workers", logicals(got.Created), allCreated)
}

// TestApplyWaitsOncePerZone asserts one wait covers all writes to a zone in a
// stage, each with the time its own answer came.
func TestApplyWaitsOncePerZone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		f := &fakeDesignate{onCall: func(_ context.Context, op string) error {
			if strings.HasPrefix(op, "create:zone-0001-") {
				time.Sleep(time.Second)
			}
			return nil
		}}
		if _, err := Apply(t.Context(), f, testPlan(t), 1, time.Minute); err != nil {
			t.Fatalf("Apply() = %v, want nil", err)
		}
		var got []string
		for _, writes := range f.writes {
			var zone []string
			for _, w := range writes {
				zone = append(zone, fmt.Sprintf("%s@%v", w.Recordset.Logical, w.Answered.Sub(start)))
			}
			got = append(got, strings.Join(zone, " "))
		}
		wantEqual(t, "writes of the waits", got, []string{
			"zone-0001-rs-0001@1s zone-0001-rs-0002@2s zone-0001-rs-0003@3s", "zone-0003-rs-0001@3s",
			"zone-0001-rs-0001@3s zone-0001-rs-0003@3s", "zone-0003-rs-0001@3s",
		})
	})
}

// TestApplyLooksUpMarkedRecordsets asserts the marked recordsets alone are looked
// up, after the wait of each stage, with the data that stage wrote and their own
// ACTIVE time.
func TestApplyLooksUpMarkedRecordsets(t *testing.T) {
	f, p := &fakeDesignate{}, testPlan(t)
	for i := range p.Recordsets {
		p.Recordsets[i].Lookup = true
	}
	if _, err := Apply(t.Context(), f, p, 1, time.Second); err != nil {
		t.Fatalf("Apply() = %v, want nil", err)
	}
	wantEqual(t, "lookups", f.lookups, []string{
		"zone-0001-rs-0001 TTL 300 ACTIVE at 0", "zone-0001-rs-0002 TTL 300 ACTIVE at 1", "zone-0001-rs-0003 TTL 300 ACTIVE at 2",
		"zone-0003-rs-0001 TTL 300 ACTIVE at 0",
		"zone-0001-rs-0001 TTL 600 ACTIVE at 0", "zone-0001-rs-0003 TTL 600 ACTIVE at 1",
		"zone-0003-rs-0001 TTL 600 ACTIVE at 0",
	})
	wantEqual(t, "calls of the second stage", f.events[6:16], []string{
		"create:zone-0001-rs-0001", "create:zone-0001-rs-0002", "create:zone-0001-rs-0003", "wait-recordsets:zone-0001",
		"lookup:zone-0001-rs-0001", "lookup:zone-0001-rs-0002", "lookup:zone-0001-rs-0003",
		"create:zone-0003-rs-0001", "wait-recordsets:zone-0003", "lookup:zone-0003-rs-0001",
	})

	f = &fakeDesignate{}
	p.Recordsets[0].Lookup, p.Recordsets[2].Lookup, p.Recordsets[3].Lookup = false, false, false
	if _, err := Apply(t.Context(), f, p, 1, time.Second); err != nil {
		t.Fatalf("Apply() = %v, want nil", err)
	}
	wantEqual(t, "lookups with one marked", f.lookups, []string{"zone-0001-rs-0002 TTL 300 ACTIVE at 1"})
}

// TestApplyLooksUpConcurrently asserts the lookups of one zone do not wait for
// each other, beyond the limit of concurrency.
func TestApplyLooksUpConcurrently(t *testing.T) {
	for concurrency, want := range map[int]time.Duration{1: 3 * time.Second, 2: 2 * time.Second, 3: time.Second} {
		synctest.Test(t, func(t *testing.T) {
			f, p := &fakeDesignate{}, testPlan(t)
			p.Recordsets = p.Recordsets[:3]
			for i := range p.Recordsets {
				p.Recordsets[i].Lookup, p.Recordsets[i].Update = true, nil
			}
			f.onCall = func(_ context.Context, op string) error {
				if strings.HasPrefix(op, "lookup:") {
					time.Sleep(time.Second)
				}
				return nil
			}
			start := time.Now()
			if _, err := Apply(t.Context(), f, p, concurrency, time.Minute); err != nil || time.Since(start) != want {
				t.Errorf("Apply() with %d workers = %v after %v, want nil after %v", concurrency, err, time.Since(start), want)
			}
		})
	}
}

// TestApplyLookupFailureFailsTheRun asserts a failed lookup ends the run after
// one attempt with everything created so far, and that a transient failure of the
// API calls behind it is retried.
func TestApplyLookupFailureFailsTheRun(t *testing.T) {
	mark := func(p *plan.Plan) *plan.Plan {
		p.Recordsets[1].Lookup = true
		return p
	}
	f := &fakeDesignate{fail: map[string][]error{"lookup:zone-0001-rs-0002": {errMismatch}}}
	got, err := Apply(t.Context(), f, mark(testPlan(t)), 1, time.Second)
	if !errors.Is(err, designate.ErrMismatch) || strings.Contains(err.Error(), "--timeout") {
		t.Errorf("Apply() = %v, want ErrMismatch without the hint to raise --timeout", err)
	}
	wantEqual(t, "calls", f.events, append(slices.Clone(everything[:10]), "lookup:zone-0001-rs-0002"))
	wantEqual(t, "created", logicals(got.Created), allCreated[:6])

	synctest.Test(t, func(t *testing.T) {
		f := &fakeDesignate{fail: map[string][]error{"lookup:zone-0001-rs-0002": {errTransient}}}
		if _, err := Apply(t.Context(), f, mark(testPlan(t)), 1, time.Second); err != nil || len(f.lookups) != 2 {
			t.Errorf("Apply() = %v after %d lookups, want nil after 2", err, len(f.lookups))
		}
	})
}

// TestApplyRunsZonesConcurrently asserts up to concurrency zones are worked on
// at once, in every stage.
func TestApplyRunsZonesConcurrently(t *testing.T) {
	for concurrency, want := range map[int]time.Duration{1: 7 * time.Second, 2: 4 * time.Second, 4: 3 * time.Second} {
		synctest.Test(t, func(t *testing.T) {
			f := &fakeDesignate{onCall: func(_ context.Context, op string) error {
				if strings.HasPrefix(op, "wait") {
					time.Sleep(time.Second)
				}
				return nil
			}}
			start := time.Now()
			if _, err := Apply(t.Context(), f, testPlan(t), concurrency, time.Minute); err != nil {
				t.Fatalf("Apply() = %v, want nil", err)
			}
			if took := time.Since(start); took != want {
				t.Errorf("Apply() with %d workers took %v, want %v", concurrency, took, want)
			}
		})
	}
}

// TestApplyDeadlineAsksToRaiseTimeout asserts a wait that runs out of time in
// any stage names its zone and --timeout, and that a deadline of the whole run
// does not.
func TestApplyDeadlineAsksToRaiseTimeout(t *testing.T) {
	const hint = "raise --timeout; Designate reports an unreachable nameserver only after 2.5 to 4.5 minutes, so use --timeout 5m to see its own ERROR"
	hang := func(op string, after int) func(context.Context, string) error {
		return func(ctx context.Context, got string) error {
			if got != op {
				return nil
			}
			if after--; after >= 0 {
				return nil
			}
			<-ctx.Done()
			return fmt.Errorf("waiting for it to be ACTIVE, last seen: PENDING: %w", ctx.Err())
		}
	}
	for _, tc := range []struct {
		op      string
		after   int // waits of op that succeed first
		created int
	}{
		{"wait:zone-0001", 0, 1},
		{"wait-recordsets:zone-0001", 0, 6},
		{"wait-recordsets:zone-0001", 1, 7},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := &fakeDesignate{onCall: hang(tc.op, tc.after)}
			start := time.Now()
			got, err := Apply(t.Context(), f, testPlan(t), 1, time.Minute)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), `zone "zone-0001": waiting for`) || !strings.HasSuffix(err.Error(), hint) {
				t.Errorf("Apply() with a hanging %s = %v, want a deadline that names the zone and ends with %q", tc.op, err, hint)
			}
			if took := time.Since(start); took != time.Minute || len(got.Created) != tc.created {
				t.Errorf("Apply() returned %d resources after %v, want %d after the timeout", len(got.Created), took, tc.created)
			}
		})
	}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := Apply(ctx, &fakeDesignate{onCall: hang("wait:zone-0001", 0)}, testPlan(t), 1, time.Minute); err != context.DeadlineExceeded {
			t.Errorf("Apply() = %v, want the context's own error", err)
		}
	})
}

// TestApplyPropagationErrorKeepsWhatWasCreated asserts an ERROR in any stage
// ends the run without a retry and returns what was created so far, the zone or
// the recordsets that failed included.
func TestApplyPropagationErrorKeepsWhatWasCreated(t *testing.T) {
	for _, tc := range []struct {
		op    string
		fail  []error
		calls int
		want  []string
	}{
		{"wait:zone-0002", []error{errPropagation}, 4, allCreated[:2]},
		{"wait-recordsets:zone-0001", []error{errPropagation}, 10, allCreated[:6]},
		{"wait-recordsets:zone-0001", []error{nil, errPropagation}, 15, allCreated},
	} {
		f := &fakeDesignate{fail: map[string][]error{tc.op: tc.fail}}
		got, err := Apply(t.Context(), f, testPlan(t), 1, time.Second)
		if !errors.Is(err, designate.ErrPropagation) || strings.Contains(err.Error(), "--timeout") {
			t.Errorf("Apply() with a failed %s = %v, want ErrPropagation without the hint", tc.op, err)
		}
		wantEqual(t, "calls", f.events, everything[:tc.calls])
		wantEqual(t, "created", logicals(got.Created), tc.want)
	}
}

// TestApplyFailedWriteKeepsWhatWasCreated asserts a write that fails in the
// middle of a zone keeps the recordsets created before it.
func TestApplyFailedWriteKeepsWhatWasCreated(t *testing.T) {
	f := &fakeDesignate{fail: map[string][]error{"create:zone-0001-rs-0003": {errDuplicate}}}
	got, err := Apply(t.Context(), f, testPlan(t), 1, time.Second)
	if !errors.Is(err, errDuplicate) {
		t.Errorf("Apply() = %v, want the 409", err)
	}
	wantEqual(t, "calls", f.events, everything[:9])
	wantEqual(t, "created", logicals(got.Created), allCreated[:5])
}

func TestApplyRetriesTransientErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeDesignate{fail: map[string][]error{
			"create:zone-0002":         {errTransient, errTransient},
			"create:zone-0001-rs-0002": {errTransient},
			"update:zone-0003-rs-0001": {errTransient},
		}}
		got, err := Apply(t.Context(), f, testPlan(t), 2, time.Second)
		if err != nil {
			t.Fatalf("Apply() = %v, want nil", err)
		}
		if len(f.events) != len(everything)+4 {
			t.Errorf("%d calls, want one more for each of the 4 transient errors: %q", len(f.events), f.events)
		}
		wantEqual(t, "created", logicals(got.Created), allCreated)
	})
}

// TestApplyQuotaStopsTheRunOnFirstAttempt asserts a 413 is not retried and is
// what the run returns, even beside another failure and a cancel.
func TestApplyQuotaStopsTheRunOnFirstAttempt(t *testing.T) {
	for _, op := range []string{"create:zone-0002", "create:zone-0001-rs-0002", "update:zone-0001-rs-0003"} {
		f := &fakeDesignate{fail: map[string][]error{op: {errOverQuota}}}
		_, err := Apply(t.Context(), f, testPlan(t), 1, time.Second)
		if !errors.Is(err, designate.ErrQuota) {
			t.Errorf("Apply() with a 413 for %s = %v, want ErrQuota", op, err)
		}
		wantEqual(t, "calls", f.events, everything[:slices.Index(everything, op)+1])
	}
}

func TestApplyEmptyPlanMakesNoCall(t *testing.T) {
	f := &fakeDesignate{}
	got, err := Apply(t.Context(), f, &plan.Plan{}, 4, time.Second)
	if err != nil || got == nil || len(got.Created) != 0 || len(f.events) != 0 {
		t.Errorf("Apply() = %+v, %v after %q, want nothing created and no call", got, err, f.events)
	}
}

func TestApplyWithoutUpdates(t *testing.T) {
	f, p := &fakeDesignate{}, testPlan(t)
	for i := range p.Recordsets {
		p.Recordsets[i].Update = nil
	}
	if _, err := Apply(t.Context(), f, p, 1, time.Second); err != nil {
		t.Fatalf("Apply() = %v, want nil", err)
	}
	wantEqual(t, "calls", f.events, everything[:12])
}

// TestApplyParentCancellation asserts an interrupt during a wait or a write ends
// the run with the plain context.Canceled and what was created so far.
func TestApplyParentCancellation(t *testing.T) {
	for _, tc := range []struct {
		op   string
		want []string
	}{
		{"wait:zone-0002", allCreated[:2]},
		{"create:zone-0001-rs-0002", allCreated[:4]},
		{"wait-recordsets:zone-0003", allCreated},
		{"lookup:zone-0003-rs-0001", allCreated},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		f := &fakeDesignate{onCall: func(ctx context.Context, op string) error {
			if op != tc.op {
				return nil
			}
			cancel()
			return fmt.Errorf("x: %w", ctx.Err())
		}}
		p := testPlan(t)
		p.Recordsets[3].Lookup = true
		got, err := Apply(ctx, f, p, 1, time.Second)
		if err != context.Canceled {
			t.Errorf("Apply() canceled during %s = %v, want context.Canceled itself", tc.op, err)
		}
		wantEqual(t, "created", logicals(got.Created), tc.want)
		if last := f.events[len(f.events)-1]; last != tc.op {
			t.Errorf("last call = %q, want none after %q", last, tc.op)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f := &fakeDesignate{}
	if got, err := Apply(ctx, f, testPlan(t), 1, time.Second); err != context.Canceled || len(got.Created) != 0 || len(f.events) != 0 {
		t.Errorf("Apply() on a canceled context = %+v, %v after %q, want context.Canceled and no call", got, err, f.events)
	}
}

// TestRunStage asserts which of several errors a stage returns, and that an
// interrupt that lands as the last item succeeds is still reported.
func TestRunStage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		errs   []error
		cancel bool
		want   error
	}{
		{"none", []error{nil, nil}, false, nil},
		{"the first in item order", []error{nil, errDuplicate, errPropagation}, false, errDuplicate},
		{"a failure over a canceled sibling", []error{context.Canceled, errPropagation}, false, errPropagation},
		{"a quota error over any other", []error{errDuplicate, errOverQuota}, false, errOverQuota},
		{"a quota error over a cancel", []error{nil, errOverQuota}, true, errOverQuota},
		{"a cancel over a failure", []error{errDuplicate, nil}, true, context.Canceled},
		{"a late cancel", []error{nil, nil}, true, context.Canceled},
		{"canceled siblings alone", []error{nil, context.Canceled}, false, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var started sync.WaitGroup // every item runs, whatever the others return
			started.Add(len(tc.errs))
			results, err := runStage(ctx, tc.errs, len(tc.errs), func(_ context.Context, err error) (bool, error) {
				started.Done()
				started.Wait()
				if tc.cancel {
					cancel()
				}
				return true, err
			})
			if !errors.Is(err, tc.want) {
				t.Errorf("runStage() = %v, want %v", err, tc.want)
			}
			if slices.Contains(results, false) || len(results) != len(tc.errs) {
				t.Errorf("results = %v, want one for every item, a failed one included", results)
			}
		})
	}
}

// TestWithRetry asserts only transient errors are retried, a bounded number of
// times with a growing backoff, that a done context starts no attempt, and that
// it ends a backoff.
func TestWithRetry(t *testing.T) {
	for _, tc := range []struct {
		err      error
		attempts int
		took     time.Duration
	}{
		{nil, 1, 0},
		{errTransient, maxAttempts, 3750 * time.Millisecond},
		{errDuplicate, 1, 0},
		{errOverQuota, 1, 0},
		{errPropagation, 1, 0},
		{errMismatch, 1, 0},
		{context.DeadlineExceeded, 1, 0},
	} {
		synctest.Test(t, func(t *testing.T) {
			start, attempts := time.Now(), 0
			err := WithRetry(t.Context(), time.Second, func(context.Context) error { attempts++; return tc.err })
			if err != tc.err || attempts != tc.attempts || time.Since(start) != tc.took {
				t.Errorf("WithRetry() = %v after %d attempts and %v, want %v after %d and %v", err, attempts, time.Since(start), tc.err, tc.attempts, tc.took)
			}
		})
	}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		attempts := 0
		fail := func(context.Context) error { attempts++; return errTransient }
		if err := WithRetry(ctx, time.Second, fail); err != context.DeadlineExceeded || attempts != 1 {
			t.Errorf("WithRetry() = %v after %d attempts, want the context's error after 1", err, attempts)
		}
		if err := WithRetry(ctx, time.Second, fail); err != context.DeadlineExceeded || attempts != 1 {
			t.Errorf("WithRetry() on a done context = %v after %d more attempts, want its error and none", err, attempts-1)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := WithRetry(t.Context(), time.Second, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Errorf("WithRetry() of a hanging attempt = %v after %v, want its deadline after 1s", err, time.Since(start))
		}
	})
}
