package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gophercloud/gophercloud/v2"

	"github.com/B42Labs/dizzy/internal/placement"
	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// The errors the client reports, one per class the executor tells apart.
var (
	errStale     = fmt.Errorf("writing: %w", placement.ErrGenerationConflict)
	errDenied    = fmt.Errorf("writing: %w", placement.ErrForbidden)
	errTransient = fmt.Errorf("writing: %w", gophercloud.ErrUnexpectedResponseCode{Actual: 503})
	errConflict  = fmt.Errorf("writing: %w", gophercloud.ErrUnexpectedResponseCode{Actual: 409})
	errTimeout   = fmt.Errorf("writing: %w", context.DeadlineExceeded)
)

// fakePlacement records every operation the executor drives and keeps
// generations as Placement does: each provider write and each claim bumps the
// generation of what it touches, and a write with another generation than the
// current one is refused. Each call is recorded as "verb:<logical>", a write
// with "@<generation>" behind it, and answers with the next error queued under
// "verb:<logical>" in fail. A call whose error is errTimeout still takes effect,
// standing in for a write whose answer was lost. onCall, when set, runs outside
// the lock at the start of every call.
type fakePlacement struct {
	mu        sync.Mutex
	events    []string
	fail      map[string][]error
	onCall    func(ctx context.Context, op string)
	providers map[string]int // provider id -> generation
	consumers map[string]int // allocation logical name -> generation
	standard  bool           // map every class to a standard one
}

func newFakePlacement() *fakePlacement {
	return &fakePlacement{fail: map[string][]error{}, providers: map[string]int{}, consumers: map[string]int{}}
}

// call records op with detail behind it, and applies effect unless an error is
// queued for op.
func (f *fakePlacement) call(ctx context.Context, op, detail string, effect func() error) error {
	if f.onCall != nil {
		f.onCall(ctx, op)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, op+detail)
	if q := f.fail[op]; len(q) > 0 {
		f.fail[op] = q[1:]
		if errors.Is(q[0], errTimeout) {
			_ = effect()
		}
		return q[0]
	}
	return effect()
}

// providerWrite is a call that needs the current generation of a provider and
// returns the next.
func (f *fakePlacement) providerWrite(ctx context.Context, op, id string, generation int) (int, error) {
	err := f.call(ctx, op, fmt.Sprintf("@%d", generation), func() error {
		if f.providers[id] != generation {
			return errStale
		}
		f.providers[id]++
		return nil
	})
	return generation + 1, err
}

func nothing() error { return nil }

func (f *fakePlacement) CreateResourceClass(ctx context.Context, rc plan.ResourceClass) (resource.Resource, error) {
	if f.standard {
		return resource.Resource{}, nil
	}
	return created(placement.KindResourceClass, rc.Name, f.call(ctx, "class:"+rc.Name, "", nothing))
}

func (f *fakePlacement) CreateTrait(ctx context.Context, tr plan.Trait) (resource.Resource, error) {
	return created(placement.KindTrait, tr.Name, f.call(ctx, "trait:"+tr.Name, "", nothing))
}

func (f *fakePlacement) CreateProvider(ctx context.Context, pr plan.Provider) (placement.Provider, error) {
	r, err := created(placement.KindProvider, pr.Name, f.call(ctx, "provider:"+pr.Name, "", func() error {
		if _, ok := f.providers["id-"+pr.Parent]; pr.Parent != "" && !ok {
			return fmt.Errorf("parent %s does not exist", pr.Parent)
		}
		f.providers["id-"+pr.Name] = 0
		return nil
	}))
	return placement.Provider{Resource: r}, err
}

func (f *fakePlacement) ProviderGeneration(ctx context.Context, id string) (generation int, err error) {
	err = f.call(ctx, "read:"+strings.TrimPrefix(id, "id-"), "", func() error { generation = f.providers[id]; return nil })
	return generation, err
}

func (f *fakePlacement) SetInventories(ctx context.Context, id string, _ []plan.Inventory, generation int) (int, error) {
	return f.providerWrite(ctx, "inventories:"+strings.TrimPrefix(id, "id-"), id, generation)
}

func (f *fakePlacement) SetTraits(ctx context.Context, id string, _ []string, generation int) (int, error) {
	return f.providerWrite(ctx, "traits:"+strings.TrimPrefix(id, "id-"), id, generation)
}

func (f *fakePlacement) JoinRunAggregate(ctx context.Context, id string, generation int) (int, error) {
	return f.providerWrite(ctx, "aggregate:"+strings.TrimPrefix(id, "id-"), id, generation)
}

func (f *fakePlacement) UpdateInventoryTotal(ctx context.Context, id string, inv plan.Inventory, generation int) (int, error) {
	return f.providerWrite(ctx, "update:"+strings.TrimPrefix(id, "id-")+"/"+inv.ResourceClass, id, generation)
}

func (f *fakePlacement) QueryCandidates(ctx context.Context, q plan.CandidateQuery) (int, error) {
	return 0, f.call(ctx, "query:"+q.Name, "", nothing)
}

func (f *fakePlacement) Claim(ctx context.Context, a plan.Allocation, generation *int) (resource.Resource, error) {
	detail := "@null"
	if generation != nil {
		detail = fmt.Sprintf("@%d", *generation)
	}
	return res(placement.KindAllocation, a.Name), f.call(ctx, "claim:"+a.Name, detail, func() error {
		current, exists := f.consumers[a.Name]
		if exists != (generation != nil) || (exists && current != *generation) {
			return errStale
		}
		f.consumers[a.Name] = current + 1
		for _, cl := range a.Claims {
			f.providers["id-"+cl.Provider]++
		}
		return nil
	})
}

func (f *fakePlacement) ConsumerGeneration(ctx context.Context, a plan.Allocation) (generation *int, err error) {
	err = f.call(ctx, "readconsumer:"+a.Name, "", func() error {
		if current, ok := f.consumers[a.Name]; ok {
			generation = &current
		}
		return nil
	})
	return generation, err
}

// res is the resource the fake returns for a logical name.
func res(kind resource.Kind, logical string) resource.Resource {
	return resource.Resource{Kind: kind, Logical: logical, ID: "id-" + logical}
}

// created is the outcome of a create that ended with err: like the client, it
// returns the zero Resource with an error.
func created(kind resource.Kind, logical string, err error) (resource.Resource, error) {
	if err != nil {
		return resource.Resource{}, err
	}
	return res(kind, logical), nil
}

// logicals returns the logical names of rs.
func logicals(rs []resource.Resource) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Logical)
	}
	return out
}

// eventsOf returns the recorded events whose logical name, or whose provider,
// is name, in order.
func (f *fakePlacement) eventsOf(name string) []string {
	var out []string
	for _, e := range f.events {
		op, _, _ := strings.Cut(e, "@")
		_, logical, _ := strings.Cut(op, ":")
		if logical == name || strings.HasPrefix(logical, name+"/") {
			out = append(out, e)
		}
	}
	return out
}

func wantEvents(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

// captureLog redirects the default logger into the returned buffer for the rest
// of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// fullPlan exercises every stage on two trees, one of them three levels deep,
// in depth-first order, so the plan order differs from the creation order.
func fullPlan() *plan.Plan {
	inv := []plan.Inventory{{ResourceClass: "rc-0001", Total: 10}}
	return &plan.Plan{
		Scenario:        "t",
		ResourceClasses: []plan.ResourceClass{{Name: "rc-0001"}, {Name: "rc-0002"}},
		Traits:          []plan.Trait{{Name: "tr-0001"}},
		Providers: []plan.Provider{
			{Name: "rp-0001", Traits: []string{"tr-0001"}, Inventories: []plan.Inventory{
				{ResourceClass: "rc-0001", Total: 10, UpdateTotalTo: 8}, {ResourceClass: "rc-0002", Total: 10, UpdateTotalTo: 12},
			}},
			{Name: "rp-0002", Parent: "rp-0001", Inventories: inv},
			{Name: "rp-0003", Parent: "rp-0002", Inventories: inv},
			{Name: "rp-0004", Traits: []string{"tr-0001"}, Inventories: inv},
			{Name: "rp-0005", Parent: "rp-0004", Inventories: inv},
		},
		Queries: []plan.CandidateQuery{
			{Name: "query-0001", Resources: []plan.Amount{{ResourceClass: "rc-0001", Amount: 1}}},
			{Name: "query-0002", Resources: []plan.Amount{{ResourceClass: "rc-0002", Amount: 1}}},
		},
		Allocations: []plan.Allocation{
			{Name: "alloc-0001", Claims: []plan.Claim{{Provider: "rp-0001", ResourceClass: "rc-0001", Amount: 1}, {Provider: "rp-0004", ResourceClass: "rc-0001", Amount: 1}}},
			{Name: "alloc-0002", Claims: []plan.Claim{{Provider: "rp-0001", ResourceClass: "rc-0002", Amount: 1}}},
			{Name: "alloc-0003", Claims: []plan.Claim{{Provider: "rp-0003", ResourceClass: "rc-0001", Amount: 1}}},
		},
	}
}

// everything is Result.Created of a fullPlan apply that lost nothing.
var everything = []string{"rc-0001", "rc-0002", "tr-0001", "rp-0001", "rp-0002", "rp-0003", "rp-0004", "rp-0005", "alloc-0001", "alloc-0002", "alloc-0003"}

func TestFullPlanIsValid(t *testing.T) {
	if err := fullPlan().Validate(); err != nil {
		t.Fatal(err)
	}
}

// TestApplyStageOrdering asserts every call of a stage comes after every call of
// the stage before it, with a stage of its own per tree level, and that there is
// no other call.
func TestApplyStageOrdering(t *testing.T) {
	f := newFakePlacement()
	got, err := Apply(t.Context(), f, fullPlan(), 4, time.Second)
	if err != nil {
		t.Fatalf("Apply() = %v, want nil", err)
	}
	stages := [][]string{
		{"class:rc-0001", "class:rc-0002"},
		{"trait:tr-0001"},
		{"provider:rp-0001", "provider:rp-0004"},
		{"provider:rp-0002", "provider:rp-0005"},
		{"provider:rp-0003"},
		{
			"inventories:rp-0001@0", "traits:rp-0001@1", "aggregate:rp-0001@2",
			"inventories:rp-0002@0", "aggregate:rp-0002@1",
			"inventories:rp-0003@0", "aggregate:rp-0003@1",
			"inventories:rp-0004@0", "traits:rp-0004@1", "aggregate:rp-0004@2",
			"inventories:rp-0005@0", "aggregate:rp-0005@1",
		},
		{"query:query-0001", "query:query-0002"},
		{"claim:alloc-0001@null", "claim:alloc-0002@null", "claim:alloc-0003@null"},
		// Two claims bumped rp-0001 since its aggregate write, so the update reads.
		{"read:rp-0001", "update:rp-0001/rc-0001@5", "update:rp-0001/rc-0002@6"},
	}
	rest := f.events
	for n, want := range stages {
		if len(rest) < len(want) {
			t.Fatalf("stage %d: only %q left, want %q", n+1, rest, want)
		}
		stage := slices.Sorted(slices.Values(rest[:len(want)]))
		wantEvents(t, fmt.Sprintf("stage %d", n+1), stage, slices.Sorted(slices.Values(want))...)
		rest = rest[len(want):]
	}
	if len(rest) > 0 {
		t.Errorf("unexpected calls after the last stage: %q", rest)
	}
	wantEvents(t, "created", logicals(got.Created), everything...)
}

// TestApplySerializesProviderWrites asserts the writes of one provider never
// overlap and chain their generations, while those of two providers do overlap:
// every inventory write waits until a second one is under way.
func TestApplySerializesProviderWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakePlacement()
		var mu sync.Mutex
		inFlight := map[string]int{}
		most, mostPerProvider := 0, 0
		f.onCall = func(_ context.Context, op string) {
			verb, name, _ := strings.Cut(op, ":")
			if verb != "inventories" && verb != "traits" && verb != "aggregate" {
				return
			}
			mu.Lock()
			inFlight[name]++
			busy := 0
			for _, n := range inFlight {
				mostPerProvider = max(mostPerProvider, n)
				if n > 0 {
					busy++
				}
			}
			most = max(most, busy)
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			inFlight[name]--
			mu.Unlock()
		}
		if _, err := Apply(t.Context(), f, fullPlan(), 3, time.Second); err != nil {
			t.Fatalf("Apply() = %v, want nil", err)
		}
		if mostPerProvider != 1 {
			t.Errorf("%d writes of one provider at once, want 1", mostPerProvider)
		}
		if most != 3 {
			t.Errorf("writes of %d providers at once, want 3", most)
		}
		wantEvents(t, "writes of rp-0004", f.eventsOf("rp-0004"),
			"provider:rp-0004", "inventories:rp-0004@0", "traits:rp-0004@1", "aggregate:rp-0004@2")
	})
}

// TestApplyReReadsGeneration asserts a write that failed in a way a re-read can
// mend wins on its second attempt, which carries the generation read in between.
// A write that timed out has landed, so resending its first generation would
// conflict.
func TestApplyReReadsGeneration(t *testing.T) {
	for _, tc := range []struct {
		name, op string
		err      error
		of       string
		want     []string
	}{
		{"provider write, conflict", "inventories:rp-0002", errStale, "rp-0002",
			[]string{"provider:rp-0002", "inventories:rp-0002@0", "read:rp-0002", "inventories:rp-0002@0", "aggregate:rp-0002@1"}},
		{"provider write, timeout", "inventories:rp-0002", errTimeout, "rp-0002",
			[]string{"provider:rp-0002", "inventories:rp-0002@0", "read:rp-0002", "inventories:rp-0002@1", "aggregate:rp-0002@2"}},
		{"provider write, transient", "aggregate:rp-0002", errTransient, "rp-0002",
			[]string{"provider:rp-0002", "inventories:rp-0002@0", "aggregate:rp-0002@1", "read:rp-0002", "aggregate:rp-0002@1"}},
		{"claim, conflict", "claim:alloc-0003", errStale, "alloc-0003",
			[]string{"claim:alloc-0003@null", "readconsumer:alloc-0003", "claim:alloc-0003@null"}},
		{"claim, timeout", "claim:alloc-0003", errTimeout, "alloc-0003",
			[]string{"claim:alloc-0003@null", "readconsumer:alloc-0003", "claim:alloc-0003@1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakePlacement()
				f.fail[tc.op] = []error{tc.err}
				got, err := Apply(t.Context(), f, fullPlan(), 4, time.Second)
				if err != nil {
					t.Fatalf("Apply() = %v, want nil", err)
				}
				wantEvents(t, "calls", f.eventsOf(tc.of), tc.want...)
				wantEvents(t, "created", logicals(got.Created), everything...)
			})
		})
	}
}

// TestApplyLostConflicts asserts that a write which conflicts on all of its five
// attempts fails nothing but what depends on it, and is named in a warning.
func TestApplyLostConflicts(t *testing.T) {
	lost := slices.Repeat([]error{errStale}, maxAttempts)
	for _, tc := range []struct {
		name, op string
		// created leaves out what a lost write kept from being claimed.
		missing []string
		// want lists the calls that follow the lost write on what it touches.
		of   string
		want []string
		warn string
	}{
		{
			name: "inventories", op: "inventories:rp-0001", of: "rp-0001",
			// No traits, no aggregate, no update; both claims that name it are skipped.
			missing: []string{"alloc-0001", "alloc-0002"},
			warn:    "kind=resource_provider logical=rp-0001",
		},
		{
			name: "traits", op: "traits:rp-0001", of: "rp-0001",
			want: []string{"read:rp-0001", "update:rp-0001/rc-0001@3", "update:rp-0001/rc-0002@4"},
			warn: "kind=resource_provider logical=rp-0001",
		},
		{
			name: "aggregate", op: "aggregate:rp-0001", of: "rp-0001",
			want: []string{"read:rp-0001", "update:rp-0001/rc-0001@4", "update:rp-0001/rc-0002@5"},
			warn: "kind=resource_provider logical=rp-0001",
		},
		{
			name: "claim", op: "claim:alloc-0002", of: "alloc-0002",
			missing: []string{"alloc-0002"},
			warn:    "kind=allocation logical=alloc-0002",
		},
		{
			name: "update", op: "update:rp-0001/rc-0001", of: "rp-0001",
			warn: "kind=inventory logical=rp-0001",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := captureLog(t)
				f := newFakePlacement()
				f.fail[tc.op] = slices.Clone(lost)
				got, err := Apply(t.Context(), f, fullPlan(), 4, time.Second)
				if err != nil {
					t.Fatalf("Apply() = %v, want nil", err)
				}
				calls := f.eventsOf(tc.of)
				attempts, last := 0, 0
				for i, e := range calls {
					if strings.HasPrefix(e, tc.op+"@") {
						attempts, last = attempts+1, i
					}
				}
				if attempts != maxAttempts {
					t.Errorf("%s attempted %d times, want %d: %q", tc.op, attempts, maxAttempts, calls)
				}
				wantEvents(t, "calls after the lost write", calls[last+1:], tc.want...)
				want := slices.DeleteFunc(slices.Clone(everything), func(l string) bool { return slices.Contains(tc.missing, l) })
				wantEvents(t, "created", logicals(got.Created), want...)
				if !strings.Contains(log.String(), "level=WARN msg=\"generation conflict on every attempt; going on without this write\" "+tc.warn) {
					t.Errorf("no warning names %s:\n%s", tc.warn, log)
				}
			})
		})
	}
}

// TestApplyKeepsLandedClaim asserts a claim that landed although its answer was
// lost is recorded, and reported as no lost write, when every resend conflicts.
func TestApplyKeepsLandedClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := captureLog(t)
		f := newFakePlacement()
		f.fail["claim:alloc-0002"] = []error{errTimeout, errStale, errStale, errStale, errStale}
		got, err := Apply(t.Context(), f, fullPlan(), 4, time.Second)
		if err != nil {
			t.Fatalf("Apply() = %v, want nil", err)
		}
		wantEvents(t, "created", logicals(got.Created), everything...)
		if strings.Contains(log.String(), "level=WARN") {
			t.Errorf("the claim is in place, yet the log warns:\n%s", log)
		}
	})
}

// TestApplyStops asserts the errors no re-read can mend stop the run where they
// occur, after one attempt unless the error is transient, with the resources
// created so far.
func TestApplyStops(t *testing.T) {
	for _, tc := range []struct {
		name, op string
		errs     []error
		attempts int
		created  []string
	}{
		{"denied class", "class:rc-0001", []error{errDenied}, 1, nil},
		{"denied trait", "trait:tr-0001", []error{errDenied}, 1, []string{"rc-0001", "rc-0002"}},
		{"denied provider", "provider:rp-0002", []error{errDenied}, 1, []string{"rc-0001", "rc-0002", "tr-0001", "rp-0001", "rp-0004"}},
		{"denied inventories", "inventories:rp-0001", []error{errDenied}, 1, everything[:8]},
		{"other conflict on a query", "query:query-0001", []error{errConflict}, 1, everything[:8]},
		{"other conflict on a claim", "claim:alloc-0001", []error{errConflict}, 1, everything[:8]},
		{"denied update", "update:rp-0001/rc-0001", []error{errDenied}, 1, everything},
		{"unavailable claim", "claim:alloc-0001", slices.Repeat([]error{errTransient}, maxAttempts), maxAttempts, everything[:8]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakePlacement()
				f.fail[tc.op] = tc.errs
				got, err := Apply(t.Context(), f, fullPlan(), 1, time.Second)
				if !errors.Is(err, tc.errs[0]) {
					t.Errorf("Apply() = %v, want %v", err, tc.errs[0])
				}
				wantEvents(t, "created", logicals(got.Created), tc.created...)
				attempts := 0
				for _, e := range f.events {
					if e == tc.op || strings.HasPrefix(e, tc.op+"@") {
						attempts++
					}
				}
				if attempts != tc.attempts {
					t.Errorf("%s attempted %d times, want %d", tc.op, attempts, tc.attempts)
				}
				if last := f.events[len(f.events)-1]; last != tc.op && !strings.HasPrefix(last, tc.op+"@") {
					t.Errorf("last call = %s, want %s: the run must stop there", last, tc.op)
				}
			})
		})
	}
}

// TestApplyCanceled asserts an interrupt returns context.Canceled, lets the call
// under way finish and be recorded, and starts no other.
func TestApplyCanceled(t *testing.T) {
	for _, tc := range []struct {
		during, last string
		created      []string
	}{
		{"provider:rp-0001", "provider:rp-0001", everything[:4]},
		{"inventories:rp-0001", "inventories:rp-0001@0", everything[:8]},
		{"claim:alloc-0002", "claim:alloc-0002@null", everything[:10]},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		f := newFakePlacement()
		f.onCall = func(_ context.Context, op string) {
			if op == tc.during {
				cancel()
			}
		}
		got, err := Apply(ctx, f, fullPlan(), 1, time.Second)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Apply() interrupted during %s = %v, want context.Canceled", tc.during, err)
		}
		if last := f.events[len(f.events)-1]; last != tc.last {
			t.Errorf("last call = %s, want %s", last, tc.last)
		}
		wantEvents(t, "created", logicals(got.Created), tc.created...)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f := newFakePlacement()
	if got, err := Apply(ctx, f, fullPlan(), 1, time.Second); !errors.Is(err, context.Canceled) || len(got.Created) != 0 || len(f.events) != 0 {
		t.Errorf("Apply() on a canceled context = %+v, %v after %q, want context.Canceled and no call", got, err, f.events)
	}
}

// TestRunStageReportsLateCancel asserts an interrupt that lands as the last item
// succeeds is still reported, so an apply never passes for complete.
func TestRunStageReportsLateCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	_, err := runStage(ctx, []int{0}, 1, func(context.Context, int) (int, error) { cancel(); return 0, nil })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("runStage() = %v, want context.Canceled", err)
	}
}

func TestApplyEmptyPlan(t *testing.T) {
	f := newFakePlacement()
	got, err := Apply(t.Context(), f, &plan.Plan{}, 4, time.Second)
	if err != nil || len(got.Created) != 0 || len(f.events) != 0 {
		t.Errorf("Apply() = %+v, %v after %q, want nothing created and no call", got, err, f.events)
	}
}

// TestApplyLeavesOutStandardClasses asserts a class the client maps to a
// standard one never reaches the record, so no cleanup can name it.
func TestApplyLeavesOutStandardClasses(t *testing.T) {
	f := newFakePlacement()
	f.standard = true
	got, err := Apply(t.Context(), f, fullPlan(), 4, time.Second)
	if err != nil {
		t.Fatalf("Apply() = %v, want nil", err)
	}
	wantEvents(t, "created", logicals(got.Created), everything[2:]...)
}

// TestApplyLogsCandidates asserts a query without candidates is logged with its
// count and fails nothing.
func TestApplyLogsCandidates(t *testing.T) {
	log := captureLog(t)
	if _, err := Apply(t.Context(), newFakePlacement(), fullPlan(), 4, time.Second); err != nil {
		t.Fatalf("Apply() = %v, want nil", err)
	}
	if !strings.Contains(log.String(), "query=query-0001 candidates=0") {
		t.Errorf("no line names query-0001 and its count:\n%s", log)
	}
}

// TestStockProviderMarksLostInventory asserts only a failed inventory write is
// marked as leaving the provider empty, and that the cause stays in the chain.
func TestStockProviderMarksLostInventory(t *testing.T) {
	pr := fullPlan().Providers[0]
	for op, empty := range map[string]bool{"inventories:rp-0001": true, "traits:rp-0001": false, "aggregate:rp-0001": false} {
		f := newFakePlacement()
		f.fail[op] = []error{errDenied}
		err := StockProvider(t.Context(), f, pr, placement.Provider{Resource: res(placement.KindProvider, pr.Name)}, time.Second)
		if !errors.Is(err, placement.ErrForbidden) || errors.Is(err, errNoInventory) != empty {
			t.Errorf("StockProvider() with a denied %s = %v, want ErrForbidden and errNoInventory %v", op, err, empty)
		}
	}
}

func TestUpdateInventoriesWithoutUpdates(t *testing.T) {
	f := newFakePlacement()
	if err := UpdateInventories(t.Context(), f, fullPlan().Providers[1], "id-rp-0002", time.Second); err != nil || len(f.events) != 0 {
		t.Errorf("UpdateInventories() = %v after %q, want nil and no call", err, f.events)
	}
}

// attemptLog runs WithGeneration with a write that fails with errs in turn, and
// returns what it called and how long it took.
func attemptLog(ctx context.Context, readErrs, writeErrs []error) (calls []string, took time.Duration, err error) {
	next := func(errs *[]error) error {
		if len(*errs) == 0 {
			return nil
		}
		err := (*errs)[0]
		*errs = (*errs)[1:]
		return err
	}
	reads, start := 100, time.Now()
	err = WithGeneration(ctx, time.Second, 7,
		func(context.Context) (int, error) {
			calls = append(calls, "read")
			reads++
			return reads, next(&readErrs)
		},
		func(_ context.Context, generation int) error {
			calls = append(calls, fmt.Sprintf("write@%d", generation))
			return next(&writeErrs)
		})
	return calls, time.Since(start), err
}

// TestWithGeneration pins the third retry class: which failures lead to another
// attempt, that each such attempt reads first, and the shared budget and
// backoff.
func TestWithGeneration(t *testing.T) {
	for _, tc := range []struct {
		name      string
		readErrs  []error
		writeErrs []error
		want      []string
		took      time.Duration
		err       error
	}{
		{name: "first attempt wins without a read", want: []string{"write@7"}},
		{name: "conflict", writeErrs: []error{errStale}, want: []string{"write@7", "read", "write@101"}, took: 250 * time.Millisecond},
		{name: "timeout", writeErrs: []error{errTimeout}, want: []string{"write@7", "read", "write@101"}, took: 250 * time.Millisecond},
		{name: "transient", writeErrs: []error{errTransient}, want: []string{"write@7", "read", "write@101"}, took: 250 * time.Millisecond},
		{name: "a failed read spends an attempt", writeErrs: []error{errStale}, readErrs: []error{errTransient},
			want: []string{"write@7", "read", "read", "write@102"}, took: 750 * time.Millisecond},
		{name: "a refused read is final", writeErrs: []error{errStale}, readErrs: []error{errDenied}, want: []string{"write@7", "read"}, took: 250 * time.Millisecond, err: placement.ErrForbidden},
		{name: "every attempt conflicts", writeErrs: slices.Repeat([]error{errStale}, 9),
			want: []string{"write@7", "read", "write@101", "read", "write@102", "read", "write@103", "read", "write@104"}, took: 3750 * time.Millisecond, err: placement.ErrGenerationConflict},
		{name: "denied", writeErrs: []error{errDenied}, want: []string{"write@7"}, err: placement.ErrForbidden},
		{name: "other conflict", writeErrs: []error{errConflict}, want: []string{"write@7"}, err: errConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls, took, err := attemptLog(t.Context(), tc.readErrs, tc.writeErrs)
				if !errors.Is(err, tc.err) {
					t.Errorf("WithGeneration() = %v, want %v", err, tc.err)
				}
				wantEvents(t, "calls", calls, tc.want...)
				if took != tc.took {
					t.Errorf("backed off for %v, want %v", took, tc.took)
				}
			})
		})
	}
}

// TestWithGenerationBoundsEachAttempt asserts opTimeout ends an attempt that
// hangs, and that the next one starts with a read.
func TestWithGenerationBoundsEachAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls []string
		err := WithGeneration(t.Context(), time.Minute, 0,
			func(context.Context) (int, error) { calls = append(calls, "read"); return 1, nil },
			func(ctx context.Context, generation int) error {
				calls = append(calls, fmt.Sprintf("write@%d", generation))
				if generation == 0 {
					<-ctx.Done()
				}
				return ctx.Err()
			})
		if err != nil {
			t.Errorf("WithGeneration() = %v, want nil", err)
		}
		wantEvents(t, "calls", calls, "write@0", "read", "write@1")
	})
}

// TestRetryStopsWithItsContext asserts a cancellation ends the backoff at once
// and is what the caller sees.
func TestRetryStopsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		calls, took, err := attemptLog(ctx, nil, []error{errStale, errStale})
		if !errors.Is(err, context.DeadlineExceeded) || took != 100*time.Millisecond {
			t.Errorf("WithGeneration() = %v after %v, want the context's error after 100ms", err, took)
		}
		wantEvents(t, "calls", calls, "write@7")
	})
}

// TestWithRetry asserts it retries transient errors alone: a stale generation
// resent as it is would conflict again.
func TestWithRetry(t *testing.T) {
	for _, tc := range []struct {
		err      error
		attempts int
	}{{errTransient, maxAttempts}, {errStale, 1}, {errDenied, 1}, {errTimeout, 1}} {
		synctest.Test(t, func(t *testing.T) {
			attempts := 0
			err := WithRetry(t.Context(), time.Second, func(context.Context) error { attempts++; return tc.err })
			if !errors.Is(err, tc.err) || attempts != tc.attempts {
				t.Errorf("WithRetry() = %v after %d attempts, want %v after %d", err, attempts, tc.err, tc.attempts)
			}
		})
	}
}
