package placement

import (
	"context"
	"fmt"

	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/resourceproviders"
	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/traits"

	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// traitNames returns the cloud names of logical traits.
func (c *Client) traitNames(logical []string) []string {
	names := make([]string, len(logical))
	for i, l := range logical {
		names[i] = customClassOrTrait(c.runID, l)
	}
	return names
}

// CreateTrait creates a custom trait. The PUT is idempotent, so a retry after a
// lost answer is safe. The Resource's ID is its cloud name, since a trait has no
// UUID.
func (c *Client) CreateTrait(ctx context.Context, tr plan.Trait) (resource.Resource, error) {
	name := customClassOrTrait(c.runID, tr.Name)
	if err := c.timed(ctx, KindTrait, "create", func(ctx context.Context) error {
		return traits.Create(ctx, c.gc, name).ExtractErr()
	}); err != nil {
		return resource.Resource{}, wrapWrite(err, "creating trait %q", tr.Name)
	}
	return resource.Resource{Kind: KindTrait, Logical: tr.Name, Name: name, ID: name}, nil
}

// SetTraits replaces the traits of a provider with the given logical ones and
// returns the provider's new generation.
func (c *Client) SetTraits(ctx context.Context, providerID string, logical []string, generation int) (int, error) {
	var next int
	err := c.timed(ctx, KindTrait, "associate", func(ctx context.Context) error {
		got, err := resourceproviders.UpdateTraits(ctx, c.gc, providerID, resourceproviders.UpdateTraitsOpts{
			ResourceProviderGeneration: generation,
			Traits:                     c.traitNames(logical),
		}).Extract()
		if err != nil {
			return err
		}
		next = got.ResourceProviderGeneration
		return nil
	})
	return next, wrapWrite(err, "setting traits of provider %s", providerID)
}

// ListTraitsByRun returns the traits runID created.
func (c *Client) ListTraitsByRun(ctx context.Context, runID string) ([]resource.Resource, error) {
	if err := checkRunID(runID); err != nil {
		return nil, fmt.Errorf("listing traits: %w", err)
	}
	return c.listTraits(ctx, runID, customRunPrefix(runID))
}

// ListTraitsByAnyRun returns the traits of every dizzy run, the monitor sweep's
// handle.
func (c *Client) ListTraitsByAnyRun(ctx context.Context) ([]resource.Resource, error) {
	return c.listTraits(ctx, "", customPrefix)
}

// listTraits lists the traits whose name starts with prefix and keeps dizzy's
// own, of runID alone unless it is empty. The server matches with an SQL LIKE,
// in which the _ of the prefix stands for any character, so its answer can hold
// more than was asked for.
func (c *Client) listTraits(ctx context.Context, runID, prefix string) ([]resource.Resource, error) {
	var found []resource.Resource
	err := c.timed(ctx, KindTrait, "list", func(ctx context.Context) error {
		page, err := traits.List(c.gc, traits.ListOpts{Name: "startswith:" + prefix}).AllPages(ctx)
		if err != nil {
			return err
		}
		names, err := traits.ExtractTraits(page)
		if err != nil {
			return err
		}
		found = ownedByName(KindTrait, names, runID)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing traits: %w", err)
	}
	return found, nil
}
