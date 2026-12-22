package placement

import (
	"context"

	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/resourceproviders"

	"github.com/B42Labs/dizzy/internal/placement/plan"
)

// inventory is the API form of a planned inventory with the given total. No
// scenario key varies the other fields. max_unit covers both of the inventory's
// totals, so an update changes the total alone.
func inventory(inv plan.Inventory, total int) resourceproviders.Inventory {
	return resourceproviders.Inventory{
		Total:           total,
		Reserved:        0,
		MinUnit:         1,
		MaxUnit:         max(inv.Total, inv.UpdateTotalTo),
		StepSize:        1,
		AllocationRatio: 1.0,
	}
}

// SetInventories replaces the inventories of a provider and returns the
// provider's new generation.
func (c *Client) SetInventories(ctx context.Context, providerID string, invs []plan.Inventory, generation int) (int, error) {
	opts := resourceproviders.UpdateInventoriesOpts{
		ResourceProviderGeneration: generation,
		Inventories:                make(map[string]resourceproviders.Inventory, len(invs)),
	}
	for _, inv := range invs {
		opts.Inventories[c.className(inv.ResourceClass)] = inventory(inv, inv.Total)
	}
	var next int
	err := c.timed(ctx, KindInventory, "create", func(ctx context.Context) error {
		got, err := resourceproviders.UpdateInventories(ctx, c.gc, providerID, opts).Extract()
		if err != nil {
			return err
		}
		next = got.ResourceProviderGeneration
		return nil
	})
	return next, wrapWrite(err, "setting inventories of provider %s", providerID)
}

// UpdateInventoryTotal changes the total of one inventory in place to the
// plan's UpdateTotalTo and returns the provider's new generation.
func (c *Client) UpdateInventoryTotal(ctx context.Context, providerID string, inv plan.Inventory, generation int) (int, error) {
	var next int
	err := c.timed(ctx, KindInventory, "update", func(ctx context.Context) error {
		got, err := resourceproviders.UpdateInventory(ctx, c.gc, providerID, c.className(inv.ResourceClass), resourceproviders.UpdateInventoryOpts{
			ResourceProviderGeneration: generation,
			Inventory:                  inventory(inv, inv.UpdateTotalTo),
		}).Extract()
		if err != nil {
			return err
		}
		next = got.ResourceProviderGeneration
		return nil
	})
	return next, wrapWrite(err, "updating inventory %s of provider %s", inv.ResourceClass, providerID)
}
