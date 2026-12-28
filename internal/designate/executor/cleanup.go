package executor

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/B42Labs/dizzy/internal/designate"
	"github.com/B42Labs/dizzy/internal/resource"
)

// Cleaner is the identity-scoped teardown surface Cleanup drives: discover a
// run's zones by their name and stamp, delete one, and wait for it to be gone.
// Like Designate it is the single ports-and-adapters seam to the cloud;
// *designate.Client satisfies it in production and a fake satisfies it in tests.
type Cleaner interface {
	ListZonesByRun(ctx context.Context, runID string) ([]resource.Resource, error)
	DeleteZone(ctx context.Context, r resource.Resource) error
	WaitForZoneGone(ctx context.Context, r resource.Resource) error
}

// The production *designate.Client must satisfy the seam.
var _ Cleaner = (*designate.Client)(nil)

// Cleanup deletes every zone a run created, strictly by run identity, and
// returns the number deleted. The zones are discovered by the run's name prefix
// and stamp and unioned (deduplicated by ID) with the run record's zones as a
// belt-and-suspenders handle, so it never touches a zone the tool did not create
// and still reclaims one whose stamp is gone. Deleting a zone removes its
// recordsets, so the recorded ones are ignored and not counted.
//
// The deletes run through runStage, up to concurrency at once, and each accepted
// one is waited on until the zone is gone, because until then it holds its name
// and counts against the quota. Every call goes through WithRetry, and opTimeout
// bounds each attempt and each wait. An already-gone zone (a 404) counts as
// success and is not counted, which makes a second cleanup a no-op. A listing
// error is returned with a count of 0 before any delete; the first other error
// stops the cleanup and is returned with the count deleted so far, which
// includes a zone whose delete was accepted but whose wait failed.
//
// A run id that is not 8 lowercase hex characters is refused before any request:
// it is the identity the discovery is scoped by.
func Cleanup(ctx context.Context, c Cleaner, runID string, recorded []resource.Resource, concurrency int, opTimeout time.Duration) (int, error) {
	if !designate.ValidRunID(runID) {
		return 0, fmt.Errorf("cleanup: invalid run id %q: want 8 lowercase hex characters", runID)
	}
	var targets []resource.Resource
	err := WithRetry(ctx, opTimeout, func(ctx context.Context) error {
		var err error
		targets, err = c.ListZonesByRun(ctx, runID)
		return err
	})
	if err != nil {
		return 0, err
	}
	for _, r := range recorded {
		if r.Kind == designate.KindZone && r.ID != "" &&
			!slices.ContainsFunc(targets, func(t resource.Resource) bool { return t.ID == r.ID }) {
			targets = append(targets, r)
		}
	}

	accepted, err := runStage(ctx, targets, concurrency, func(ctx context.Context, r resource.Resource) (bool, error) {
		return deleteZone(ctx, c, r, opTimeout)
	})
	var deleted int
	for _, ok := range accepted {
		if ok {
			deleted++
		}
	}
	return deleted, err
}

// deleteZone deletes the zone r and waits until it is gone. It returns whether
// the delete was accepted (false for a 404, a no-op success) and any non-404
// error.
func deleteZone(ctx context.Context, c Cleaner, r resource.Resource, opTimeout time.Duration) (bool, error) {
	slog.Info("deleting resource", "kind", r.Kind, "id", r.ID)
	err := WithRetry(ctx, opTimeout, func(ctx context.Context) error { return c.DeleteZone(ctx, r) })
	if designate.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("deleting zone %s (%s): %w", r.Name, r.ID, err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	return true, c.WaitForZoneGone(waitCtx, r)
}
