// Package executor turns a Placement plan into real resource classes, traits,
// resource providers and allocations, and measures the candidate queries Nova
// depends on. It runs six strictly ordered stages: the classes and traits every
// provider refers to, the providers one tree level at a time, each provider's
// inventories, traits and aggregate, the candidate queries, one claim per
// consumer, and the in-place inventory updates. Independent work within a stage
// runs concurrently up to a configurable limit, and every operation has its own
// timeout.
//
// Placement refuses a write that carries a stale generation, so failures fall
// into three classes instead of the usual two. A transient failure is retried
// with exponential backoff. A generation conflict is retried the same way, but
// reads the generation again first, and one that loses every attempt is a
// measurement rather than a failure: Apply logs it and goes on. Anything else,
// a policy denial first of all, stops the run.
//
// The churn graph drives the single steps of the pipeline, so they are exported
// beside Apply.
package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/B42Labs/dizzy/internal/placement"
	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// retryBaseDelay, retryMaxDelay, and maxAttempts bound the per-operation retry
// of transient errors and of generation conflicts. They duplicate the other
// executors' policy rather than sharing it, since each package's WithRetry
// hardcodes its own service's classifiers.
const (
	retryBaseDelay = 250 * time.Millisecond
	retryMaxDelay  = 5 * time.Second
	maxAttempts    = 5
)

// errNoInventory marks the error of a StockProvider whose inventory write
// failed. Nothing can be claimed from such a provider, whereas one that only
// lacks its traits or its aggregate is used as it is.
var errNoInventory = errors.New("the provider has no inventory")

// Placement is the write and query surface the executor drives. It is the
// single ports-and-adapters seam to the cloud: *placement.Client satisfies it in
// production and a fake satisfies it in tests.
type Placement interface {
	CreateResourceClass(ctx context.Context, rc plan.ResourceClass) (resource.Resource, error)
	CreateTrait(ctx context.Context, tr plan.Trait) (resource.Resource, error)
	CreateProvider(ctx context.Context, pr plan.Provider) (placement.Provider, error)
	ProviderGeneration(ctx context.Context, providerID string) (int, error)
	SetInventories(ctx context.Context, providerID string, invs []plan.Inventory, generation int) (int, error)
	SetTraits(ctx context.Context, providerID string, traits []string, generation int) (int, error)
	JoinRunAggregate(ctx context.Context, providerID string, generation int) (int, error)
	QueryCandidates(ctx context.Context, q plan.CandidateQuery) (int, error)
	Claim(ctx context.Context, a plan.Allocation, generation *int) (resource.Resource, error)
	ConsumerGeneration(ctx context.Context, a plan.Allocation) (*int, error)
	UpdateInventoryTotal(ctx context.Context, providerID string, inv plan.Inventory, generation int) (int, error)
}

// The production *placement.Client must satisfy the seam.
var _ Placement = (*placement.Client)(nil)

// Result is the outcome of an apply: the custom resource classes, the traits,
// the providers in plan order, and the allocations that were created.
// Inventories and associations go with their provider and a query creates
// nothing, so none of them appears here.
type Result struct {
	Created []resource.Resource
}

// Apply creates everything the plan describes in six strictly ordered stages.
// Within a stage independent work runs concurrently up to concurrency, and
// opTimeout bounds each attempt of each operation.
//
// A write that loses every attempt to a generation conflict never fails the
// run. Apply logs a warning and goes on without what depends on it: a provider
// without its inventories takes part in no claim and no update, and a provider
// without its traits or its aggregate is used as it is. The first other error
// that retrying does not clear stops the run and is returned with the resources
// created so far; ctx cancellation returns ctx.Err().
func Apply(ctx context.Context, c Placement, p *plan.Plan, concurrency int, opTimeout time.Duration) (*Result, error) {
	result := &Result{}

	// Stage 1: the classes and traits the providers refer to.
	scaffold, err := Scaffold(ctx, c, p, concurrency, opTimeout)
	result.Created = scaffold
	if err != nil {
		return result, err
	}

	// Stage 2: the providers, one tree level at a time, since a child needs its
	// parent to exist.
	providers, err := createProviders(ctx, c, p, concurrency, opTimeout)
	for _, created := range providers {
		result.Created = appendCreated(result.Created, []resource.Resource{created.Resource})
	}
	if err != nil {
		return result, err
	}

	// Stage 3: stock each provider. A work item is a provider's index, so its
	// outcome lands beside its created counterpart.
	indices := make([]int, len(p.Providers))
	for i := range indices {
		indices[i] = i
	}
	empty, err := runStage(ctx, indices, concurrency, func(ctx context.Context, i int) (bool, error) {
		err := StockProvider(ctx, c, p.Providers[i], providers[i], opTimeout)
		return errors.Is(err, errNoInventory), tolerateConflict(err, placement.KindProvider, p.Providers[i].Name)
	})
	if err != nil {
		return result, err
	}
	unstocked := make(map[string]bool)
	for i, e := range empty {
		if e {
			unstocked[p.Providers[i].Name] = true
		}
	}

	// Stage 4: the candidate queries. None matching is a valid answer.
	if _, err := runStage(ctx, p.Queries, concurrency, func(ctx context.Context, q plan.CandidateQuery) (struct{}, error) {
		n, err := withResult(ctx, opTimeout, func(ctx context.Context) (int, error) { return c.QueryCandidates(ctx, q) })
		if err == nil {
			slog.Info("queried allocation candidates", "query", q.Name, "candidates", n)
		}
		return struct{}{}, err
	}); err != nil {
		return result, err
	}

	// Stage 5: one claim per consumer. A claim is all or nothing, so one that
	// names an unstocked provider is skipped whole.
	allocations, err := runStage(ctx, p.Allocations, concurrency, func(ctx context.Context, a plan.Allocation) (resource.Resource, error) {
		for _, cl := range a.Claims {
			if unstocked[cl.Provider] {
				slog.Warn("skipping a claim on a provider without inventory", "allocation", a.Name, "provider", cl.Provider)
				return resource.Resource{}, nil
			}
		}
		r, err := ClaimAllocation(ctx, c, a, opTimeout)
		return r, tolerateConflict(err, placement.KindAllocation, a.Name)
	})
	result.Created = appendCreated(result.Created, allocations)
	if err != nil {
		return result, err
	}

	// Stage 6: change the totals the plan marks, under the claims.
	_, err = runStage(ctx, indices, concurrency, func(ctx context.Context, i int) (struct{}, error) {
		pr := p.Providers[i]
		if unstocked[pr.Name] {
			return struct{}{}, nil
		}
		return struct{}{}, tolerateConflict(UpdateInventories(ctx, c, pr, providers[i].ID, opTimeout), placement.KindInventory, pr.Name)
	})
	return result, err
}

// Scaffold creates the resource classes and then the traits of the plan and
// returns what it created, also when it fails partway. A class the client maps
// to a standard one is not created and left out.
func Scaffold(ctx context.Context, c Placement, p *plan.Plan, concurrency int, opTimeout time.Duration) ([]resource.Resource, error) {
	classes, err := runStage(ctx, p.ResourceClasses, concurrency, func(ctx context.Context, rc plan.ResourceClass) (resource.Resource, error) {
		return create(ctx, opTimeout, func(ctx context.Context) (resource.Resource, error) { return c.CreateResourceClass(ctx, rc) })
	})
	created := appendCreated(nil, classes)
	if err != nil {
		return created, err
	}
	traits, err := runStage(ctx, p.Traits, concurrency, func(ctx context.Context, tr plan.Trait) (resource.Resource, error) {
		return create(ctx, opTimeout, func(ctx context.Context) (resource.Resource, error) { return c.CreateTrait(ctx, tr) })
	})
	return appendCreated(created, traits), err
}

// createProviders creates the plan's providers level by level and returns them
// in plan order, with the zero Provider for one that was not created.
func createProviders(ctx context.Context, c Placement, p *plan.Plan, concurrency int, opTimeout time.Duration) ([]placement.Provider, error) {
	var levels [][]int
	for i, depth := range p.Depths() {
		for len(levels) < depth {
			levels = append(levels, nil)
		}
		levels[depth-1] = append(levels[depth-1], i)
	}

	providers := make([]placement.Provider, len(p.Providers))
	for _, level := range levels {
		if _, err := runStage(ctx, level, concurrency, func(ctx context.Context, i int) (_ struct{}, err error) {
			providers[i], err = CreateProvider(ctx, c, p.Providers[i], opTimeout)
			return struct{}{}, err
		}); err != nil {
			return providers, err
		}
	}
	return providers, nil
}

// CreateProvider creates one provider, retrying transient errors. Its parent
// must exist.
func CreateProvider(ctx context.Context, c Placement, pr plan.Provider, opTimeout time.Duration) (placement.Provider, error) {
	created, err := withResult(ctx, opTimeout, func(ctx context.Context) (placement.Provider, error) { return c.CreateProvider(ctx, pr) })
	if err != nil {
		return placement.Provider{}, err
	}
	logCreated(created.Resource)
	return created, nil
}

// StockProvider sets the inventories and the traits of a created provider and
// joins it to the run's aggregate. The three writes run one after another, each
// with the generation the one before returned, since every write bumps it. A
// provider without planned traits skips that write.
func StockProvider(ctx context.Context, c Placement, pr plan.Provider, created placement.Provider, opTimeout time.Duration) error {
	w := &providerWriter{c: c, id: created.ID, generation: created.Generation, opTimeout: opTimeout}
	if err := w.write(ctx, func(ctx context.Context, generation int) (int, error) {
		return c.SetInventories(ctx, created.ID, pr.Inventories, generation)
	}); err != nil {
		return fmt.Errorf("%w: %w", errNoInventory, err)
	}
	if len(pr.Traits) > 0 {
		if err := w.write(ctx, func(ctx context.Context, generation int) (int, error) {
			return c.SetTraits(ctx, created.ID, pr.Traits, generation)
		}); err != nil {
			return err
		}
	}
	return w.write(ctx, func(ctx context.Context, generation int) (int, error) {
		return c.JoinRunAggregate(ctx, created.ID, generation)
	})
}

// UpdateInventories changes the inventory totals the plan marks on one
// provider, in plan order. It reads the generation first, since every claim on
// the provider bumped it. A provider without planned updates takes no request.
func UpdateInventories(ctx context.Context, c Placement, pr plan.Provider, providerID string, opTimeout time.Duration) error {
	updates := pr.Updates()
	if len(updates) == 0 {
		return nil
	}
	generation, err := withResult(ctx, opTimeout, func(ctx context.Context) (int, error) { return c.ProviderGeneration(ctx, providerID) })
	if err != nil {
		return err
	}
	w := &providerWriter{c: c, id: providerID, generation: generation, opTimeout: opTimeout}
	for _, inv := range updates {
		if err := w.write(ctx, func(ctx context.Context, generation int) (int, error) {
			return c.UpdateInventoryTotal(ctx, providerID, inv, generation)
		}); err != nil {
			return err
		}
	}
	return nil
}

// ClaimAllocation claims everything one consumer asks for. The first attempt
// carries no generation, as Placement wants for a new consumer. The write
// replaces the consumer's whole set, so resending one that already landed is
// harmless. A consumer with a generation holds allocations, and under its
// derived UUID they can only be these, so a claim whose answer was lost counts
// as made even when every resend loses to a generation conflict.
func ClaimAllocation(ctx context.Context, c Placement, a plan.Allocation, opTimeout time.Duration) (resource.Resource, error) {
	var res resource.Resource
	var landed bool
	err := WithGeneration(ctx, opTimeout, nil,
		func(ctx context.Context) (*int, error) {
			generation, err := c.ConsumerGeneration(ctx, a)
			landed = generation != nil
			return generation, err
		},
		func(ctx context.Context, generation *int) (err error) {
			res, err = c.Claim(ctx, a, generation)
			return err
		})
	if err != nil && (!landed || !placement.IsGenerationConflict(err)) {
		return resource.Resource{}, err
	}
	logCreated(res)
	return res, nil
}

// providerWriter issues writes to one provider one after another, carrying the
// generation from each to the next.
type providerWriter struct {
	c          Placement
	id         string
	generation int
	opTimeout  time.Duration
}

// write runs one write with the current generation and keeps the one it
// returns.
func (w *providerWriter) write(ctx context.Context, fn func(context.Context, int) (int, error)) error {
	return WithGeneration(ctx, w.opTimeout, w.generation,
		func(ctx context.Context) (int, error) { return w.c.ProviderGeneration(ctx, w.id) },
		func(ctx context.Context, generation int) error {
			next, err := fn(ctx, generation)
			if err == nil {
				w.generation = next
			}
			return err
		})
}

// tolerateConflict turns the error of an operation that lost every attempt to a
// generation conflict into a warning that names the resource, and returns any
// other error unchanged.
func tolerateConflict(err error, kind resource.Kind, logical string) error {
	if !placement.IsGenerationConflict(err) {
		return err
	}
	slog.Warn("generation conflict on every attempt; going on without this write", "kind", string(kind), "logical", logical, "error", err)
	return nil
}

// create runs one create, retrying transient errors, and logs what it created.
func create(ctx context.Context, opTimeout time.Duration, fn func(context.Context) (resource.Resource, error)) (resource.Resource, error) {
	r, err := withResult(ctx, opTimeout, fn)
	if err == nil && r.ID != "" {
		logCreated(r)
	}
	return r, err
}

// logCreated logs one created resource, the per-resource progress line every
// stage emits.
func logCreated(r resource.Resource) {
	slog.Info("created resource", "kind", r.Kind, "logical", r.Logical, "id", r.ID)
}

// appendCreated appends the populated resources from a stage to dst, skipping
// the zero Resource{} slots (identified by an empty ID) of items that failed,
// were never dispatched, or created nothing. It keeps the run record honest
// about what actually exists when a stage fails partway.
func appendCreated(dst, stageRes []resource.Resource) []resource.Resource {
	for _, r := range stageRes {
		if r.ID != "" {
			dst = append(dst, r)
		}
	}
	return dst
}

// runStage runs work over items using a fixed pool of at most concurrency workers
// reading from a job channel: a bounded pool rather than one goroutine per item,
// so a large plan cannot exhaust resources. Results are returned in item order
// (populated even for a failing item, so a caller can record what already
// exists). The first error cancels the stage, stops dispatching, and is returned,
// with a policy denial taking priority and a parent-context cancellation reported
// as ctx.Err().
func runStage[T, R any](ctx context.Context, items []T, concurrency int, work func(context.Context, T) (R, error)) ([]R, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	stageCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	workers := min(max(concurrency, 1), len(items))
	results := make([]R, len(items))
	errs := make([]error, len(items))
	jobs := make(chan int)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range jobs {
				res, err := work(stageCtx, items[i])
				results[i] = res
				if err != nil {
					errs[i] = err
					cancel()
				}
			}
		})
	}

dispatch:
	for i := range items {
		select {
		case jobs <- i:
		case <-stageCtx.Done():
			break dispatch
		}
	}
	close(jobs)
	wg.Wait()

	for _, err := range errs {
		if errors.Is(err, placement.ErrForbidden) {
			return results, err
		}
	}
	if err := ctx.Err(); err != nil {
		return results, err
	}
	// Prefer a real failure over the context.Canceled that in-flight siblings
	// return once the first error triggers cancel(); otherwise the root cause is
	// masked by an arbitrary cancelled sibling.
	var canceled error
	for _, err := range errs {
		switch {
		case err == nil:
			continue
		case errors.Is(err, context.Canceled):
			canceled = err
		default:
			return results, err
		}
	}
	return results, canceled
}

// WithRetry runs fn, bounding each attempt with opTimeout, and retries transient
// errors with exponential backoff up to maxAttempts. It returns immediately on
// success and on any other error, a generation conflict included: resending the
// same body would only fail again. Backoff sleeps honor the parent context. It
// is exported, as the other executors' WithRetry is, so a caller outside the
// apply path can drive Placement calls through the same policy.
func WithRetry(ctx context.Context, opTimeout time.Duration, fn func(context.Context) error) error {
	return retry(ctx, opTimeout, placement.IsRetryable, fn)
}

// WithGeneration runs write with gen, sharing the attempts and the backoff of
// WithRetry. After a generation conflict, and after any failure that leaves open
// whether the write landed (a transient error, or an attempt that timed out),
// the next attempt first calls read and passes write the generation read
// returns. opTimeout bounds one attempt, the read and the write together. After
// the last conflict it returns an error that wraps
// placement.ErrGenerationConflict.
func WithGeneration[G any](ctx context.Context, opTimeout time.Duration, gen G, read func(context.Context) (G, error), write func(context.Context, G) error) error {
	stale := false
	return retry(ctx, opTimeout, func(err error) bool {
		return placement.IsGenerationConflict(err) || placement.IsRetryable(err) || errors.Is(err, context.DeadlineExceeded)
	}, func(ctx context.Context) error {
		if stale {
			var err error
			if gen, err = read(ctx); err != nil {
				return err
			}
		}
		stale = true
		return write(ctx, gen)
	})
}

// withResult runs fn through WithRetry and returns its result.
func withResult[T any](ctx context.Context, opTimeout time.Duration, fn func(context.Context) (T, error)) (T, error) {
	var res T
	err := WithRetry(ctx, opTimeout, func(ctx context.Context) (err error) {
		res, err = fn(ctx)
		return err
	})
	return res, err
}

// retry runs fn up to maxAttempts times, as long as again accepts its error,
// bounding each attempt with opTimeout and sleeping an exponential backoff
// between two attempts that ends early when ctx does. Once ctx is done no
// attempt starts, but one that is under way runs to its end: Placement completes
// a request whose client has gone, and a create that lands after the teardown
// listed the providers would stay behind unseen.
func retry(ctx context.Context, opTimeout time.Duration, again func(error) bool, fn func(context.Context) error) error {
	backoff := retryBaseDelay
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), opTimeout)
		err := fn(opCtx)
		cancel()
		if err == nil || !again(err) || attempt == maxAttempts {
			return err
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return ctx.Err()
		}
		backoff = min(2*backoff, retryMaxDelay)
	}
}
