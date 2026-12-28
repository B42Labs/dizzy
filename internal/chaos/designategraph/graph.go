// Package designategraph builds the Designate churn graph the service-neutral
// chaos engine schedules. It maps a Designate plan onto engine nodes: a zone node
// per planned zone and a recordset node per planned recordset, parented on its
// zone. The propagation is folded into each operation: a create or an update
// completes only when Designate reports it ACTIVE on the nameservers and, for a
// recordset marked for a lookup, when those serve it, and a delete only when the
// name is free again. Designate accepts concurrent writes to one zone, so no gate
// serializes them. Keeping the Designate coupling here leaves the chaos engine
// free of any service-specific import.
package designategraph

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/B42Labs/dizzy/internal/chaos"
	"github.com/B42Labs/dizzy/internal/designate"
	designateexec "github.com/B42Labs/dizzy/internal/designate/executor"
	"github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// Designate is the write, wait, and lookup surface the chaos engine drives
// through the nodes this package builds. It is the consumer-defined
// ports-and-adapters seam to the cloud: *designate.Client satisfies it in
// production and a fake satisfies it in tests. Unlike the apply executor's it
// waits for one recordset at a time, since the churn writes them one by one.
type Designate interface {
	CreateZone(ctx context.Context, z plan.Zone, suffix string) (resource.Resource, error)
	WaitForZone(ctx context.Context, r resource.Resource) error
	DeleteZone(ctx context.Context, r resource.Resource) error
	WaitForZoneGone(ctx context.Context, r resource.Resource) error
	CreateRecordset(ctx context.Context, rs plan.Recordset, zoneID, suffix string) (resource.Resource, error)
	UpdateRecordset(ctx context.Context, r resource.Resource, zoneID string, want plan.Recordset) error
	WaitForRecordset(ctx context.Context, r resource.Resource, zoneID string) error
	DeleteRecordset(ctx context.Context, r resource.Resource, zoneID string) error
	WaitForRecordsetGone(ctx context.Context, r resource.Resource, zoneID string) error
	LookupRecordset(ctx context.Context, r resource.Resource, zoneID string, want plan.Recordset, active time.Time) error
}

// The production *designate.Client must satisfy the seam.
var _ Designate = (*designate.Client)(nil)

// Build turns a Designate plan into the churn graph: the zone nodes in plan
// order, then the recordset nodes, each parented on its zone so the engine never
// writes to an absent zone nor deletes one with live recordsets. A recordset with
// a planned update is mutable: the engine may give it the planned TTL and records
// at most once per lifetime. Every write and every lookup runs through the
// designate executor's retry policy, and opTimeout bounds each attempt and each
// wait.
//
// A create whose wait or lookup fails returns its resource with the error, so the
// engine records a failed operation but keeps the resource deletable and in the
// run record. The plan is validated first so a dangling zone reference fails
// loudly instead of yielding a node that can never be created.
func Build(p *plan.Plan, c Designate, opTimeout time.Duration) ([]chaos.Node, error) {
	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("invalid plan: %w", err)
	}
	g := graph{c: c, opTimeout: opTimeout}

	var nodes []chaos.Node
	for _, z := range p.Zones {
		nodes = append(nodes, chaos.Node{
			Key: z.Name, Kind: designate.KindZone,
			Create: func(ctx context.Context, _ map[string]string) (resource.Resource, error) {
				r, err := g.create(ctx, func(ctx context.Context) (resource.Resource, error) { return c.CreateZone(ctx, z, p.ZoneSuffix) })
				if err != nil {
					return r, err
				}
				return r, g.wait(ctx, func(ctx context.Context) error { return c.WaitForZone(ctx, r) })
			},
			Delete: func(ctx context.Context, _ map[string]string, r resource.Resource) error {
				return g.deleteGone(ctx,
					func(ctx context.Context) error { return c.DeleteZone(ctx, r) },
					func(ctx context.Context) error { return c.WaitForZoneGone(ctx, r) })
			},
		})
	}
	for _, rs := range p.Recordsets {
		node := chaos.Node{
			Key: rs.Name, Kind: designate.KindRecordset, Parents: []string{rs.Zone},
			Create: func(ctx context.Context, ids map[string]string) (resource.Resource, error) {
				r, err := g.create(ctx, func(ctx context.Context) (resource.Resource, error) {
					return c.CreateRecordset(ctx, rs, ids[rs.Zone], p.ZoneSuffix)
				})
				if err != nil {
					return r, err
				}
				return r, g.serve(ctx, r, ids[rs.Zone], rs)
			},
			Delete: func(ctx context.Context, ids map[string]string, r resource.Resource) error {
				return g.deleteGone(ctx,
					func(ctx context.Context) error { return c.DeleteRecordset(ctx, r, ids[rs.Zone]) },
					func(ctx context.Context) error { return c.WaitForRecordsetGone(ctx, r, ids[rs.Zone]) })
			},
		}
		if rs.Update != nil {
			want := rs.Updated()
			node.Mutate = func(ctx context.Context, ids map[string]string, r resource.Resource) error {
				if err := designateexec.WithRetry(ctx, opTimeout, func(ctx context.Context) error {
					return c.UpdateRecordset(ctx, r, ids[rs.Zone], want)
				}); err != nil {
					return err
				}
				return g.serve(ctx, r, ids[rs.Zone], want)
			}
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

// graph carries what the closures of the nodes share.
type graph struct {
	c         Designate
	opTimeout time.Duration
}

// create runs a create through the retry policy.
func (g graph) create(ctx context.Context, create func(context.Context) (resource.Resource, error)) (resource.Resource, error) {
	var r resource.Resource
	err := designateexec.WithRetry(ctx, g.opTimeout, func(ctx context.Context) error {
		var err error
		r, err = create(ctx)
		return err
	})
	if err != nil {
		return resource.Resource{}, err
	}
	return r, nil
}

// wait runs one wait bounded by opTimeout.
func (g graph) wait(ctx context.Context, until func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, g.opTimeout)
	defer cancel()
	return until(ctx)
}

// serve ends the write that gave the recordset r of the zone zoneID the data of
// want: it waits until r is ACTIVE and, when it is marked, looks it up. The delay
// of the lookup counts from the end of the wait.
func (g graph) serve(ctx context.Context, r resource.Resource, zoneID string, want plan.Recordset) error {
	if err := g.wait(ctx, func(ctx context.Context) error { return g.c.WaitForRecordset(ctx, r, zoneID) }); err != nil || !want.Lookup {
		return err
	}
	active := time.Now()
	return designateexec.WithRetry(ctx, g.opTimeout, func(ctx context.Context) error {
		return g.c.LookupRecordset(ctx, r, zoneID, want, active)
	})
}

// deleteGone runs a delete through the retry policy, folds an already-gone (404)
// into success, and waits for the resource to be gone, so its name is free for
// the next create.
func (g graph) deleteGone(ctx context.Context, del, gone func(context.Context) error) error {
	err := designateexec.WithRetry(ctx, g.opTimeout, del)
	switch {
	case designate.IsNotFound(err):
		return nil
	case err != nil:
		return err
	}
	return g.wait(ctx, gone)
}

// Classify labels an operation error for the churn engine's per-bucket error
// breakdown, reusing the designate classification helpers so the labels match
// the kinds operators already see in the metrics report. It is wired into the
// engine via chaos.Config.Classify.
func Classify(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, designate.ErrPropagation):
		return designate.ErrKindPropagation
	case errors.Is(err, designate.ErrMismatch):
		return designate.ErrKindMismatch
	case errors.Is(err, designate.ErrNoAnswer):
		return designate.ErrKindNoAnswer
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, designate.ErrQuota):
		return "quota"
	case designate.IsNotFound(err):
		return "not-found"
	case designate.IsRetryable(err):
		return "transient"
	default:
		return "other"
	}
}
