package designate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/B42Labs/dizzy/internal/resource"
)

// foundZone is the zone an earlier create of plannedZone left, and foundRS the
// recordset one of plannedRS did, with its records in another order.
var (
	foundZone = zoneJSON("z1", zoneName, "PENDING", "CREATE", zoneStamp)
	foundRS   = rsJSON("r1", recordsetName, "PENDING", "CREATE", rsStamp, 300, "192.0.2.2", "192.0.2.1")
)

// TestCreateAdoptsZoneAfter503 asserts a create that landed although it was
// answered with a 503, or with nothing at all, is found by its name and not
// posted a second time.
func TestCreateAdoptsZoneAfter503(t *testing.T) {
	for name, tc := range map[string]struct {
		lost    reply
		errKind string
	}{
		"503":             {unavailable, "http_503"},
		"lost connection": {reply{}, "other"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAPI(t, map[string][]reply{
				"POST /v2/zones": {tc.lost},
				"GET /v2/zones":  {list("zones", foundZone)},
			})
			c, m := f.client(t)
			got, err := c.CreateZone(t.Context(), plannedZone, "dizzy.test.")
			if err != nil || got != zone {
				t.Fatalf("CreateZone() = %+v, %v, want %+v", got, err, zone)
			}
			f.wantRequests(t, "POST /v2/zones", "GET /v2/zones")
			if q := f.seen()[1].query; q.Get("name") != zoneName || q.Get("limit") != "1000" {
				t.Errorf("lookup asked for %v, want the exact name and limit 1000", q)
			}
			if got, want := sampled(m), "zone 2/1 "+tc.errKind+"=1"; got != want {
				t.Errorf("samples = %q, want the failed create and the list: %q", got, want)
			}
		})
	}
}

// TestCreateAdoptsRecordsetAfter409 asserts a duplicate is taken for what an
// earlier create left, and that one without a match keeps the 409 and does not
// go pending.
func TestCreateAdoptsRecordsetAfter409(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{
		"POST " + rsListPath: {{409, duplicate}},
		"GET " + rsListPath:  {list("recordsets", foundRS), emptyRecords, unavailable},
	})
	c, m := f.client(t)
	got, err := c.CreateRecordset(t.Context(), plannedRS, "z1", "dizzy.test.")
	if err != nil || got != rs1 {
		t.Fatalf("CreateRecordset() = %+v, %v, want %+v", got, err, rs1)
	}
	if q := f.seen()[1].query; q.Get("name") != recordsetName || q.Get("type") != "A" || q.Get("limit") != "1000" {
		t.Errorf("lookup asked for %v, want the exact name, the type, and limit 1000", q)
	}
	if got, want := sampled(m), "recordset 2/1 http_409=1"; got != want {
		t.Errorf("samples = %q, want %q", got, want)
	}

	for _, lookup := range []string{"without a match", "that fails"} {
		_, err := c.CreateRecordset(t.Context(), plannedRS, "z1", "dizzy.test.")
		if httpStatus(err) != 409 || IsRetryable(err) {
			t.Errorf("CreateRecordset() with a lookup %s = %v, want the 409, not retryable", lookup, err)
		}
		if len(c.pending) != 0 {
			t.Errorf("a lookup %s left %v pending, want nothing", lookup, c.pending)
		}
	}
	f.wantRequests(t, "POST "+rsListPath, "GET "+rsListPath, "POST "+rsListPath, "GET "+rsListPath, "POST "+rsListPath, "GET "+rsListPath)
}

// TestCreateKeepsLostZonePending asserts the next create of a name looks for an
// object the first lookup did not find yet before it posts, and that it posts
// when the object never shows up.
func TestCreateKeepsLostZonePending(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{
		"POST /v2/zones": {unavailable, {202, zoneJSON("z2", zoneName, "PENDING", "CREATE", zoneStamp)}},
		"GET /v2/zones":  {emptyZones, list("zones", foundZone)},
	})
	c, _ := f.client(t)
	if _, err := c.CreateZone(t.Context(), plannedZone, "dizzy.test."); !IsRetryable(err) {
		t.Fatalf("first CreateZone() = %v, want the retryable 503", err)
	}
	if got, err := c.CreateZone(t.Context(), plannedZone, "dizzy.test."); err != nil || got != zone {
		t.Fatalf("second CreateZone() = %+v, %v, want %+v", got, err, zone)
	}
	f.wantRequests(t, "POST /v2/zones", "GET /v2/zones", "GET /v2/zones")
	if len(c.pending) != 0 {
		t.Errorf("pending after the adoption = %v, want nothing", c.pending)
	}

	f = newFakeAPI(t, map[string][]reply{
		"POST /v2/zones": {unavailable, {202, zoneJSON("z2", zoneName, "PENDING", "CREATE", zoneStamp)}},
		"GET /v2/zones":  {emptyZones},
	})
	c, _ = f.client(t)
	if _, err := c.CreateZone(t.Context(), plannedZone, "dizzy.test."); err == nil {
		t.Fatal("first CreateZone() = nil, want the 503")
	}
	if got, err := c.CreateZone(t.Context(), plannedZone, "dizzy.test."); err != nil || got.ID != "z2" {
		t.Errorf("second CreateZone() = %+v, %v, want the zone it posted", got, err)
	}
	f.wantRequests(t, "POST /v2/zones", "GET /v2/zones", "GET /v2/zones", "POST /v2/zones")
}

// TestCreateRefusalIssuesNoLookup asserts an answer that says nothing was
// created is returned as it is, a 413 as a quota error.
func TestCreateRefusalIssuesNoLookup(t *testing.T) {
	for _, tc := range []struct {
		reply     reply
		wantQuota bool
	}{
		{reply{400, `{"code":400,"type":"invalid_object"}`}, false},
		{reply{403, `{"code":403,"type":"forbidden"}`}, false},
		{reply{413, overQuota}, true},
	} {
		f := newFakeAPI(t, map[string][]reply{"POST /v2/zones": {tc.reply}, "POST " + rsListPath: {tc.reply}})
		c, _ := f.client(t)
		_, zoneErr := c.CreateZone(t.Context(), plannedZone, "dizzy.test.")
		_, rsErr := c.CreateRecordset(t.Context(), plannedRS, "z1", "dizzy.test.")
		for _, err := range []error{zoneErr, rsErr} {
			if httpStatus(err) != tc.reply.status || errors.Is(err, ErrQuota) != tc.wantQuota || IsRetryable(err) {
				t.Errorf("create answered with %d returned %v, want that status, quota %v, not retryable", tc.reply.status, err, tc.wantQuota)
			}
		}
		f.wantRequests(t, "POST /v2/zones", "POST "+rsListPath)
		if len(c.pending) != 0 {
			t.Errorf("%d left %v pending, want nothing", tc.reply.status, c.pending)
		}
	}
}

// TestCreatePendingLookupFailureDoesNotPost asserts a create whose earlier
// attempt was lost fails without a post while it cannot be looked up, stays
// retryable, and stays pending.
func TestCreatePendingLookupFailureDoesNotPost(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{
		"POST /v2/zones": {unavailable},
		"GET /v2/zones":  {unavailable, unavailable, list("zones", foundZone)},
	})
	c, _ := f.client(t)
	if _, err := c.CreateZone(t.Context(), plannedZone, "dizzy.test."); err == nil {
		t.Fatal("first CreateZone() = nil, want the 503")
	}
	_, err := c.CreateZone(t.Context(), plannedZone, "dizzy.test.")
	if !IsRetryable(err) || !strings.Contains(err.Error(), "looking up an earlier create whose answer was lost") {
		t.Errorf("second CreateZone() = %v, want the retryable lookup error", err)
	}
	f.wantRequests(t, "POST /v2/zones", "GET /v2/zones", "GET /v2/zones")
	if got, err := c.CreateZone(t.Context(), plannedZone, "dizzy.test."); err != nil || got != zone {
		t.Errorf("third CreateZone() = %+v, %v, want %+v", got, err, zone)
	}
}

// TestCreateWithDoneContextSkipsLookup asserts a create cut off by its context
// goes pending without a lookup, which the context would cut off too.
func TestCreateWithDoneContextSkipsLookup(t *testing.T) {
	f := newFakeAPI(t, nil)
	c, _ := f.client(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.CreateZone(ctx, plannedZone, "dizzy.test."); !errors.Is(err, context.Canceled) {
		t.Errorf("CreateZone() = %v, want context.Canceled", err)
	}
	f.wantRequests(t)
	if len(c.pending) != 1 {
		t.Errorf("pending = %v, want the zone", c.pending)
	}
}

// TestAdoptIgnoresForeignObjects asserts only an object that is certainly what
// the lost create left is adopted: with the name, the run's stamp, no delete
// under way, in the token's project, and for a recordset with the planned type,
// records, and TTL.
func TestAdoptIgnoresForeignObjects(t *testing.T) {
	check := func(t *testing.T, key, listing string, create func(*Client) (resource.Resource, error), item string, wantAdopted bool) {
		t.Helper()
		f := newFakeAPI(t, map[string][]reply{"POST " + listing: {unavailable}, "GET " + listing: {list(key, item)}})
		c, _ := f.client(t)
		got, err := create(c)
		if adopted := err == nil; adopted != wantAdopted {
			t.Errorf("create = %+v, %v, want adopted = %v", got, err, wantAdopted)
		}
	}
	createZone := func(c *Client) (resource.Resource, error) {
		return c.CreateZone(t.Context(), plannedZone, "dizzy.test.")
	}
	createRS := func(c *Client) (resource.Resource, error) {
		return c.CreateRecordset(t.Context(), plannedRS, "z1", "dizzy.test.")
	}

	for name, tc := range map[string]struct {
		item string
		want bool
	}{
		"the run's own":  {foundZone, true},
		"already ACTIVE": {zoneJSON("z1", zoneName, "ACTIVE", "NONE", zoneStamp), true},
		"another name":   {zoneJSON("z1", "x."+zoneName, "PENDING", "CREATE", zoneStamp), false},
		"no stamp":       {zoneJSON("z1", zoneName, "ACTIVE", "NONE", ""), false},
		"another run":    {zoneJSON("z1", zoneName, "ACTIVE", "NONE", "dizzy:run=0badcafe dizzy:type=zone"), false},
		"under deletion": {zoneJSON("z1", zoneName, "PENDING", "DELETE", zoneStamp), false},
		"other project":  {projectZoneJSON("proj-2", "z1", zoneName, "ACTIVE", "NONE", zoneStamp), false},
	} {
		t.Run("zone/"+name, func(t *testing.T) { check(t, "zones", "/v2/zones", createZone, tc.item, tc.want) })
	}
	for name, tc := range map[string]struct {
		item string
		want bool
	}{
		"the run's own":  {foundRS, true},
		"another name":   {rsJSON("r1", "x."+recordsetName, "ACTIVE", "NONE", rsStamp, 300, "192.0.2.1", "192.0.2.2"), false},
		"another type":   {strings.Replace(foundRS, `"type":"A"`, `"type":"AAAA"`, 1), false},
		"no stamp":       {rsJSON("r1", recordsetName, "ACTIVE", "NONE", "", 300, "192.0.2.1", "192.0.2.2"), false},
		"under deletion": {rsJSON("r1", recordsetName, "PENDING", "DELETE", rsStamp, 300, "192.0.2.1", "192.0.2.2"), false},
		"another TTL":    {rsJSON("r1", recordsetName, "ACTIVE", "NONE", rsStamp, 301, "192.0.2.1", "192.0.2.2"), false},
		"other records":  {rsJSON("r1", recordsetName, "ACTIVE", "NONE", rsStamp, 300, "192.0.2.1", "192.0.2.3"), false},
		"fewer records":  {rsJSON("r1", recordsetName, "ACTIVE", "NONE", rsStamp, 300, "192.0.2.1"), false},
		"one twice":      {rsJSON("r1", recordsetName, "ACTIVE", "NONE", rsStamp, 300, "192.0.2.1", "192.0.2.1"), false},
		"broken records": {rsJSON("r1", recordsetName, "ACTIVE", "NONE", rsStamp, 300, "192.0.2.1", "x"), false},
	} {
		t.Run("recordset/"+name, func(t *testing.T) { check(t, "recordsets", rsListPath, createRS, tc.item, tc.want) })
	}

	// A token that names no project cannot tell, so the name and the stamp decide.
	f := newFakeAPI(t, map[string][]reply{
		"POST /v2/zones": {unavailable},
		"GET /v2/zones":  {list("zones", projectZoneJSON("proj-2", "z1", zoneName, "ACTIVE", "NONE", zoneStamp))},
	})
	c, _ := f.client(t)
	c.gc = f.service(t, nil)
	if got, err := createZone(c); err != nil || got != zone {
		t.Errorf("CreateZone() without a project = %+v, %v, want %+v", got, err, zone)
	}
}
