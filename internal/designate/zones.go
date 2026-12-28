package designate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/dns/v2/zones"

	"github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// zoneEmail is the contact of every zone. Designate refuses a primary zone
// without one.
const zoneEmail = "hostmaster@example.com"

// errNoZone is the error of an answer whose body is null, which gophercloud
// decodes into a nil zone without an error.
var errNoZone = errors.New("response carries no zone")

// CreateZone creates the primary zone z below suffix with its deterministic name
// and the run's stamp. It adopts a zone whose create answer was lost (see
// createAdopting). A quota rejection is wrapped with ErrQuota so the executor
// fails fast. The zone is not on the nameservers yet: WaitForZone waits for that.
func (c *Client) CreateZone(ctx context.Context, z plan.Zone, suffix string) (resource.Resource, error) {
	r := resource.Resource{Kind: KindZone, Logical: z.Name, Name: plan.ZoneDNSName(c.runID, z.Name, suffix)}
	return c.createAdopting(ctx, r,
		func(ctx context.Context) (string, error) {
			projectID, _ := ProjectIDFromAuth(c.gc)
			found, err := listZones(ctx, c.gc, r.Name)
			for _, it := range found {
				if it.Name == r.Name && stamped(it.Description, c.runID, KindZone) && it.Action != actionDelete &&
					(projectID == "" || it.ProjectID == projectID) {
					return it.ID, nil
				}
			}
			return "", err
		},
		func(ctx context.Context) (string, error) {
			created, err := zones.Create(ctx, c.gc, zones.CreateOpts{
				Name:        r.Name,
				Type:        "PRIMARY",
				Email:       zoneEmail,
				Description: stamp(c.runID, KindZone),
			}).Extract()
			if err != nil {
				return "", err
			}
			if created == nil {
				return "", errNoZone
			}
			return created.ID, nil
		})
}

// WaitForZone waits until the zone r is ACTIVE, which means that the nameservers
// Designate polls serve it, and records the wait as the time-to-ready of a zone.
// See waitActive for the other ways it ends.
func (c *Client) WaitForZone(ctx context.Context, r resource.Resource) error {
	return c.waitActive(ctx, r, func(ctx context.Context) (string, error) { return c.zoneStatus(ctx, r.ID) })
}

// DeleteZone deletes the zone r with all its recordsets, recording the call
// under zone/delete. Designate accepts the delete before it has removed the
// zone; WaitForZoneGone waits for that. A 404 surfaces to the caller, which
// treats an already-gone zone as success to keep cleanup idempotent.
func (c *Client) DeleteZone(ctx context.Context, r resource.Resource) error {
	c.mu.Lock()
	delete(c.listed, r.ID)
	c.mu.Unlock()
	return c.timed(ctx, KindZone, "delete", func(ctx context.Context) error {
		return zones.Delete(ctx, c.gc, r.ID).Err // DeleteResult has no ExtractErr
	})
}

// WaitForZoneGone waits until Designate answers 404 for the deleted zone r.
// Until then the zone counts against the quota and holds its name. A 404 does
// not prove that the nameservers dropped the zone, since Designate also removes
// one whose delete failed on them.
func (c *Client) WaitForZoneGone(ctx context.Context, r resource.Resource) error {
	return c.waitGone(ctx, r, func(ctx context.Context) (string, error) { return c.zoneStatus(ctx, r.ID) })
}

// Observe re-queries the live status of the created zone r, recording the call
// under zone/get, and reports whether it still exists; a 404 reads as gone, not
// as an error. A recordset is read below its zone, which its Resource does not
// carry, so it is refused without a request in favor of ObserveRecordset.
func (c *Client) Observe(ctx context.Context, r resource.Resource) (status string, exists bool, err error) {
	switch r.Kind {
	case KindZone:
		return c.observe(ctx, KindZone, func(ctx context.Context) (string, error) { return c.zoneStatus(ctx, r.ID) })
	case KindRecordset:
		return "", false, fmt.Errorf("observing recordset %q needs its zone; use ObserveRecordset", r.Logical)
	default:
		return "", false, fmt.Errorf("observe not supported for kind %q", r.Kind)
	}
}

// ListZonesByRun returns the zones of the run runID, the discovery step of
// cleanup. A zone is the run's own only when its name starts with the run's
// prefix, its description carries the run's stamp, and it belongs to the token's
// project when the token names one, since the answer also holds zones other
// projects share with this one. An invalid run id is refused without a request.
func (c *Client) ListZonesByRun(ctx context.Context, runID string) ([]resource.Resource, error) {
	if err := checkRunID(runID); err != nil {
		return nil, fmt.Errorf("listing zones by run: %w", err)
	}
	projectID, _ := ProjectIDFromAuth(c.gc)
	return c.listOwnZones(ctx, runID, namePrefix+runID+"-", projectID)
}

// ListZonesByAnyRun returns the zones of the token's project that any run of
// dizzy stamped: the discovery step of the monitor's sweep, which must reclaim
// leftovers of a crashed iteration whose run id it no longer holds. It is
// refused with ErrNoProject when the auth result names no project.
func (c *Client) ListZonesByAnyRun(ctx context.Context) ([]resource.Resource, error) {
	projectID, ok := ProjectIDFromAuth(c.gc)
	if !ok {
		return nil, fmt.Errorf("listing zones of any run: %w", ErrNoProject)
	}
	return c.listOwnZones(ctx, "", namePrefix, projectID)
}

// listOwnZones lists the zones whose name starts with prefix, timed under
// zone/list, and returns those with the stamp of runID, or of any run when it is
// empty. The name is checked again here, so a server that ignores the filter
// never widens the result. A zone with the name but without the stamp is not
// dizzy's and is left out with a warning, unless it belongs to a project other
// than projectID, which is none of this one's business.
func (c *Client) listOwnZones(ctx context.Context, runID, prefix, projectID string) ([]resource.Resource, error) {
	var found []zones.Zone
	err := c.timed(ctx, KindZone, "list", func(ctx context.Context) error {
		var listErr error
		found, listErr = listZones(ctx, c.gc, prefix+"*")
		return listErr
	})
	if err != nil {
		return nil, fmt.Errorf("listing zones named %s*: %w", prefix, err)
	}
	var own []resource.Resource
	for _, z := range found {
		if !strings.HasPrefix(z.Name, prefix) || (projectID != "" && z.ProjectID != projectID) {
			continue
		}
		if !stamped(z.Description, runID, KindZone) {
			slog.Warn("leaving a zone without dizzy's stamp", "name", z.Name, "id", z.ID)
			continue
		}
		own = append(own, resource.Resource{Kind: KindZone, Name: z.Name, ID: z.ID})
	}
	return own, nil
}

// listZones returns the zones whose name matches name, which may hold *
// wildcards, or every zone when it is empty, on every page.
func listZones(ctx context.Context, gc *gophercloud.ServiceClient, name string) ([]zones.Zone, error) {
	pages, err := zones.List(gc, zones.ListOpts{Limit: listLimit, Name: name}).AllPages(ctx)
	if err != nil {
		return nil, err
	}
	return zones.ExtractZones(pages)
}

// zoneStatus returns the status of the zone with the given ID.
func (c *Client) zoneStatus(ctx context.Context, id string) (string, error) {
	z, err := zones.Get(ctx, c.gc, id).Extract()
	if err != nil {
		return "", err
	}
	if z == nil {
		return "", errNoZone
	}
	return z.Status, nil
}
