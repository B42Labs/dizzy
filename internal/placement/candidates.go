package placement

import (
	"context"
	"fmt"
	"strings"

	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/allocationcandidates"

	"github.com/B42Labs/dizzy/internal/placement/plan"
)

// QueryCandidates runs one allocation-candidate query and returns how many
// candidates Placement offers. None is a valid answer, not an error. A query
// for standard classes, which real hosts offer too, is limited to the run's
// aggregate.
func (c *Client) QueryCandidates(ctx context.Context, q plan.CandidateQuery) (int, error) {
	resources := make([]string, len(q.Resources))
	for i, a := range q.Resources {
		resources[i] = fmt.Sprintf("%s:%d", c.className(a.ResourceClass), a.Amount)
	}
	opts := allocationcandidates.ListOpts{Resources: strings.Join(resources, ",")}
	if len(q.Required) > 0 {
		// One element, not one per trait: gophercloud repeats the parameter per
		// element, and below microversion 1.39 Placement keeps only the last one.
		opts.Required = []string{strings.Join(c.traitNames(q.Required), ",")}
	}
	if len(c.opts.Classes) > 0 {
		opts.MemberOf = []string{AggregateID(c.runID)}
	}

	var candidates int
	err := c.timed(ctx, KindCandidateQuery, "query", func(ctx context.Context) error {
		page, err := allocationcandidates.List(c.gc, opts).AllPages(ctx)
		if err != nil {
			return err
		}
		got, err := allocationcandidates.ExtractAllocationCandidates(page)
		if err != nil {
			return err
		}
		candidates = len(got.AllocationRequests)
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("querying candidates for %q: %w", q.Name, err)
	}
	return candidates, nil
}
