// Package placementgraph builds the Placement churn graph the service-neutral
// chaos engine schedules. The churning population is resource providers and
// allocations: one node per planned provider, parented on its plan parent, and
// one node per planned allocation, parented on every provider it claims from.
// The engine's parents-outlive-children invariant is Placement's own rule, which
// refuses to delete a provider with children or allocations. The mutation is the
// change of a live provider's inventory totals, and the candidate queries, which
// belong to no provider, are the engine's queries. Resource classes and traits
// are not churned: the caller creates them before the churn starts. Keeping the
// Placement coupling here leaves the chaos engine free of any service-specific
// import.
package placementgraph

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/B42Labs/dizzy/internal/chaos"
	"github.com/B42Labs/dizzy/internal/placement"
	"github.com/B42Labs/dizzy/internal/placement/executor"
	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// Placement is the surface the chaos engine drives through the nodes and
// queries this package builds: the apply executor's seam, plus the client's
// Delete, since a churn run deletes as it goes. *placement.Client satisfies it in
// production and a fake satisfies it in tests.
type Placement interface {
	executor.Placement
	Delete(ctx context.Context, r resource.Resource) error
}

// The production *placement.Client must satisfy the seam.
var _ Placement = (*placement.Client)(nil)

// Build turns a Placement plan into the churn graph: the provider nodes and then
// the allocation nodes, each in plan order, and one query per planned candidate
// query. Every closure captures c and runs through the executor's retry
// policies, with opTimeout per attempt. The plan is validated first, so a
// dangling reference fails loudly instead of yielding a node that can never be
// created.
func Build(p *plan.Plan, c Placement, opTimeout time.Duration) ([]chaos.Node, []chaos.Query, error) {
	if err := p.Validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid plan: %w", err)
	}

	// An already-gone resource (a 404) counts as deleted.
	del := func(ctx context.Context, _ map[string]string, res resource.Resource) error {
		err := executor.WithRetry(ctx, opTimeout, func(ctx context.Context) error { return c.Delete(ctx, res) })
		if placement.IsNotFound(err) {
			return nil
		}
		return err
	}

	var nodes []chaos.Node
	for _, pr := range p.Providers {
		node := chaos.Node{
			Key: pr.Name, Kind: placement.KindProvider,
			// Once the provider exists it is returned along with a failure to stock
			// it, so the engine keeps it in the run record and deletes it later.
			Create: func(ctx context.Context, _ map[string]string) (resource.Resource, error) {
				created, err := executor.CreateProvider(ctx, c, pr, opTimeout)
				if err != nil {
					return resource.Resource{}, err
				}
				return created.Resource, executor.StockProvider(ctx, c, pr, created, opTimeout)
			},
			Delete: del,
		}
		if pr.Parent != "" {
			node.Parents = []string{pr.Parent}
		}
		if len(pr.Updates()) > 0 {
			node.Mutate = func(ctx context.Context, _ map[string]string, res resource.Resource) error {
				return executor.UpdateInventories(ctx, c, pr, res.ID, opTimeout)
			}
		}
		nodes = append(nodes, node)
	}

	for _, a := range p.Allocations {
		var parents []string
		for _, cl := range a.Claims {
			if !slices.Contains(parents, cl.Provider) {
				parents = append(parents, cl.Provider)
			}
		}
		nodes = append(nodes, chaos.Node{
			Key: a.Name, Kind: placement.KindAllocation, Parents: parents,
			Create: func(ctx context.Context, _ map[string]string) (resource.Resource, error) {
				return executor.ClaimAllocation(ctx, c, a, opTimeout)
			},
			Delete: del,
		})
	}

	var queries []chaos.Query
	for _, q := range p.Queries {
		queries = append(queries, chaos.Query{
			Key: q.Name, Kind: placement.KindCandidateQuery,
			Run: func(ctx context.Context) error {
				return executor.WithRetry(ctx, opTimeout, func(ctx context.Context) error {
					_, err := c.QueryCandidates(ctx, q)
					return err
				})
			},
		})
	}
	return nodes, queries, nil
}
