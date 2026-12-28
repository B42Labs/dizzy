package designate

import (
	"context"
	"strings"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/dns/v2/quotas"

	"github.com/B42Labs/dizzy/internal/designate/plan"
)

const quotaPath = "/v2/quotas/" + testProject

// quotaPlan is a plan of 3 zones. The first has the most recordsets, 3 with 4
// records in all, and the second the most records, 7 when its one recordset is
// updated.
func quotaPlan() *plan.Plan {
	records := func(n int) []string { return make([]string, n) }
	return &plan.Plan{
		Zones: []plan.Zone{{Name: "zone-0001"}, {Name: "zone-0002"}, {Name: "zone-0003"}},
		Recordsets: []plan.Recordset{
			{Name: "zone-0001-rs-0001", Zone: "zone-0001", Records: records(1)},
			{Name: "zone-0002-rs-0001", Zone: "zone-0002", Records: records(2), Update: &plan.Update{Records: records(7)}},
			{Name: "zone-0001-rs-0002", Zone: "zone-0001", Records: records(2), Update: &plan.Update{Records: records(1)}},
			{Name: "zone-0001-rs-0003", Zone: "zone-0001", Records: records(1)},
		},
	}
}

func TestPlanNeeds(t *testing.T) {
	if got, want := planNeeds(quotaPlan()), (needs{zones: 3, zoneRecordsets: 5, zoneRecords: 7, recordsetRecords: 7}); got != want {
		t.Errorf("planNeeds() = %+v, want %+v", got, want)
	}
	if got, want := planNeeds(&plan.Plan{Zones: make([]plan.Zone, 2)}), (needs{zones: 2, zoneRecordsets: 2}); got != want {
		t.Errorf("planNeeds() of bare zones = %+v, want %+v", got, want)
	}
	if got := planNeeds(&plan.Plan{}); got != (needs{}) {
		t.Errorf("planNeeds() of an empty plan = %+v, want nothing", got)
	}
}

// TestCheckQuota asserts every need is compared with its own limit, all that are
// too low are listed at once, and a negative limit never blocks.
func TestCheckQuota(t *testing.T) {
	const prefix = "plan exceeds project quota; raise these quotas before applying: "
	need := needs{zones: 20, zoneRecordsets: 502, zoneRecords: 600, recordsetRecords: 30}
	enough := quotas.Quota{Zones: 23, ZoneRecordsets: 502, ZoneRecords: 600, RecordsetRecords: 30}
	used := func(n int) *int { return &n }
	for _, tc := range []struct {
		name  string
		quota func(*quotas.Quota)
		used  *int
		want  string
	}{
		{"exactly enough", func(*quotas.Quota) {}, used(3), ""},
		{"exactly enough without the used zones", func(q *quotas.Quota) { q.Zones = 20 }, nil, ""},
		{"zones", func(q *quotas.Quota) { q.Zones = 10 }, used(3), "zones need 20, available 7 (limit 10, used 3)"},
		{"zones with one too many in use", func(*quotas.Quota) {}, used(4), "zones need 20, available 19 (limit 23, used 4)"},
		{"zones over a limit that was lowered", func(q *quotas.Quota) { q.Zones = 1 }, used(3), "zones need 20, available -2 (limit 1, used 3)"},
		{"zones against the limit alone", func(q *quotas.Quota) { q.Zones = 10 }, nil, "zones need 20, quota 10"},
		{"zone_recordsets", func(q *quotas.Quota) { q.ZoneRecordsets = 500 }, used(0), "zone_recordsets need 502, quota 500"},
		{"zone_records", func(q *quotas.Quota) { q.ZoneRecords = 599 }, used(0), "zone_records need 600, quota 599"},
		{"recordset_records", func(q *quotas.Quota) { q.RecordsetRecords = 20 }, used(0), "recordset_records need 30, quota 20"},
		{"all", func(q *quotas.Quota) { *q = quotas.Quota{} }, used(0),
			"zones need 20, available 0 (limit 0, used 0); zone_recordsets need 502, quota 0; zone_records need 600, quota 0; recordset_records need 30, quota 0"},
		{"unlimited", func(q *quotas.Quota) {
			*q = quotas.Quota{Zones: -1, ZoneRecordsets: -1, ZoneRecords: -1, RecordsetRecords: -1}
		}, used(5000), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := enough
			tc.quota(&q)
			err := checkQuota(need, &q, tc.used)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != prefix+tc.want) {
				t.Errorf("checkQuota() = %v, want %q", err, tc.want)
			}
		})
	}
}

// projectQuota is a quota answer that fits quotaPlan when at most 7 zones exist.
var projectQuota = reply{200, `{"zones":10,"zone_recordsets":500,"zone_records":500,"recordset_records":20,"api_export_size":1000}`}

// zonesInUse is a listing of n zones of the project, the last under deletion,
// and one that another project shares.
func zonesInUse(n int) reply {
	items := []string{projectZoneJSON("proj-2", "shared", "shared.example.org.", "ACTIVE", "NONE", "")}
	for range n - 1 {
		items = append(items, zoneJSON("z", "customer.example.org.", "ACTIVE", "NONE", ""))
	}
	return list("zones", append(items, zoneJSON("z", "old.example.org.", "PENDING", "DELETE", ""))...)
}

// TestPrecheckQuota asserts the zones in the project count, those under deletion
// included and a shared one left out.
func TestPrecheckQuota(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{"GET " + quotaPath: {projectQuota}, "GET /v2/zones": {zonesInUse(7), zonesInUse(8)}})
	gc := f.service(t, projectToken)
	if err := PrecheckQuota(t.Context(), gc, quotaPlan()); err != nil {
		t.Errorf("PrecheckQuota() with 7 zones in use = %v, want nil", err)
	}
	err := PrecheckQuota(t.Context(), gc, quotaPlan())
	if want := "zones need 3, available 2 (limit 10, used 8)"; err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Errorf("PrecheckQuota() with 8 zones in use = %v, want %q", err, want)
	}
	f.wantRequests(t, "GET "+quotaPath, "GET /v2/zones", "GET "+quotaPath, "GET /v2/zones")
	req := f.seen()[1]
	if req.query.Get("limit") != "1000" || req.query.Has("name") || len(req.header.Values("X-Auth-All-Projects")) != 0 {
		t.Errorf("listing sent %v and %v, want limit 1000, no name, and no X-Auth-All-Projects", req.query, req.header)
	}
}

func TestPrecheckLimitsIgnoresExistingZones(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{"GET " + quotaPath: {projectQuota, {200, `{"zones":2,"zone_recordsets":500,"zone_records":500,"recordset_records":20}`}}})
	gc := f.service(t, projectToken)
	if err := PrecheckLimits(t.Context(), gc, quotaPlan()); err != nil {
		t.Errorf("PrecheckLimits() = %v, want nil", err)
	}
	if err := PrecheckLimits(t.Context(), gc, quotaPlan()); err == nil || !strings.HasSuffix(err.Error(), "zones need 3, quota 2") {
		t.Errorf("PrecheckLimits() of an oversized plan = %v, want the zones named", err)
	}
	f.wantRequests(t, "GET "+quotaPath, "GET "+quotaPath)
}

func TestPrecheckQuotaEmptyPlan(t *testing.T) {
	f := newFakeAPI(t, nil)
	if err := PrecheckQuota(t.Context(), f.service(t, projectToken), &plan.Plan{}); err != nil {
		t.Errorf("PrecheckQuota() of an empty plan = %v, want nil", err)
	}
	f.wantRequests(t)
}

// TestPrecheckQuotaDenied asserts a 403 from either read skips the check with a
// warning, whatever the other one said.
func TestPrecheckQuotaDenied(t *testing.T) {
	denied := reply{403, `{"code":403,"type":"forbidden"}`}
	for name, replies := range map[string]map[string][]reply{
		"quota": {"GET " + quotaPath: {denied}},
		"zones": {"GET " + quotaPath: {projectQuota}, "GET /v2/zones": {denied}},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			f := newFakeAPI(t, replies)
			if err := PrecheckQuota(t.Context(), f.service(t, projectToken), quotaPlan()); err != nil {
				t.Errorf("PrecheckQuota() = %v, want nil", err)
			}
			if !strings.Contains(logs.String(), "quota pre-check skipped: quota read denied") {
				t.Errorf("log %q does not say that the check was skipped", logs)
			}
		})
	}
}

func TestPrecheckQuotaWithoutProjectID(t *testing.T) {
	for name, token := range map[string]map[string]any{"no auth result": nil, "domain token": domainToken} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			f := newFakeAPI(t, nil)
			if err := PrecheckQuota(t.Context(), f.service(t, token), quotaPlan()); err != nil {
				t.Errorf("PrecheckQuota() = %v, want nil", err)
			}
			f.wantRequests(t)
			if !strings.Contains(logs.String(), "quota pre-check skipped: project id unavailable from auth result") {
				t.Errorf("log %q does not say that the check was skipped", logs)
			}
		})
	}
}

// TestPrecheckQuotaReadFailure asserts any other failed read ends the run before
// it creates anything, and so does a null answer, which gophercloud decodes into
// no quota at all.
func TestPrecheckQuotaReadFailure(t *testing.T) {
	const prefix = "reading Designate quotas for pre-check: "
	check := func(ctx context.Context, gc *gophercloud.ServiceClient, wantStatus int, want string) {
		t.Helper()
		err := PrecheckQuota(ctx, gc, quotaPlan())
		if err == nil || !strings.HasPrefix(err.Error(), prefix+want) || httpStatus(err) != wantStatus {
			t.Errorf("PrecheckQuota() = %v, want an error starting with %q that wraps status %d", err, prefix+want, wantStatus)
		}
	}
	f := newFakeAPI(t, map[string][]reply{"GET " + quotaPath: {unavailable}})
	check(t.Context(), f.service(t, projectToken), 503, "")
	f = newFakeAPI(t, map[string][]reply{"GET " + quotaPath: {projectQuota}, "GET /v2/zones": {unavailable}})
	check(t.Context(), f.service(t, projectToken), 503, "")
	f = newFakeAPI(t, map[string][]reply{"GET " + quotaPath: {{200, "null"}}})
	check(t.Context(), f.service(t, projectToken), 0, "response carries no quota object")
	f.wantRequests(t, "GET "+quotaPath)
}
