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

	"github.com/B42Labs/dizzy/internal/designate"
	"github.com/B42Labs/dizzy/internal/resource"
)

const testRun = "a1b2c3d4"

// fakeCleaner is a cloud with the zones of testRun that listed names. It records
// every call and answers the delete of a zone that is not live with a 404.
type fakeCleaner struct {
	listed []resource.Resource
	onCall func(ctx context.Context, op string) error

	mu    sync.Mutex
	live  map[string]bool // by ID
	fail  map[string][]error
	calls []string
}

func newFakeCleaner(listed ...resource.Resource) *fakeCleaner {
	f := &fakeCleaner{listed: listed, live: map[string]bool{}, fail: map[string][]error{}}
	for _, z := range listed {
		f.live[z.ID] = true
	}
	return f
}

func (f *fakeCleaner) call(ctx context.Context, op string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	f.calls = append(f.calls, op)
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

func (f *fakeCleaner) ListZonesByRun(ctx context.Context, runID string) ([]resource.Resource, error) {
	if err := f.call(ctx, "list:"+runID); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(f.listed), func(z resource.Resource) bool { return !f.live[z.ID] }), nil
}

func (f *fakeCleaner) DeleteZone(ctx context.Context, r resource.Resource) error {
	if err := f.call(ctx, "delete:"+r.Logical); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.live[r.ID] {
		return errGone
	}
	delete(f.live, r.ID)
	return nil
}

func (f *fakeCleaner) WaitForZoneGone(ctx context.Context, r resource.Resource) error {
	return f.call(ctx, "wait:"+r.Logical)
}

// zones returns the zones zone-0001 to zone-<n>.
func zones(n int) []resource.Resource {
	var out []resource.Resource
	for i := range n {
		out = append(out, res(designate.KindZone, fmt.Sprintf("zone-%04d", i+1)))
	}
	return out
}

// wantCleanup runs Cleanup with one worker and fails the test unless it deletes
// want zones, returns an error that wraps wantErr, and makes exactly calls. It
// returns the text of the error.
func wantCleanup(t *testing.T, f *fakeCleaner, recorded []resource.Resource, want int, wantErr error, calls ...string) string {
	t.Helper()
	deleted, err := Cleanup(t.Context(), f, testRun, recorded, 1, time.Second)
	if deleted != want || !errors.Is(err, wantErr) {
		t.Errorf("Cleanup() = %d, %v, want %d, %v", deleted, err, want, wantErr)
	}
	wantEqual(t, "calls", f.calls, calls)
	return fmt.Sprint(err)
}

func TestCleanupDeletesZonesAndWaits(t *testing.T) {
	wantCleanup(t, newFakeCleaner(zones(2)...), nil, 2, nil,
		"list:a1b2c3d4", "delete:zone-0001", "wait:zone-0001", "delete:zone-0002", "wait:zone-0002")
}

// TestCleanupDeletesRecordedZones asserts a recorded zone the listing missed is
// deleted by its ID, one it found is deleted once, and a recordset, which goes
// with its zone, is neither deleted nor counted.
func TestCleanupDeletesRecordedZones(t *testing.T) {
	all := zones(3)
	f := newFakeCleaner(all[:2]...)
	f.live[all[2].ID] = true
	recorded := []resource.Resource{all[1], all[2], all[2], {Kind: designate.KindZone, Logical: "zone-0009"}, res(designate.KindRecordset, "zone-0001-rs-0001")}
	wantCleanup(t, f, recorded, 3, nil,
		"list:a1b2c3d4", "delete:zone-0001", "wait:zone-0001", "delete:zone-0002", "wait:zone-0002", "delete:zone-0003", "wait:zone-0003")
}

// TestCleanupSecondRunDeletesNothing asserts a second cleanup from the same
// record finds nothing to list, takes the 404 of each recorded zone for success,
// and counts none.
func TestCleanupSecondRunDeletesNothing(t *testing.T) {
	f := newFakeCleaner(zones(2)...)
	if deleted, err := Cleanup(t.Context(), f, testRun, zones(2), 4, time.Second); deleted != 2 || err != nil {
		t.Fatalf("first Cleanup() = %d, %v, want 2, nil", deleted, err)
	}
	f.calls = nil
	wantCleanup(t, f, zones(2), 0, nil, "list:a1b2c3d4", "delete:zone-0001", "delete:zone-0002")
}

func TestCleanupInvalidRunID(t *testing.T) {
	for _, id := range []string{"", "A1B2C3D4", "xyz", "a1b2c3d4e", "*"} {
		f := newFakeCleaner(zones(1)...)
		deleted, err := Cleanup(t.Context(), f, id, zones(1), 1, time.Second)
		if want := fmt.Sprintf("cleanup: invalid run id %q: want 8 lowercase hex characters", id); deleted != 0 || err == nil || err.Error() != want {
			t.Errorf("Cleanup(%q) = %d, %v, want 0, %q", id, deleted, err, want)
		}
		if len(f.calls) != 0 {
			t.Errorf("Cleanup(%q) made the calls %q, want none", id, f.calls)
		}
	}
}

func TestCleanupListingError(t *testing.T) {
	f := newFakeCleaner(zones(1)...)
	f.fail["list:a1b2c3d4"] = []error{errDuplicate}
	wantCleanup(t, f, zones(1), 0, errDuplicate, "list:a1b2c3d4")
}

func TestCleanupRetriesTransientErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeCleaner(zones(1)...)
		f.fail["list:a1b2c3d4"] = []error{errTransient}
		f.fail["delete:zone-0001"] = []error{errTransient, errTransient}
		wantCleanup(t, f, nil, 1, nil,
			"list:a1b2c3d4", "list:a1b2c3d4", "delete:zone-0001", "delete:zone-0001", "delete:zone-0001", "wait:zone-0001")
	})
}

func TestCleanupDeleteErrorStops(t *testing.T) {
	f := newFakeCleaner(zones(3)...)
	f.fail["delete:zone-0002"] = []error{errDuplicate}
	got := wantCleanup(t, f, nil, 1, errDuplicate, "list:a1b2c3d4", "delete:zone-0001", "wait:zone-0001", "delete:zone-0002")
	if !strings.HasPrefix(got, "deleting zone zone-0002.dizzy.test. (id-zone-0002): ") {
		t.Errorf("Cleanup() = %q, want the zone named", got)
	}
}

// TestCleanupWaitForGoneFailureCountsTheAcceptedDelete asserts a wait that fails
// or runs out of time ends the cleanup, still counts the zone, and asks for no
// longer --timeout as a run does.
func TestCleanupWaitForGoneFailureCountsTheAcceptedDelete(t *testing.T) {
	f := newFakeCleaner(zones(3)...)
	f.fail["wait:zone-0002"] = []error{errPropagation}
	wantCleanup(t, f, nil, 2, designate.ErrPropagation,
		"list:a1b2c3d4", "delete:zone-0001", "wait:zone-0001", "delete:zone-0002", "wait:zone-0002")

	synctest.Test(t, func(t *testing.T) {
		f := newFakeCleaner(zones(1)...)
		f.onCall = func(ctx context.Context, op string) error {
			if op == "wait:zone-0001" {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		start := time.Now()
		got := wantCleanup(t, f, nil, 1, context.DeadlineExceeded, "list:a1b2c3d4", "delete:zone-0001", "wait:zone-0001")
		if time.Since(start) != time.Second || strings.Contains(got, "--timeout") {
			t.Errorf("Cleanup() = %q after %v, want the plain deadline after 1s", got, time.Since(start))
		}
	})
}

// TestCleanupConcurrency asserts up to concurrency zones are deleted at once.
func TestCleanupConcurrency(t *testing.T) {
	for concurrency, want := range map[int]time.Duration{1: 6 * time.Second, 4: 2 * time.Second} {
		synctest.Test(t, func(t *testing.T) {
			f := newFakeCleaner(zones(6)...)
			f.onCall = func(_ context.Context, op string) error {
				if strings.HasPrefix(op, "wait:") {
					time.Sleep(time.Second)
				}
				return nil
			}
			start := time.Now()
			if deleted, err := Cleanup(t.Context(), f, testRun, nil, concurrency, time.Minute); deleted != 6 || err != nil || time.Since(start) != want {
				t.Errorf("Cleanup() with %d workers = %d, %v after %v, want 6, nil after %v", concurrency, deleted, err, time.Since(start), want)
			}
			if left := slices.Collect(maps.Keys(f.live)); len(left) != 0 {
				t.Errorf("zones left: %q", left)
			}
		})
	}
}

func TestCleanupCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	f := newFakeCleaner(zones(3)...)
	f.onCall = func(ctx context.Context, op string) error {
		if op == "wait:zone-0001" {
			cancel()
		}
		return ctx.Err()
	}
	if deleted, err := Cleanup(ctx, f, testRun, nil, 1, time.Second); deleted != 1 || err != context.Canceled {
		t.Errorf("Cleanup() = %d, %v, want 1, context.Canceled", deleted, err)
	}
}
