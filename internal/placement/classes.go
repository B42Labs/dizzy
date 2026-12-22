package placement

import (
	"context"
	"fmt"

	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/resourceclasses"

	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// className is the cloud name of a logical resource class: the standard class
// Options.Classes maps it to, or the run's own custom class.
func (c *Client) className(logical string) string {
	if standard, ok := c.opts.Classes[logical]; ok {
		return standard
	}
	return customClassOrTrait(c.runID, logical)
}

// CreateResourceClass creates a custom resource class. The PUT is idempotent,
// so a retry after a lost answer is safe. A class Options.Classes maps to a
// standard one exists already and belongs to Placement: it takes no request and
// returns the zero Resource, so no record and no cleanup ever names it. The
// Resource's ID is its cloud name, since a class has no UUID.
func (c *Client) CreateResourceClass(ctx context.Context, rc plan.ResourceClass) (resource.Resource, error) {
	if _, standard := c.opts.Classes[rc.Name]; standard {
		return resource.Resource{}, nil
	}
	name := c.className(rc.Name)
	if err := c.timed(ctx, KindResourceClass, "create", func(ctx context.Context) error {
		return resourceclasses.Update(ctx, c.gc, name).ExtractErr()
	}); err != nil {
		return resource.Resource{}, wrapWrite(err, "creating resource class %q", rc.Name)
	}
	return resource.Resource{Kind: KindResourceClass, Logical: rc.Name, Name: name, ID: name}, nil
}

// ListResourceClassesByRun returns the resource classes runID created.
func (c *Client) ListResourceClassesByRun(ctx context.Context, runID string) ([]resource.Resource, error) {
	if err := checkRunID(runID); err != nil {
		return nil, fmt.Errorf("listing resource classes: %w", err)
	}
	return c.listResourceClasses(ctx, runID)
}

// ListResourceClassesByAnyRun returns the resource classes of every dizzy run,
// the monitor sweep's handle.
func (c *Client) ListResourceClassesByAnyRun(ctx context.Context) ([]resource.Resource, error) {
	return c.listResourceClasses(ctx, "")
}

// listResourceClasses lists all resource classes, since the API has no filter,
// and keeps dizzy's own, of runID alone unless it is empty.
func (c *Client) listResourceClasses(ctx context.Context, runID string) ([]resource.Resource, error) {
	var found []resource.Resource
	err := c.timed(ctx, KindResourceClass, "list", func(ctx context.Context) error {
		page, err := resourceclasses.List(c.gc).AllPages(ctx)
		if err != nil {
			return err
		}
		classes, err := resourceclasses.ExtractResourceClasses(page)
		if err != nil {
			return err
		}
		names := make([]string, len(classes))
		for i, rc := range classes {
			names[i] = rc.Name
		}
		found = ownedByName(KindResourceClass, names, runID)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing resource classes: %w", err)
	}
	return found, nil
}
