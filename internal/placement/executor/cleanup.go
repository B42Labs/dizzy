package executor

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/B42Labs/dizzy/internal/placement"
	"github.com/B42Labs/dizzy/internal/resource"
)

// Cleaner is the identity-scoped teardown surface Cleanup drives: discover a
// run's providers, the consumers on them, its traits and its classes, and
// delete one. A provider is a run's own only when its name and its UUID both say
// so, a consumer only when its type is placement.ConsumerType, and a trait or
// class only when its name has the exact form dizzy gives it. Like Placement it
// is the single ports-and-adapters seam to the cloud; *placement.Client
// satisfies it in production and a fake satisfies it in tests.
type Cleaner interface {
	ListProvidersByRun(ctx context.Context, runID string) ([]placement.Provider, error)
	ListProvidersByAggregate(ctx context.Context, runID string) ([]placement.Provider, error)
	ListConsumers(ctx context.Context, providerID string) ([]resource.Resource, error)
	ListTraitsByRun(ctx context.Context, runID string) ([]resource.Resource, error)
	ListResourceClassesByRun(ctx context.Context, runID string) ([]resource.Resource, error)
	Delete(ctx context.Context, r resource.Resource) error
}

// The production *placement.Client must satisfy the seam.
var _ Cleaner = (*placement.Client)(nil)

// Cleanup deletes every resource a run created, strictly by run identity,
// returning the number deleted. It works in dependency order, since Placement
// refuses to delete a provider with children or allocations, and a trait or a
// class a provider uses: allocations first, then the providers from the deepest
// tree level up, then traits, then classes. Inventories and the trait and
// aggregate associations go with their provider and are not counted.
//
// The recorded allocations whose id is the one derived for the run go first,
// so with a complete record each provider answers its consumer listing with
// nothing left to read. The recorded providers, traits and classes are not
// needed, since the three listings are complete on their own.
//
// The provider listing reads every provider of the cloud. When it fails, the
// members of the run's aggregate stand in for it. A provider whose run died
// before it joined is not among them, so Cleanup then stops after the providers,
// leaves the traits and classes, and returns the listing error.
//
// Each batch of deletions runs through the same bounded worker pool Apply uses
// (up to concurrency workers), and every call is retried on a transient error
// with opTimeout per attempt. An already-gone resource (a 404) counts as success
// and is not counted, so running Cleanup twice is a no-op. The first other
// delete error stops the cleanup and is returned with the count deleted so far.
//
// An invalid runID is refused before any listing or deletion, so a teardown can
// never widen to another run or to objects the tool did not create.
func Cleanup(ctx context.Context, c Cleaner, runID string, recorded []resource.Resource, concurrency int, opTimeout time.Duration) (int, error) {
	if !placement.ValidRunID(runID) {
		return 0, fmt.Errorf("cleanup: invalid run id %q: want 8 lowercase hex characters", runID)
	}

	list := func(fn func(context.Context, string) ([]placement.Provider, error)) ([]placement.Provider, error) {
		return withResult(ctx, opTimeout, func(ctx context.Context) ([]placement.Provider, error) { return fn(ctx, runID) })
	}
	providers, listErr := list(c.ListProvidersByRun)
	if listErr != nil {
		slog.Warn("listing all providers failed; cleaning up the members of the run's aggregate instead", "run_id", runID, "error", listErr)
		var err error
		if providers, err = list(c.ListProvidersByAggregate); err != nil {
			return 0, fmt.Errorf("%w (and by aggregate: %w)", listErr, err)
		}
	}

	deleted, err := deleteProviders(ctx, c, runID, providers, recorded, concurrency, opTimeout)
	switch {
	case listErr != nil && err != nil:
		return deleted, fmt.Errorf("%w (after %w)", err, listErr)
	case listErr != nil:
		return deleted, fmt.Errorf("a provider outside the run's aggregate, and the run's traits and classes, may remain: %w", listErr)
	case err != nil:
		return deleted, err
	}

	for _, fn := range []func(context.Context, string) ([]resource.Resource, error){c.ListTraitsByRun, c.ListResourceClassesByRun} {
		found, err := withResult(ctx, opTimeout, func(ctx context.Context) ([]resource.Resource, error) { return fn(ctx, runID) })
		if err != nil {
			return deleted, err
		}
		n, err := deleteAll(ctx, c, found, concurrency, opTimeout)
		deleted += n
		if err != nil {
			return deleted, err
		}
	}
	return deleted, nil
}

// deleteProviders deletes the run's allocations, the recorded ones first and
// then whatever the providers still list, and then the providers, deepest level
// first.
func deleteProviders(ctx context.Context, c Cleaner, runID string, providers []placement.Provider, recorded []resource.Resource, concurrency int, opTimeout time.Duration) (int, error) {
	var own []resource.Resource
	for _, r := range recorded {
		if r.Kind == placement.KindAllocation && r.ID == placement.ConsumerID(runID, r.Logical) {
			own = append(own, r)
		}
	}
	deleted, err := deleteAll(ctx, c, own, concurrency, opTimeout)
	if err != nil {
		return deleted, err
	}

	left, err := runStage(ctx, providers, concurrency, func(ctx context.Context, p placement.Provider) ([]resource.Resource, error) {
		consumers, err := withResult(ctx, opTimeout, func(ctx context.Context) ([]resource.Resource, error) { return c.ListConsumers(ctx, p.ID) })
		if placement.IsNotFound(err) {
			return nil, nil // the provider is gone, and its allocations with it
		}
		return consumers, err
	})
	if err != nil {
		return deleted, err
	}

	for _, batch := range append([][]resource.Resource{union(left...)}, deepestFirst(providers)...) {
		n, err := deleteAll(ctx, c, batch, concurrency, opTimeout)
		deleted += n
		if err != nil {
			return deleted, err
		}
	}
	return deleted, nil
}

// deepestFirst groups providers by their depth in the tree, deepest group first.
func deepestFirst(providers []placement.Provider) [][]resource.Resource {
	parents := make(map[string]string, len(providers))
	for _, p := range providers {
		parents[p.ID] = p.ParentID
	}
	levels := make([][]resource.Resource, len(providers))
	for _, p := range providers {
		// A tree is no deeper than the number of its members, which also ends the
		// walk should the listing ever contain a cycle.
		depth := 0
		for id := p.ParentID; depth < len(providers)-1; depth++ {
			parent, ok := parents[id]
			if !ok {
				break
			}
			id = parent
		}
		level := len(levels) - 1 - depth
		levels[level] = append(levels[level], p.Resource)
	}
	return levels
}

// deleteAll deletes targets concurrently through runStage, up to concurrency at
// a time, and returns the number actually deleted. The first non-404 error
// cancels the stage and is returned.
func deleteAll(ctx context.Context, c Cleaner, targets []resource.Resource, concurrency int, opTimeout time.Duration) (int, error) {
	gone, err := runStage(ctx, targets, concurrency, func(ctx context.Context, r resource.Resource) (bool, error) {
		slog.Info("deleting resource", "kind", r.Kind, "id", r.ID)
		err := WithRetry(ctx, opTimeout, func(ctx context.Context) error { return c.Delete(ctx, r) })
		if placement.IsNotFound(err) {
			return false, nil
		}
		return err == nil, err
	})
	var deleted int
	for _, g := range gone {
		if g {
			deleted++
		}
	}
	return deleted, err
}

// union concatenates the resource lists, deduplicating by id, so a consumer
// with allocations on several providers is deleted once.
func union(lists ...[]resource.Resource) []resource.Resource {
	seen := make(map[string]bool)
	var out []resource.Resource
	for _, list := range lists {
		for _, r := range list {
			if !seen[r.ID] {
				seen[r.ID] = true
				out = append(out, r)
			}
		}
	}
	return out
}
