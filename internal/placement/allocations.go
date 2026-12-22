package placement

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/allocations"
	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/resourceproviders"

	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// Claim sets the allocations of a consumer to exactly what the plan says, all
// or nothing. generation is the consumer's, nil for one without allocations.
// The PUT replaces the consumer's whole set, so resending a claim that already
// landed is harmless. The Resource has no Name, since a consumer has none. It is
// returned along with an error too, since a caller can learn from the consumer's
// generation that an earlier attempt landed.
func (c *Client) Claim(ctx context.Context, a plan.Allocation, generation *int) (resource.Resource, error) {
	id := ConsumerID(c.runID, a.Name)
	opts := allocations.UpdateOpts{
		Allocations:        make(map[string]allocations.ProviderAllocationsOpts, len(a.Claims)),
		ProjectID:          c.opts.ProjectID,
		UserID:             c.opts.UserID,
		ConsumerGeneration: generation,
		ConsumerType:       ConsumerType,
	}
	for _, cl := range a.Claims {
		providerID := ProviderID(c.runID, cl.Provider)
		if _, ok := opts.Allocations[providerID]; !ok {
			opts.Allocations[providerID] = allocations.ProviderAllocationsOpts{Resources: make(map[string]int)}
		}
		opts.Allocations[providerID].Resources[c.className(cl.ResourceClass)] = cl.Amount
	}
	err := c.timed(ctx, KindAllocation, "claim", func(ctx context.Context) error {
		return allocations.Update(ctx, c.gc, id, opts).ExtractErr()
	})
	return resource.Resource{Kind: KindAllocation, Logical: a.Name, ID: id}, wrapWrite(err, "claiming %q", a.Name)
}

// ConsumerGeneration reads the current generation of a consumer, which the
// claim that follows a generation conflict must carry. It returns nil for a
// consumer without allocations, for which Placement keeps no generation.
func (c *Client) ConsumerGeneration(ctx context.Context, a plan.Allocation) (*int, error) {
	id := ConsumerID(c.runID, a.Name)
	got, err := c.getAllocations(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("reading the generation of consumer %s: %w", id, err)
	}
	return got.ConsumerGeneration, nil
}

// getAllocations reads what one consumer has allocated.
func (c *Client) getAllocations(ctx context.Context, consumerID string) (*allocations.Allocations, error) {
	var got *allocations.Allocations
	err := c.timed(ctx, KindAllocation, "get", func(ctx context.Context) (err error) {
		got, err = allocations.Get(ctx, c.gc, consumerID).Extract()
		return err
	})
	return got, err
}

// ListConsumers returns dizzy's consumers on a provider, sorted by UUID. The
// provider's listing does not tell a consumer's type, so each is read on its
// own. It warns about a consumer of any other type and leaves it out, so
// cleanup never releases an allocation somebody else claimed.
func (c *Client) ListConsumers(ctx context.Context, providerID string) ([]resource.Resource, error) {
	var ids []string
	err := c.timed(ctx, KindAllocation, "list", func(ctx context.Context) error {
		got, err := resourceproviders.GetAllocations(ctx, c.gc, providerID).Extract()
		if err != nil {
			return err
		}
		ids = slices.Sorted(maps.Keys(got.Allocations))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing allocations of provider %s: %w", providerID, err)
	}

	var consumers []resource.Resource
	for _, id := range ids {
		got, err := c.getAllocations(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("reading consumer %s: %w", id, err)
		}
		if len(got.Allocations) == 0 {
			continue // released since the listing
		}
		var consumerType string
		if got.ConsumerType != nil {
			consumerType = *got.ConsumerType
		}
		if consumerType != ConsumerType {
			slog.Warn("a consumer dizzy did not create has an allocation on a dizzy provider; leaving it alone", "consumer", id, "consumer_type", consumerType, "provider", providerID)
			continue
		}
		consumers = append(consumers, resource.Resource{Kind: KindAllocation, ID: id})
	}
	return consumers, nil
}
