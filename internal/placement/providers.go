package placement

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/resourceproviders"

	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// CreateProvider creates a provider under its derived UUID, below the provider
// its plan parent names. A 409 for a duplicate name whose lookup finds the
// provider under that UUID with the expected name adopts it, with the
// generation it has now, and records as a successful create: a create whose
// answer was lost made it. Any other 409, a failed lookup and another name
// leave the conflict standing.
func (c *Client) CreateProvider(ctx context.Context, pr plan.Provider) (Provider, error) {
	name, id := resourceName(c.runID, pr.Name), ProviderID(c.runID, pr.Name)
	var parentID string
	if pr.Parent != "" {
		parentID = ProviderID(c.runID, pr.Parent)
	}

	var generation int
	err := c.timedFold(ctx, KindProvider, "create", func(ctx context.Context) error {
		created, err := resourceproviders.Create(ctx, c.gc, resourceproviders.CreateOpts{
			Name:               name,
			UUID:               id,
			ParentProviderUUID: parentID,
		}).Extract()
		if err != nil {
			return err
		}
		generation = created.Generation
		return nil
	}, func(ctx context.Context, err error) bool {
		if !hasConflictCode(err, codeDuplicateName) {
			return false
		}
		found, findErr := resourceproviders.Get(ctx, c.gc, id).Extract()
		if findErr != nil {
			slog.Warn("lookup after a 409 on create failed; the 409 stands", "kind", string(KindProvider), "name", name, "error", findErr)
			return false
		}
		if found.Name != name {
			return false
		}
		generation = found.Generation
		slog.Info("already created; treating a refused create as success", "kind", string(KindProvider), "name", name, "id", id)
		return true
	})
	if err != nil {
		return Provider{}, wrapWrite(err, "creating provider %q", pr.Name)
	}
	return Provider{
		Resource:   resource.Resource{Kind: KindProvider, Logical: pr.Name, Name: name, ID: id},
		ParentID:   parentID,
		Generation: generation,
	}, nil
}

// ProviderGeneration reads the current generation of a provider, which the
// write that follows a generation conflict must carry.
func (c *Client) ProviderGeneration(ctx context.Context, providerID string) (int, error) {
	var generation int
	err := c.timed(ctx, KindProvider, "get", func(ctx context.Context) error {
		rp, err := resourceproviders.Get(ctx, c.gc, providerID).Extract()
		if err != nil {
			return err
		}
		generation = rp.Generation
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("reading the generation of provider %s: %w", providerID, err)
	}
	return generation, nil
}

// JoinRunAggregate makes the run's aggregate the only one of a provider and
// returns the provider's new generation. Cleanup finds the run's providers
// through the aggregate when the full provider listing fails.
func (c *Client) JoinRunAggregate(ctx context.Context, providerID string, generation int) (int, error) {
	var next int
	err := c.timed(ctx, KindProvider, "associate", func(ctx context.Context) error {
		got, err := resourceproviders.UpdateAggregates(ctx, c.gc, providerID, resourceproviders.UpdateAggregatesOpts{
			ResourceProviderGeneration: &generation,
			Aggregates:                 []string{AggregateID(c.runID)},
		}).Extract()
		if err != nil {
			return err
		}
		if got.ResourceProviderGeneration == nil {
			return errors.New("the answer names no generation")
		}
		next = *got.ResourceProviderGeneration
		return nil
	})
	return next, wrapWrite(err, "joining provider %s to the run aggregate", providerID)
}

// ListProvidersByRun returns the providers runID created, found in one listing
// of every provider of the cloud.
func (c *Client) ListProvidersByRun(ctx context.Context, runID string) ([]Provider, error) {
	return c.listProvidersOf(ctx, runID, resourceproviders.ListOpts{})
}

// ListProvidersByAggregate returns the providers of runID that joined its
// aggregate, the fallback when the full listing fails. It cannot show a
// provider whose run died between creating it and joining it.
func (c *Client) ListProvidersByAggregate(ctx context.Context, runID string) ([]Provider, error) {
	return c.listProvidersOf(ctx, runID, resourceproviders.ListOpts{MemberOf: AggregateID(runID)})
}

// ListProvidersByAnyRun returns the providers of every dizzy run, the monitor
// sweep's handle.
func (c *Client) ListProvidersByAnyRun(ctx context.Context) ([]Provider, error) {
	return c.listProviders(ctx, "", resourceproviders.ListOpts{})
}

// listProvidersOf lists the providers of one valid run.
func (c *Client) listProvidersOf(ctx context.Context, runID string, opts resourceproviders.ListOpts) ([]Provider, error) {
	if err := checkRunID(runID); err != nil {
		return nil, fmt.Errorf("listing providers: %w", err)
	}
	return c.listProviders(ctx, runID, opts)
}

// listProviders lists the providers opts selects and keeps dizzy's own, of
// runID alone unless it is empty. The API neither pages nor filters by a name
// prefix, so the answer holds the name of every provider opts leaves in.
func (c *Client) listProviders(ctx context.Context, runID string, opts resourceproviders.ListOpts) ([]Provider, error) {
	var found []Provider
	err := c.timed(ctx, KindProvider, "list", func(ctx context.Context) error {
		page, err := resourceproviders.List(c.gc, opts).AllPages(ctx)
		if err != nil {
			return err
		}
		all, err := resourceproviders.ExtractResourceProviders(page)
		if err != nil {
			return err
		}
		for _, rp := range all {
			run, logical, ok := ownProvider(rp.Name, rp.UUID)
			if !ok || (runID != "" && run != runID) {
				continue
			}
			found = append(found, Provider{
				Resource:   resource.Resource{Kind: KindProvider, Logical: logical, Name: rp.Name, ID: rp.UUID},
				ParentID:   rp.ParentProviderUUID,
				Generation: rp.Generation,
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing providers: %w", err)
	}
	return found, nil
}
