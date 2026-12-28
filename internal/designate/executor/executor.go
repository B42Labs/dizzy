// Package executor turns a Designate plan into real zones and recordsets. It
// runs three strictly ordered stages (create the zones, create their recordsets,
// send the planned updates) with transient failures retried with exponential
// backoff, quota errors failing fast, and per-operation timeouts. Designate
// answers a write before the nameservers have it, so every stage waits for what
// it wrote to become ACTIVE. The recordset and the update stage hold all writes
// to one zone in one work item, because one wait then covers them all; different
// zones proceed concurrently up to a configurable limit. A recordset the plan
// marks for a lookup is then asked for on the nameservers. The created resources
// and the timing the Designate wrappers record are the hand-off surface a later
// run record and cleanup consume.
package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/B42Labs/dizzy/internal/designate"
	"github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// retryBaseDelay, retryMaxDelay, and maxAttempts bound the per-operation retry
// of transient errors. They duplicate the other executors' policy rather than
// sharing it: each package's WithRetry hardcodes its own service's classifiers,
// and this one uses the designate classifiers.
const (
	retryBaseDelay = 250 * time.Millisecond
	retryMaxDelay  = 5 * time.Second
	maxAttempts    = 5
)

// Designate is the write, wait, and lookup surface the executor drives. It is the
// single ports-and-adapters seam to the cloud: *designate.Client satisfies it in
// production and a fake satisfies it in tests.
type Designate interface {
	CreateZone(ctx context.Context, z plan.Zone, suffix string) (resource.Resource, error)
	WaitForZone(ctx context.Context, r resource.Resource) error
	CreateRecordset(ctx context.Context, rs plan.Recordset, zoneID, suffix string) (resource.Resource, error)
	UpdateRecordset(ctx context.Context, r resource.Resource, zoneID string, want plan.Recordset) error
	WaitForRecordsets(ctx context.Context, zoneID string, writes []designate.Write) ([]time.Time, error)
	LookupRecordset(ctx context.Context, r resource.Resource, zoneID string, want plan.Recordset, active time.Time) error
}

// The production *designate.Client must satisfy the seam.
var _ Designate = (*designate.Client)(nil)

// Result is the outcome of an apply: every resource that was created, the zones
// first and then the recordsets in the order of their zones.
type Result struct {
	Created []resource.Resource
}

// Apply creates the plan's zones, creates its recordsets, and sends its updates
// in three strictly ordered stages. The zone stage runs one work item per zone,
// the other two one per zone that has recordsets or updates; such an item sends
// its writes one after another, waits once for all of them, and looks up the
// marked ones. Up to concurrency work items run at once. Designate accepts
// concurrent writes to one zone, so the grouping serves the shared wait and is no
// lock.
//
// The lookups of one zone run beside each other, because one after another they
// would add their own waiting to the delay they measure. That pool is its own, up
// to concurrency per work item, so as many as concurrency squared can run at once.
//
// Every write and every lookup is retried on transient errors, and opTimeout
// bounds each attempt and each wait on its own. The first quota error, or any
// non-retryable error, stops the run and is returned along with the resources
// created so far; ctx cancellation returns ctx.Err().
func Apply(ctx context.Context, c Designate, p *plan.Plan, concurrency int, opTimeout time.Duration) (*Result, error) {
	e := &applier{c: c, concurrency: concurrency, opTimeout: opTimeout}
	result := &Result{}

	// Stage 1: zones.
	zones, err := runStage(ctx, p.Zones, concurrency, func(ctx context.Context, z plan.Zone) (resource.Resource, error) {
		return e.provisionZone(ctx, z, p.ZoneSuffix)
	})
	for _, z := range zones {
		// A zone that failed or was never dispatched leaves an empty slot.
		if z.ID != "" {
			result.Created = append(result.Created, z)
		}
	}
	if err != nil {
		return result, err
	}

	// Stage 2: recordsets.
	written, err := runStage(ctx, groupByZone(zones, p.Recordsets), concurrency, func(ctx context.Context, g zoneGroup) ([]resource.Resource, error) {
		return e.writeZone(ctx, g, "created resource", func(ctx context.Context, rs plan.Recordset) (resource.Resource, error) {
			return e.c.CreateRecordset(ctx, rs, g.zone.ID, p.ZoneSuffix)
		})
	})
	recordsets := make(map[string]resource.Resource, len(p.Recordsets))
	for _, rs := range written {
		result.Created = append(result.Created, rs...)
		for _, r := range rs {
			recordsets[r.Logical] = r
		}
	}
	if err != nil {
		return result, err
	}

	// Stage 3: updates.
	var updated []plan.Recordset
	for _, rs := range p.Recordsets {
		if rs.Update != nil {
			updated = append(updated, rs.Updated())
		}
	}
	_, err = runStage(ctx, groupByZone(zones, updated), concurrency, func(ctx context.Context, g zoneGroup) ([]resource.Resource, error) {
		return e.writeZone(ctx, g, "updated resource", func(ctx context.Context, want plan.Recordset) (resource.Resource, error) {
			r := recordsets[want.Name]
			return r, e.c.UpdateRecordset(ctx, r, g.zone.ID, want)
		})
	})
	return result, err
}

// applier carries the apply-wide configuration shared by the stage helpers.
type applier struct {
	c           Designate
	concurrency int
	opTimeout   time.Duration
}

// provisionZone creates a zone (retrying transient errors) and waits for it to
// become ACTIVE. It returns the created zone even when the wait fails, so a zone
// that exists is still recorded for cleanup.
func (e *applier) provisionZone(ctx context.Context, z plan.Zone, suffix string) (resource.Resource, error) {
	r, err := e.write(ctx, "created resource", func(ctx context.Context) (resource.Resource, error) {
		return e.c.CreateZone(ctx, z, suffix)
	})
	if err != nil {
		return r, err
	}
	return r, e.wait(ctx, r, func(ctx context.Context) error { return e.c.WaitForZone(ctx, r) })
}

// zoneGroup is one work item of the recordset or the update stage: the
// recordsets of one created zone as the stage writes them, in plan order.
type zoneGroup struct {
	zone       resource.Resource
	recordsets []plan.Recordset
}

// groupByZone buckets recordsets by their zone, in the order of zones and
// without those that have none.
func groupByZone(zones []resource.Resource, recordsets []plan.Recordset) []zoneGroup {
	byZone := make(map[string][]plan.Recordset, len(zones))
	for _, rs := range recordsets {
		byZone[rs.Zone] = append(byZone[rs.Zone], rs)
	}
	var groups []zoneGroup
	for _, z := range zones {
		if rs := byZone[z.Logical]; len(rs) > 0 {
			groups = append(groups, zoneGroup{zone: z, recordsets: rs})
		}
	}
	return groups
}

// writeZone sends the writes of one work item one after another through send
// (retrying transient errors), logging done for each, waits once until all of
// them are ACTIVE, and looks up the marked ones. It stops at the first error and
// returns the recordsets it wrote before that.
func (e *applier) writeZone(ctx context.Context, g zoneGroup, done string, send func(context.Context, plan.Recordset) (resource.Resource, error)) ([]resource.Resource, error) {
	var (
		written []resource.Resource
		writes  []designate.Write
		marked  []int // the recordsets to look up
	)
	for i, rs := range g.recordsets {
		r, err := e.write(ctx, done, func(ctx context.Context) (resource.Resource, error) { return send(ctx, rs) })
		if err != nil {
			return written, err
		}
		written = append(written, r)
		writes = append(writes, designate.Write{Recordset: r, Answered: time.Now()})
		if rs.Lookup {
			marked = append(marked, i)
		}
	}
	var active []time.Time
	err := e.wait(ctx, g.zone, func(ctx context.Context) error {
		var err error
		active, err = e.c.WaitForRecordsets(ctx, g.zone.ID, writes)
		return err
	})
	if err != nil {
		return written, err
	}
	_, err = runStage(ctx, marked, e.concurrency, func(ctx context.Context, i int) (struct{}, error) {
		return struct{}{}, WithRetry(ctx, e.opTimeout, func(ctx context.Context) error {
			return e.c.LookupRecordset(ctx, written[i], g.zone.ID, g.recordsets[i], active[i])
		})
	})
	return written, err
}

// write runs one write through the retry policy, logs done for it, and returns
// the resource it wrote, or the zero Resource when it failed.
func (e *applier) write(ctx context.Context, done string, send func(context.Context) (resource.Resource, error)) (resource.Resource, error) {
	var r resource.Resource
	err := WithRetry(ctx, e.opTimeout, func(ctx context.Context) error {
		var err error
		r, err = send(ctx)
		return err
	})
	if err != nil {
		return resource.Resource{}, err
	}
	slog.Info(done, "kind", r.Kind, "logical", r.Logical, "id", r.ID)
	return r, nil
}

// wait bounds one wait on zone or its recordsets with opTimeout. Every error is
// fatal, a missed deadline included: a run whose zones never reach the
// nameservers has not done what it was asked for. That error names --timeout,
// because Designate itself takes minutes to give up on a nameserver. A parent
// cancellation returns ctx.Err().
func (e *applier) wait(ctx context.Context, zone resource.Resource, until func(context.Context) error) error {
	waitCtx, cancel := context.WithTimeout(ctx, e.opTimeout)
	defer cancel()
	err := until(waitCtx)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	err = fmt.Errorf("zone %q: %w", zone.Logical, err)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w; raise --timeout; Designate reports an unreachable nameserver only after 2.5 to 4.5 minutes, so use --timeout 5m to see its own ERROR", err)
	}
	return err
}

// runStage runs work over items using a fixed pool of at most concurrency
// workers reading from a job channel, rather than one goroutine per item, so a
// large plan cannot exhaust resources. Results are returned in item order
// (populated even for a failing item, so a caller can record what already
// exists). The first error cancels the stage, stops dispatching, and is
// returned, with a quota error taking priority and a parent-context cancellation
// reported as ctx.Err().
func runStage[T, R any](ctx context.Context, items []T, concurrency int, work func(context.Context, T) (R, error)) ([]R, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	stageCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make([]R, len(items))
	errs := make([]error, len(items))
	jobs := make(chan int)

	var wg sync.WaitGroup
	for range min(max(concurrency, 1), len(items)) {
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
		if errors.Is(err, designate.ErrQuota) {
			return results, err
		}
	}
	if err := ctx.Err(); err != nil {
		return results, err
	}
	// Prefer a real failure over the context.Canceled that in-flight siblings
	// return once the first error triggers cancel(); otherwise the root cause
	// is masked by an arbitrary cancelled sibling.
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
// success and on any non-retryable error, a quota rejection, a propagation
// failure, and a failed lookup included. It starts no attempt once ctx is done,
// and backoff sleeps honor it too. It is exported so the churn graph and the
// commands run their operations through the same backoff policy the apply path
// uses.
func WithRetry(ctx context.Context, opTimeout time.Duration, fn func(context.Context) error) error {
	backoff := retryBaseDelay
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		opCtx, cancel := context.WithTimeout(ctx, opTimeout)
		err := fn(opCtx)
		cancel()
		if err == nil || attempt == maxAttempts || !designate.IsRetryable(err) {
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
