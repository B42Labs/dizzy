package designate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gophercloud/gophercloud/v2/openstack/dns/v2/recordsets"

	"github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// errNoRecordset is errNoZone for a recordset.
var errNoRecordset = errors.New("response carries no recordset")

// Write is one accepted create or update of a recordset, for WaitForRecordsets.
type Write struct {
	Recordset resource.Resource
	Answered  time.Time // when Designate answered the create or update
}

// CreateRecordset creates the recordset rs in the zone zoneID, whose name lies
// below suffix, with its deterministic name and the run's stamp. It adopts a
// recordset whose create answer was lost (see createAdopting) only when that one
// holds the planned records and TTL: in a churn, an earlier instance whose
// delete failed can still hold the name with its updated records. A quota
// rejection is wrapped with ErrQuota so the executor fails fast. The recordset is
// not on the nameservers yet: WaitForRecordset and WaitForRecordsets wait for
// that.
func (c *Client) CreateRecordset(ctx context.Context, rs plan.Recordset, zoneID, suffix string) (resource.Resource, error) {
	r := resource.Resource{Kind: KindRecordset, Logical: rs.Name, Name: plan.RecordsetDNSName(c.runID, rs, suffix)}
	return c.createAdopting(ctx, r,
		func(ctx context.Context) (string, error) {
			found, err := c.listRecordsets(ctx, zoneID, recordsets.ListOpts{Name: r.Name, Type: rs.Type})
			for _, it := range found {
				if it.Name == r.Name && it.Type == rs.Type && stamped(it.Description, c.runID, KindRecordset) &&
					it.Action != actionDelete && it.TTL == rs.TTL && sameRecords(rs.Type, it.Records, rs.Records) {
					return it.ID, nil
				}
			}
			return "", err
		},
		func(ctx context.Context) (string, error) {
			created, err := recordsets.Create(ctx, c.gc, zoneID, recordsets.CreateOpts{
				Name:        r.Name,
				Type:        rs.Type,
				TTL:         rs.TTL,
				Records:     rs.Records,
				Description: stamp(c.runID, KindRecordset),
			}).Extract()
			if err != nil {
				return "", err
			}
			if created == nil {
				return "", errNoRecordset
			}
			return created.ID, nil
		})
}

// sameRecords reports whether a and b hold the same records of type typ in any
// order, compared as plan.Record. A record ParseRecord refuses equals none.
func sameRecords(typ string, a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	count := make(map[plan.Record]int, len(a))
	for _, value := range a {
		r, err := plan.ParseRecord(typ, value)
		if err != nil {
			return false
		}
		count[r]++
	}
	for _, value := range b {
		r, err := plan.ParseRecord(typ, value)
		if err != nil || count[r] == 0 {
			return false
		}
		count[r]--
	}
	return true
}

// UpdateRecordset gives the recordset r of the zone zoneID the TTL and the
// records of want, recording the call under recordset/update. It sends nothing
// else, so the stamp stays. A quota rejection is wrapped with ErrQuota.
func (c *Client) UpdateRecordset(ctx context.Context, r resource.Resource, zoneID string, want plan.Recordset) error {
	err := c.timed(ctx, KindRecordset, "update", func(ctx context.Context) error {
		_, err := recordsets.Update(ctx, c.gc, zoneID, r.ID, recordsets.UpdateOpts{TTL: &want.TTL, Records: want.Records}).Extract()
		return err
	})
	if err != nil {
		return wrapWrite("updating", KindRecordset, r.Logical, err)
	}
	return nil
}

// WaitForRecordsets waits until every recordset of writes, all of the zone
// zoneID, is ACTIVE, and returns when each was first seen so, in the order of
// writes. It polls the zone's recordset list, so a run needs one wait per zone
// rather than one per recordset. The price is that a recordset that was ACTIVE
// before the first poll reads as ACTIVE only from then on.
//
// Each write records one Readiness sample, measured from its own Answered. The
// polls record no sample of their own. A recordset in ERROR ends the wait at once
// with an ErrPropagation error and records the poll that found it as one failed
// recordset/list sample. A 404 means the zone is gone and ends the wait with an
// error that wraps it. Any other poll error, and a recordset missing from the
// list, is polled through. The end of ctx returns an error that wraps ctx.Err().
// Each write that is not ACTIVE when the wait fails records a failed Readiness
// sample. Without any writes it returns without a request.
func (c *Client) WaitForRecordsets(ctx context.Context, zoneID string, writes []Write) ([]time.Time, error) {
	if len(writes) == 0 {
		return nil, nil
	}
	active := make([]time.Time, len(writes))
	err := c.pollRecordsets(ctx, zoneID, writes, active)
	now := time.Now()
	for i, w := range writes {
		if active[i].IsZero() {
			c.recordReady(ctx, KindRecordset, now.Sub(w.Answered), false)
		} else {
			c.recordReady(ctx, KindRecordset, active[i].Sub(w.Answered), true)
		}
	}
	if err != nil {
		return nil, err
	}
	return active, nil
}

// pollRecordsets is the loop of WaitForRecordsets. It enters into active when
// each of writes was first seen ACTIVE.
func (c *Client) pollRecordsets(ctx context.Context, zoneID string, writes []Write, active []time.Time) error {
	last := "never" // what the last poll before the end of ctx saw
	for backoff := pollInitial; ; backoff = nextBackoff(backoff) {
		start := time.Now()
		found, err := c.listRecordsets(ctx, zoneID, recordsets.ListOpts{})
		now := time.Now()
		switch {
		case IsNotFound(err):
			return fmt.Errorf("zone %s is gone while waiting for its recordsets to be %s: %w", zoneID, statusActive, err)
		case err != nil && ctx.Err() == nil:
			last = err.Error()
		case err == nil:
			status := make(map[string]string, len(found))
			for _, it := range found {
				status[it.ID] = it.Status
			}
			var failed, waiting []string
			for i, w := range writes {
				if !active[i].IsZero() {
					continue
				}
				switch status[w.Recordset.ID] {
				case statusActive:
					active[i] = now
				case statusError:
					failed = append(failed, w.Recordset.Name)
				default:
					waiting = append(waiting, w.Recordset.Name)
				}
			}
			if len(failed) > 0 {
				err := fmt.Errorf("%w: recordset %s reached ERROR", ErrPropagation, strings.Join(failed, ", "))
				c.record(ctx, KindRecordset, "list", now.Sub(start), err)
				return err
			}
			if len(waiting) == 0 {
				return nil
			}
			last = fmt.Sprintf("%d not %s, among them %s", len(waiting), statusActive, waiting[0])
		}
		if !sleep(ctx, backoff) {
			return fmt.Errorf("waiting for %d recordset(s) of zone %s to be %s, last seen: %s: %w", len(writes), zoneID, statusActive, last, ctx.Err())
		}
	}
}

// WaitForRecordset waits until the recordset r of the zone zoneID is ACTIVE and
// records the wait as the time-to-ready of a recordset. The churn waits for one
// recordset rather than for its zone, whose own status goes back to PENDING with
// every write to any of its recordsets. See waitActive for the other ways it
// ends.
func (c *Client) WaitForRecordset(ctx context.Context, r resource.Resource, zoneID string) error {
	return c.waitActive(ctx, r, func(ctx context.Context) (string, error) { return c.recordsetStatus(ctx, zoneID, r.ID) })
}

// DeleteRecordset deletes the recordset r of the zone zoneID, recording the call
// under recordset/delete. A 404 surfaces to the caller, which treats an
// already-gone recordset as success.
func (c *Client) DeleteRecordset(ctx context.Context, r resource.Resource, zoneID string) error {
	return c.timed(ctx, KindRecordset, "delete", func(ctx context.Context) error {
		return recordsets.Delete(ctx, c.gc, zoneID, r.ID).ExtractErr()
	})
}

// WaitForRecordsetGone waits until Designate answers 404 for the deleted
// recordset r of the zone zoneID, so its name is free for the next create.
func (c *Client) WaitForRecordsetGone(ctx context.Context, r resource.Resource, zoneID string) error {
	return c.waitGone(ctx, r, func(ctx context.Context) (string, error) { return c.recordsetStatus(ctx, zoneID, r.ID) })
}

// ObserveRecordset re-queries the live status of the created recordset r of the
// zone zoneID, as Observe does for a zone, recording the call under
// recordset/get.
func (c *Client) ObserveRecordset(ctx context.Context, r resource.Resource, zoneID string) (status string, exists bool, err error) {
	return c.observe(ctx, KindRecordset, func(ctx context.Context) (string, error) { return c.recordsetStatus(ctx, zoneID, r.ID) })
}

// listRecordsets returns the recordsets of the zone zoneID that opts selects, on
// every page.
func (c *Client) listRecordsets(ctx context.Context, zoneID string, opts recordsets.ListOpts) ([]recordsets.RecordSet, error) {
	opts.Limit = listLimit
	pages, err := recordsets.ListByZone(c.gc, zoneID, opts).AllPages(ctx)
	if err != nil {
		return nil, err
	}
	return recordsets.ExtractRecordSets(pages)
}

// recordsetStatus returns the status of the recordset with the given ID.
func (c *Client) recordsetStatus(ctx context.Context, zoneID, id string) (string, error) {
	rs, err := recordsets.Get(ctx, c.gc, zoneID, id).Extract()
	if err != nil {
		return "", err
	}
	if rs == nil {
		return "", errNoRecordset
	}
	return rs.Status, nil
}
