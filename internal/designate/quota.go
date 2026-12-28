package designate

// Quota handling follows the same document-and-require policy as the other
// services. PrecheckQuota reads the project's Designate quotas, counts its
// zones, and aborts an oversized plan with an itemized message before any
// resource is created; raising the quotas is then the operator's step. It never
// auto-raises quotas, which would require admin credentials the tool otherwise
// never needs.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/dns/v2/quotas"

	"github.com/B42Labs/dizzy/internal/designate/plan"
)

// zoneOwnRecordsets are the SOA and the NS recordset Designate adds to every
// zone. It counts them against zone_recordsets, but not against zone_records.
const zoneOwnRecordsets = 2

// needs is what a plan takes of each Designate quota.
type needs struct {
	zones            int
	zoneRecordsets   int // of the zone with the most recordsets
	zoneRecords      int // of the zone with the most records
	recordsetRecords int // of the recordset with the most records
}

// planNeeds returns what p takes of each quota. A recordset with an update
// counts with the larger of its two sets of records.
func planNeeds(p *plan.Plan) needs {
	need := needs{zones: len(p.Zones)}
	if need.zones > 0 {
		need.zoneRecordsets = zoneOwnRecordsets
	}
	recordsets, records := make(map[string]int), make(map[string]int)
	for _, rs := range p.Recordsets {
		n := max(len(rs.Records), len(rs.Updated().Records))
		recordsets[rs.Zone]++
		records[rs.Zone] += n
		need.zoneRecordsets = max(need.zoneRecordsets, recordsets[rs.Zone]+zoneOwnRecordsets)
		need.zoneRecords = max(need.zoneRecords, records[rs.Zone])
		need.recordsetRecords = max(need.recordsetRecords, n)
	}
	return need
}

// PrecheckQuota returns an itemized error if p would exceed the project's zones,
// zone_recordsets, zone_records, or recordset_records quota, before any resource
// is created. The quota API reports no usage, so it counts the project's zones
// with a listing of its own, those under deletion included, because Designate
// counts them too. Neither read is recorded in the metrics, and a plan without
// zones needs none.
//
// It is fail-open only where the reads cannot meaningfully proceed: if the
// project id cannot be derived from the auth result, or one of the reads is
// denied, it logs a warning and returns nil, leaving the 413 of the create as
// the backstop. Any other failure is returned so the plan aborts before creating
// anything.
func PrecheckQuota(ctx context.Context, gc *gophercloud.ServiceClient, p *plan.Plan) error {
	return precheck(ctx, gc, p, true)
}

// PrecheckLimits is PrecheckQuota against the limits alone. It serves the start
// of the monitor, which comes before the first sweep: counting the zones there
// would keep a restarted monitor from ever reclaiming the ones a killed one
// left.
func PrecheckLimits(ctx context.Context, gc *gophercloud.ServiceClient, p *plan.Plan) error {
	return precheck(ctx, gc, p, false)
}

// precheck is the shared body of PrecheckQuota and PrecheckLimits.
func precheck(ctx context.Context, gc *gophercloud.ServiceClient, p *plan.Plan, countZones bool) error {
	if len(p.Zones) == 0 {
		return nil
	}
	projectID, ok := ProjectIDFromAuth(gc)
	if !ok {
		slog.Warn("quota pre-check skipped: project id unavailable from auth result")
		return nil
	}
	quota, err := quotas.Get(ctx, gc, projectID).Extract()
	if err == nil && quota == nil {
		err = errors.New("response carries no quota object")
	}
	var used *int
	if err == nil && countZones {
		used, err = usedZones(ctx, gc, projectID)
	}
	switch {
	case httpStatus(err) == 403:
		slog.Warn("quota pre-check skipped: quota read denied", "error", err)
		return nil
	case err != nil:
		return fmt.Errorf("reading Designate quotas for pre-check: %w", err)
	}
	return checkQuota(planNeeds(p), quota, used)
}

// usedZones counts the zones of the project projectID. The listing also holds
// zones other projects share with it, which do not count against its quota.
func usedZones(ctx context.Context, gc *gophercloud.ServiceClient, projectID string) (*int, error) {
	found, err := listZones(ctx, gc, "")
	if err != nil {
		return nil, err
	}
	var used int
	for _, z := range found {
		if z.ProjectID == projectID {
			used++
		}
	}
	return &used, nil
}

// checkQuota compares need against the project quota and returns one itemized
// error naming every quota that is too low, or nil. A negative limit means
// unlimited and never blocks. The zones already in the project count as well
// unless used is nil. The other three quotas bound a single zone or recordset,
// so nothing that exists counts against them.
func checkQuota(need needs, q *quotas.Quota, used *int) error {
	var over []string
	check := func(name string, want, limit int) {
		if limit >= 0 && want > limit {
			over = append(over, fmt.Sprintf("%s need %d, quota %d", name, want, limit))
		}
	}
	if used == nil {
		check("zones", need.zones, q.Zones)
	} else if q.Zones >= 0 && *used+need.zones > q.Zones {
		over = append(over, fmt.Sprintf("zones need %d, available %d (limit %d, used %d)", need.zones, q.Zones-*used, q.Zones, *used))
	}
	check("zone_recordsets", need.zoneRecordsets, q.ZoneRecordsets)
	check("zone_records", need.zoneRecords, q.ZoneRecords)
	check("recordset_records", need.recordsetRecords, q.RecordsetRecords)

	if len(over) == 0 {
		return nil
	}
	return fmt.Errorf("plan exceeds project quota; raise these quotas before applying: %s", strings.Join(over, "; "))
}
