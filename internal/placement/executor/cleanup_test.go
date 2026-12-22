package executor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gophercloud/gophercloud/v2"

	"github.com/B42Labs/dizzy/internal/placement"
	"github.com/B42Labs/dizzy/internal/resource"
)

const runID = "a1b2c3d4"

// fakeCleaner is a Placement that holds one run's objects and enforces the
// deletion order Placement does: it answers 409 for a provider with children or
// allocations and for a trait or class while a provider exists, and 404 for
// what is gone. Each call is recorded, and answers with the next error queued
// for it in fail.
type fakeCleaner struct {
	mu        sync.Mutex
	calls     []string
	fail      map[string][]error
	providers map[string]placement.Provider
	outside   map[string]bool     // ids that never joined the aggregate
	consumers map[string][]string // consumer id -> the provider ids it claims from
	foreign   map[string]bool     // consumers of a type other than DIZZY
	names     map[string]resource.Kind
}

// newFakeCleaner returns the cloud after a run of two trees, rp-0001 with a
// child and a grandchild and rp-0004 alone, and two consumers: alloc-0001 on
// both trees, alloc-0002 on the grandchild.
func newFakeCleaner() *fakeCleaner {
	f := &fakeCleaner{fail: map[string][]error{}, providers: map[string]placement.Provider{}, outside: map[string]bool{}, foreign: map[string]bool{}}
	for child, parent := range map[string]string{"rp-0001": "", "rp-0002": "rp-0001", "rp-0003": "rp-0002", "rp-0004": ""} {
		p := placement.Provider{Resource: resource.Resource{Kind: placement.KindProvider, Logical: child, ID: placement.ProviderID(runID, child)}}
		if parent != "" {
			p.ParentID = placement.ProviderID(runID, parent)
		}
		f.providers[p.ID] = p
	}
	f.consumers = map[string][]string{
		placement.ConsumerID(runID, "alloc-0001"): {placement.ProviderID(runID, "rp-0001"), placement.ProviderID(runID, "rp-0004")},
		placement.ConsumerID(runID, "alloc-0002"): {placement.ProviderID(runID, "rp-0003")},
	}
	f.names = map[string]resource.Kind{"CUSTOM_TR": placement.KindTrait, "CUSTOM_RC": placement.KindResourceClass}
	return f
}

// total is how many deletions tear newFakeCleaner's cloud down.
const total = 2 + 4 + 1 + 1

// label names an id by its logical name, for readable calls.
func (f *fakeCleaner) label(id string) string {
	for _, l := range []string{"rp-0001", "rp-0002", "rp-0003", "rp-0004"} {
		if placement.ProviderID(runID, l) == id {
			return l
		}
	}
	for _, l := range []string{"alloc-0001", "alloc-0002"} {
		if placement.ConsumerID(runID, l) == id {
			return l
		}
	}
	return id
}

// call records op, unless ctx has ended, and returns the next error queued for
// it.
func (f *fakeCleaner) call(ctx context.Context, op string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.calls = append(f.calls, op)
	if q := f.fail[op]; len(q) > 0 {
		f.fail[op] = q[1:]
		return q[0]
	}
	return nil
}

// listing returns the providers keep selects, in a fixed order.
func (f *fakeCleaner) listing(ctx context.Context, op string, keep func(placement.Provider) bool) ([]placement.Provider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call(ctx, op); err != nil {
		return nil, err
	}
	var out []placement.Provider
	for _, id := range slices.Sorted(maps.Keys(f.providers)) {
		if keep(f.providers[id]) {
			out = append(out, f.providers[id])
		}
	}
	return out, nil
}

func (f *fakeCleaner) ListProvidersByRun(ctx context.Context, _ string) ([]placement.Provider, error) {
	return f.listing(ctx, "list:providers", func(placement.Provider) bool { return true })
}

func (f *fakeCleaner) ListProvidersByAggregate(ctx context.Context, _ string) ([]placement.Provider, error) {
	return f.listing(ctx, "list:aggregate", func(p placement.Provider) bool { return !f.outside[p.ID] })
}

func (f *fakeCleaner) ListConsumers(ctx context.Context, providerID string) ([]resource.Resource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call(ctx, "consumers:"+f.label(providerID)); err != nil {
		return nil, err
	}
	var out []resource.Resource
	for _, id := range slices.Sorted(maps.Keys(f.consumers)) {
		if slices.Contains(f.consumers[id], providerID) && !f.foreign[id] {
			out = append(out, resource.Resource{Kind: placement.KindAllocation, ID: id})
		}
	}
	return out, nil
}

func (f *fakeCleaner) listNames(ctx context.Context, op string, kind resource.Kind) ([]resource.Resource, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call(ctx, op); err != nil {
		return nil, err
	}
	var out []resource.Resource
	for name, k := range f.names {
		if k == kind {
			out = append(out, resource.Resource{Kind: kind, Name: name, ID: name})
		}
	}
	return out, nil
}

func (f *fakeCleaner) ListTraitsByRun(ctx context.Context, _ string) ([]resource.Resource, error) {
	return f.listNames(ctx, "list:traits", placement.KindTrait)
}

func (f *fakeCleaner) ListResourceClassesByRun(ctx context.Context, _ string) ([]resource.Resource, error) {
	return f.listNames(ctx, "list:classes", placement.KindResourceClass)
}

func (f *fakeCleaner) Delete(ctx context.Context, r resource.Resource) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call(ctx, "delete:"+f.label(r.ID)); err != nil {
		return err
	}
	inUse, gone := false, false
	switch r.Kind {
	case placement.KindAllocation:
		_, ok := f.consumers[r.ID]
		gone = !ok
		delete(f.consumers, r.ID)
	case placement.KindProvider:
		_, ok := f.providers[r.ID]
		gone = !ok
		for _, p := range f.providers {
			inUse = inUse || p.ParentID == r.ID
		}
		for _, on := range f.consumers {
			inUse = inUse || slices.Contains(on, r.ID)
		}
		if !inUse {
			delete(f.providers, r.ID)
		}
	default:
		_, ok := f.names[r.ID]
		gone, inUse = !ok, len(f.providers) > 0
		if !inUse {
			delete(f.names, r.ID)
		}
	}
	switch {
	case gone:
		return gophercloud.ErrUnexpectedResponseCode{Actual: 404}
	case inUse:
		return fmt.Errorf("deleting %s: %w", r.ID, gophercloud.ErrUnexpectedResponseCode{Actual: 409})
	}
	return nil
}

// deletes returns the labels of the deleted resources in order.
func (f *fakeCleaner) deletes() []string {
	var out []string
	for _, c := range f.calls {
		if label, ok := strings.CutPrefix(c, "delete:"); ok {
			out = append(out, label)
		}
	}
	return out
}

func cleanup(t *testing.T, f *fakeCleaner, recorded ...resource.Resource) (int, error) {
	t.Helper()
	return Cleanup(t.Context(), f, runID, recorded, 1, time.Second)
}

func allocation(logical string) resource.Resource {
	return resource.Resource{Kind: placement.KindAllocation, Logical: logical, ID: placement.ConsumerID(runID, logical)}
}

// TestCleanupOrder asserts allocations go first, then each tree level from the
// deepest up, then traits, then classes, without a record. A second cleanup
// deletes nothing and succeeds.
func TestCleanupOrder(t *testing.T) {
	f := newFakeCleaner()
	if n, err := cleanup(t, f); n != total || err != nil {
		t.Errorf("Cleanup() = %d, %v, want %d, nil", n, err, total)
	}
	got := f.deletes()
	if len(got) != total {
		t.Fatalf("deleted %q, want %d resources", got, total)
	}
	slices.Sort(got[:2])
	slices.Sort(got[4:6])
	wantEvents(t, "deletions", got, "alloc-0001", "alloc-0002", "rp-0003", "rp-0002", "rp-0001", "rp-0004", "CUSTOM_TR", "CUSTOM_RC")

	if n, err := cleanup(t, f); n != 0 || err != nil {
		t.Errorf("second Cleanup() = %d, %v, want 0, nil", n, err)
	}
}

// TestCleanupRecordedAllocations asserts the recorded allocations go before any
// consumer listing, so none is left to discover, that a recorded id which is not
// the derived one is never deleted, and that no other recorded kind is a handle.
func TestCleanupRecordedAllocations(t *testing.T) {
	f := newFakeCleaner()
	n, err := cleanup(t, f, allocation("alloc-0001"), allocation("alloc-0002"),
		resource.Resource{Kind: placement.KindAllocation, Logical: "alloc-0003", ID: "somebody-elses"},
		resource.Resource{Kind: placement.KindProvider, Logical: "rp-0009", ID: placement.ProviderID(runID, "rp-0009")},
		resource.Resource{Kind: placement.KindResourceClass, Logical: "rc-0001", ID: "VCPU"})
	if n != total || err != nil {
		t.Errorf("Cleanup() = %d, %v, want %d, nil", n, err, total)
	}
	wantEvents(t, "first calls", f.calls[:3], "list:providers", "delete:alloc-0001", "delete:alloc-0002")
	for _, id := range []string{"somebody-elses", "VCPU", placement.ProviderID(runID, "rp-0009")} {
		if slices.Contains(f.deletes(), id) {
			t.Errorf("deleted the recorded %s", id)
		}
	}
}

// TestCleanupInvalidRunID asserts nothing is called for a run id that is not
// one.
func TestCleanupInvalidRunID(t *testing.T) {
	for _, id := range []string{"", "A1B2C3D4", "xyz"} {
		f := newFakeCleaner()
		n, err := Cleanup(t.Context(), f, id, []resource.Resource{allocation("alloc-0001")}, 1, time.Second)
		want := fmt.Sprintf("cleanup: invalid run id %q: want 8 lowercase hex characters", id)
		if n != 0 || err == nil || err.Error() != want || len(f.calls) != 0 {
			t.Errorf("Cleanup(%q) = %d, %v after %q, want %q and no call", id, n, err, f.calls, want)
		}
	}
}

// TestCleanupForeignConsumer asserts a consumer dizzy did not create keeps its
// allocation, and that the 409 it causes is reported and stops the cleanup
// before the traits.
func TestCleanupForeignConsumer(t *testing.T) {
	f := newFakeCleaner()
	f.foreign[placement.ConsumerID(runID, "alloc-0002")] = true
	n, err := cleanup(t, f)
	if n != 1 || !gophercloud.ResponseCodeIs(err, 409) {
		t.Errorf("Cleanup() = %d, %v, want 1 and the 409 of rp-0003", n, err)
	}
	wantEvents(t, "deletions", f.deletes(), "alloc-0001", "rp-0003")
}

// TestCleanupFallsBackToAggregate asserts the aggregate's members are deleted
// when the full listing fails, that the traits and classes stay, and that the
// listing error is returned either way.
func TestCleanupFallsBackToAggregate(t *testing.T) {
	errListing := errors.New("the full listing failed")
	for _, tc := range []struct {
		name    string
		outside string
		deleted int
		alsoErr int
	}{
		{name: "all joined", deleted: 6},
		{name: "a root never joined", outside: "rp-0004", deleted: 5},
		{name: "a child never joined", outside: "rp-0003", deleted: 1, alsoErr: 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCleaner()
			f.fail["list:providers"] = []error{errListing}
			if tc.outside != "" {
				f.outside[placement.ProviderID(runID, tc.outside)] = true
			}
			n, err := cleanup(t, f)
			if n != tc.deleted || !errors.Is(err, errListing) || gophercloud.ResponseCodeIs(err, tc.alsoErr) != (tc.alsoErr != 0) {
				t.Errorf("Cleanup() = %d, %v, want %d and the listing error, with status %d", n, err, tc.deleted, tc.alsoErr)
			}
			if len(f.names) != 2 || slices.Contains(f.calls, "list:traits") {
				t.Errorf("traits or classes were touched: %q", f.calls)
			}
		})
	}

	f := newFakeCleaner()
	errAggregate := errors.New("the aggregate listing failed")
	f.fail["list:providers"], f.fail["list:aggregate"] = []error{errListing}, []error{errAggregate}
	if n, err := cleanup(t, f, allocation("alloc-0001")); n != 0 || !errors.Is(err, errListing) || !errors.Is(err, errAggregate) || len(f.deletes()) != 0 {
		t.Errorf("Cleanup() = %d, %v after %q, want both listing errors and no delete", n, err, f.calls)
	}
}

// TestCleanupStopsAtFirstError asserts an error of any step ends the cleanup
// with the count so far, before the next step.
func TestCleanupStopsAtFirstError(t *testing.T) {
	for _, tc := range []struct {
		op      string
		deleted int
	}{
		{"delete:alloc-0001", 0},
		{"consumers:rp-0001", 1},
		{"delete:rp-0002", 3},
		{"list:traits", 6},
		{"delete:CUSTOM_TR", 6},
		{"list:classes", 7},
		{"delete:CUSTOM_RC", 7},
	} {
		t.Run(tc.op, func(t *testing.T) {
			f := newFakeCleaner()
			f.fail[tc.op] = []error{errDenied}
			n, err := cleanup(t, f, allocation("alloc-0001"))
			if n != tc.deleted || !errors.Is(err, placement.ErrForbidden) {
				t.Errorf("Cleanup() = %d, %v, want %d and ErrForbidden", n, err, tc.deleted)
			}
			if last := f.calls[len(f.calls)-1]; last != tc.op {
				t.Errorf("last call = %s, want %s", last, tc.op)
			}
			if n, err := cleanup(t, f); n != total-tc.deleted || err != nil {
				t.Errorf("Cleanup() run again = %d, %v, want the remaining %d, nil", n, err, total-tc.deleted)
			}
		})
	}
}

// TestCleanupRetriesAndTolerates404 asserts each kind of call survives a
// transient error, and that a resource somebody else deleted meanwhile, or a
// provider that vanished before its consumers were listed, is no failure.
func TestCleanupRetriesAndTolerates404(t *testing.T) {
	errGone := error(gophercloud.ErrUnexpectedResponseCode{Actual: 404})
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCleaner()
		for _, op := range []string{"list:providers", "consumers:rp-0001", "delete:rp-0001", "list:traits", "list:classes"} {
			f.fail[op] = []error{errTransient}
		}
		f.fail["consumers:rp-0002"] = []error{errGone}
		if n, err := cleanup(t, f); n != total || err != nil {
			t.Errorf("Cleanup() = %d, %v, want %d, nil", n, err, total)
		}
	})

	f := newFakeCleaner()
	f.fail["delete:CUSTOM_TR"] = []error{errGone}
	if n, err := cleanup(t, f); n != total-1 || err != nil {
		t.Errorf("Cleanup() = %d, %v, want %d, nil", n, err, total-1)
	}
}
