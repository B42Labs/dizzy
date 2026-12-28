package designate

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/B42Labs/dizzy/internal/resource"
)

// decode returns the JSON object of a request body.
func decode(t *testing.T, body string) map[string]any {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decoding request body %q: %v", body, err)
	}
	return got
}

// TestCreateZoneRequest pins what a zone create sends: no TTL, no attributes,
// and no header that would reach beyond the token's project.
func TestCreateZoneRequest(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{"POST /v2/zones": {{202, foundZone}}})
	c, m := f.client(t)
	got, err := c.CreateZone(t.Context(), plannedZone, "dizzy.test.")
	if err != nil || got != zone {
		t.Fatalf("CreateZone() = %+v, %v, want %+v", got, err, zone)
	}
	want := map[string]any{"name": zoneName, "type": "PRIMARY", "email": "hostmaster@example.com", "description": zoneStamp}
	req := f.seen()[0]
	if body := decode(t, req.body); !reflect.DeepEqual(body, want) {
		t.Errorf("body = %v, want %v", body, want)
	}
	if h := req.header.Values("X-Auth-All-Projects"); len(h) != 0 {
		t.Errorf("X-Auth-All-Projects = %q, want none", h)
	}
	if got, want := sampled(m), "zone 1/0"; got != want {
		t.Errorf("samples = %q, want %q", got, want)
	}
}

// waitCase is one way a wait for ACTIVE ends, for the object its polls read.
type waitCase struct {
	name    string
	replies []reply
	timeout time.Duration // of the context; 0 for one that does not run out
	// wantErr is what the error wraps, nil for none, and wantIn what it holds.
	wantErr     error
	wantIn      []string
	wantStatus  int
	wantReady   string
	wantSamples string
}

// activeWaits are the ends WaitForZone and WaitForRecordset share. render
// returns the polled object in a status, and kind and name are its own.
func activeWaits(kind, name string, render func(status string) string) []waitCase {
	pending, active := reply{200, render("PENDING")}, reply{200, render("ACTIVE")}
	return []waitCase{
		{name: "ACTIVE at once", replies: []reply{active}, wantReady: kind + " 1/1"},
		{name: "PENDING, then ACTIVE", replies: []reply{pending, pending, active}, wantReady: kind + " 1/1"},
		{name: "polls through a 503", replies: []reply{unavailable, pending, unavailable, active}, wantReady: kind + " 1/1"},
		{name: "polls through a lost connection", replies: []reply{{}, active}, wantReady: kind + " 1/1"},
		{name: "404", replies: []reply{pending, notFound}, wantStatus: 404, wantIn: []string{name, "is gone"}, wantReady: kind + " 0/1"},
		{name: "still PENDING at the deadline", replies: []reply{pending}, timeout: 150 * time.Millisecond,
			wantErr: context.DeadlineExceeded, wantIn: []string{name, "last seen: PENDING"}, wantReady: kind + " 0/1"},
		{name: "503 until the deadline", replies: []reply{unavailable}, timeout: 150 * time.Millisecond,
			wantErr: context.DeadlineExceeded, wantIn: []string{name, "503"}, wantReady: kind + " 0/1"},
	}
}

// run checks one wait against its case.
func (tc waitCase) run(t *testing.T, path string, wait func(context.Context, *Client) error) {
	t.Helper()
	ctx := fastPolls(t)
	if tc.timeout > 0 {
		ctx = deadline(t, tc.timeout)
	}
	f := newFakeAPI(t, map[string][]reply{"GET " + path: tc.replies})
	c, m := f.client(t)
	err := wait(ctx, c)
	switch {
	case tc.wantErr == nil && tc.wantStatus == 0:
		if err != nil {
			t.Errorf("wait = %v, want nil", err)
		}
	case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
		t.Errorf("wait = %v, want it to wrap %v", err, tc.wantErr)
	case tc.wantStatus != 0 && httpStatus(err) != tc.wantStatus:
		t.Errorf("wait = %v, want it to wrap a %d", err, tc.wantStatus)
	}
	for _, want := range tc.wantIn {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("wait = %v, want it to name %q", err, want)
		}
	}
	if got := readiness(m); got != tc.wantReady {
		t.Errorf("time-to-ready = %q, want %q", got, tc.wantReady)
	}
	if got := sampled(m); got != tc.wantSamples {
		t.Errorf("samples = %q, want %q", got, tc.wantSamples)
	}
}

func TestWaitForZone(t *testing.T) {
	cases := activeWaits("zone", zoneName, func(status string) string { return zoneJSON("z1", zoneName, status, "CREATE", zoneStamp) })
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, zonePath, func(ctx context.Context, c *Client) error { return c.WaitForZone(ctx, zone) })
		})
	}
}

// errorWait is the end every wait shares: an ERROR ends it at the first poll
// that sees it, which is recorded as one failed operation.
func errorWait(kind, name, body, wantReady string) waitCase {
	return waitCase{
		name: "ERROR", replies: []reply{{200, strings.Replace(body, `"ERROR"`, `"PENDING"`, 1)}, {200, body}},
		wantErr: ErrPropagation, wantIn: []string{name, "ERROR"},
		wantReady: wantReady, wantSamples: kind + " 1/1 propagation_error=1",
	}
}

func TestWaitForZoneError(t *testing.T) {
	errorWait("zone", zoneName, zoneJSON("z1", zoneName, "ERROR", "CREATE", zoneStamp), "zone 0/1").
		run(t, zonePath, func(ctx context.Context, c *Client) error { return c.WaitForZone(ctx, zone) })
}

func TestWaitForZoneGoneError(t *testing.T) {
	errorWait("zone", zoneName, zoneJSON("z1", zoneName, "ERROR", "DELETE", zoneStamp), "").
		run(t, zonePath, func(ctx context.Context, c *Client) error { return c.WaitForZoneGone(ctx, zone) })
}

// goneWaits are the ends WaitForZoneGone and WaitForRecordsetGone share. None
// records a time-to-ready.
func goneWaits(name, body string) []waitCase {
	pending := reply{200, body}
	return []waitCase{
		{name: "404", replies: []reply{pending, unavailable, pending, notFound}},
		{name: "still there at the deadline", replies: []reply{pending}, timeout: 150 * time.Millisecond,
			wantErr: context.DeadlineExceeded, wantIn: []string{name, "last seen: PENDING"}},
	}
}

func TestWaitForZoneGone(t *testing.T) {
	for _, tc := range goneWaits(zoneName, zoneJSON("z1", zoneName, "PENDING", "DELETE", zoneStamp)) {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, zonePath, func(ctx context.Context, c *Client) error { return c.WaitForZoneGone(ctx, zone) })
		})
	}
}

// TestWaitCanceled asserts a cancel ends a wait at once and is returned as one.
func TestWaitCanceled(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{"GET " + zonePath: {{200, zoneJSON("z1", zoneName, "PENDING", "CREATE", zoneStamp)}}})
	c, _ := f.client(t)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	if err := c.WaitForZone(ctx, zone); !errors.Is(err, context.Canceled) {
		t.Errorf("WaitForZone() = %v, want context.Canceled", err)
	}
}

func TestDeleteZone(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{
		"DELETE " + zonePath: {{202, zoneJSON("z1", zoneName, "PENDING", "DELETE", zoneStamp)}, notFound},
	})
	c, m := f.client(t)
	if err := c.DeleteZone(t.Context(), zone); err != nil {
		t.Errorf("DeleteZone() = %v, want nil", err)
	}
	if err := c.DeleteZone(t.Context(), zone); !IsNotFound(err) {
		t.Errorf("DeleteZone() of a gone zone = %v, want the 404", err)
	}
	if got, want := sampled(m), "zone 2/1 http_404=1"; got != want {
		t.Errorf("samples = %q, want %q", got, want)
	}
}

// TestObserve asserts both observers return the live status, read a 404 as gone,
// and return any other error, and that Observe refuses what it cannot read.
func TestObserve(t *testing.T) {
	for _, tc := range []struct {
		path, body string
		observe    func(*Client) (string, bool, error)
	}{
		{zonePath, zoneJSON("z1", zoneName, "ACTIVE", "NONE", zoneStamp),
			func(c *Client) (string, bool, error) { return c.Observe(t.Context(), zone) }},
		{rsPath, rsJSON("r1", recordsetName, "ACTIVE", "NONE", rsStamp, 300, "192.0.2.1"),
			func(c *Client) (string, bool, error) { return c.ObserveRecordset(t.Context(), rs1, "z1") }},
	} {
		c, _ := newFakeAPI(t, map[string][]reply{"GET " + tc.path: {{200, tc.body}, notFound, unavailable}}).client(t)
		if status, exists, err := tc.observe(c); status != "ACTIVE" || !exists || err != nil {
			t.Errorf("observing %s = %q, %v, %v, want ACTIVE, true, nil", tc.path, status, exists, err)
		}
		if status, exists, err := tc.observe(c); status != "" || exists || err != nil {
			t.Errorf("observing a gone %s = %q, %v, %v, want \"\", false, nil", tc.path, status, exists, err)
		}
		if _, exists, err := tc.observe(c); exists || httpStatus(err) != 503 {
			t.Errorf("observing %s through a 503 = %v, %v, want false and the 503", tc.path, exists, err)
		}
	}

	f := newFakeAPI(t, nil)
	c, _ := f.client(t)
	for _, tc := range []struct {
		r    resource.Resource
		want string
	}{
		{rs1, `observing recordset "zone-0001-rs-0001" needs its zone; use ObserveRecordset`},
		{resource.Resource{Kind: "volume"}, `observe not supported for kind "volume"`},
	} {
		if _, _, err := c.Observe(t.Context(), tc.r); err == nil || err.Error() != tc.want {
			t.Errorf("Observe(%s) = %v, want %q", tc.r.Kind, err, tc.want)
		}
	}
	f.wantRequests(t)
}

// mixedZones is a listing with zones of several owners, as a server that ignores
// the name filter answers it.
var mixedZones = list("zones",
	zoneJSON("z1", zoneName, "ACTIVE", "NONE", zoneStamp),
	zoneJSON("z2", "dizzy-a1b2c3d4-zone-0002.example.org.", "PENDING", "DELETE", zoneStamp),
	zoneJSON("z3", "dizzy-0badcafe-zone-0001.dizzy.test.", "ACTIVE", "NONE", "dizzy:run=0badcafe dizzy:type=zone"),
	zoneJSON("z4", "dizzy-a1b2c3d4-notes.dizzy.test.", "ACTIVE", "NONE", "kept by hand"),
	zoneJSON("z5", "customer.example.org.", "ACTIVE", "NONE", ""),
	projectZoneJSON("proj-2", "z6", "dizzy-a1b2c3d4-zone-0003.dizzy.test.", "ACTIVE", "NONE", zoneStamp),
	projectZoneJSON("proj-2", "z7", "dizzy-a1b2c3d4-shared.dizzy.test.", "ACTIVE", "NONE", ""),
)

// ids returns the IDs of rs.
func ids(rs []resource.Resource) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.ID)
	}
	return out
}

// TestListZonesByRun asserts the listing keeps the run's own zones, whatever
// suffix they used, leaves an unstamped one with a warning, says nothing about
// those of another project, and refuses an invalid run id without a request.
func TestListZonesByRun(t *testing.T) {
	logs := captureLog(t)
	f := newFakeAPI(t, map[string][]reply{"GET /v2/zones": {mixedZones}})
	c, _ := f.client(t)
	got, err := c.ListZonesByRun(t.Context(), testRun)
	if err != nil || !slices.Equal(ids(got), []string{"z1", "z2"}) {
		t.Errorf("ListZonesByRun() = %v, %v, want z1 and z2", got, err)
	}
	if want := (resource.Resource{Kind: KindZone, Name: zoneName, ID: "z1"}); len(got) == 0 || got[0] != want {
		t.Errorf("first zone = %+v, want %+v", got, want)
	}
	req := f.seen()[0]
	if req.query.Get("name") != "dizzy-a1b2c3d4-*" || req.query.Get("limit") != "1000" || len(req.header.Values("X-Auth-All-Projects")) != 0 {
		t.Errorf("listing sent %v and %v, want the run's name, limit 1000, and no X-Auth-All-Projects", req.query, req.header)
	}
	if n := strings.Count(logs.String(), "leaving a zone without dizzy's stamp"); n != 1 || !strings.Contains(logs.String(), "name=dizzy-a1b2c3d4-notes.dizzy.test. id=z4") {
		t.Errorf("%d warnings, want one that names z4:\n%s", n, logs)
	}

	// Without a project in the token, the name and the stamp decide.
	c.gc = f.service(t, nil)
	if got, err := c.ListZonesByRun(t.Context(), testRun); err != nil || !slices.Equal(ids(got), []string{"z1", "z2", "z6"}) {
		t.Errorf("ListZonesByRun() without a project = %v, %v, want z1, z2, and z6", got, err)
	}

	f = newFakeAPI(t, map[string][]reply{"GET /v2/zones": {unavailable}})
	c, _ = f.client(t)
	for _, id := range []string{"", "*", "a1b2c3d", "A1B2C3D4"} {
		if _, err := c.ListZonesByRun(t.Context(), id); err == nil || !strings.Contains(err.Error(), "invalid run id") {
			t.Errorf("ListZonesByRun(%q) = %v, want it refused", id, err)
		}
	}
	f.wantRequests(t)
	if _, err := c.ListZonesByRun(t.Context(), testRun); !IsRetryable(err) {
		t.Errorf("ListZonesByRun() through a 503 = %v, want it retryable", err)
	}
}

// TestListZonesByRunFollowsPages asserts a listing of more than one page is read
// to its end.
func TestListZonesByRunFollowsPages(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{})
	first := `{"zones":[` + foundZone + `],"links":{"self":"x","next":"` + f.srv.URL + `/v2/page2"}}`
	f.replies["GET /v2/zones"] = []reply{{200, first}}
	f.replies["GET /v2/page2"] = []reply{list("zones", zoneJSON("z2", "dizzy-a1b2c3d4-zone-0002.dizzy.test.", "ACTIVE", "NONE", zoneStamp))}
	c, m := f.client(t)
	if got, err := c.ListZonesByRun(t.Context(), testRun); err != nil || !slices.Equal(ids(got), []string{"z1", "z2"}) {
		t.Errorf("ListZonesByRun() = %v, %v, want z1 and z2", got, err)
	}
	if got, want := sampled(m), "zone 1/0"; got != want {
		t.Errorf("samples = %q, want one for the listing: %q", got, want)
	}
}

// TestListZonesByAnyRun asserts the sweep's listing keeps every stamped zone of
// the token's project and refuses a token that names none.
func TestListZonesByAnyRun(t *testing.T) {
	logs := captureLog(t)
	f := newFakeAPI(t, map[string][]reply{"GET /v2/zones": {mixedZones}})
	c, _ := f.client(t)
	if got, err := c.ListZonesByAnyRun(t.Context()); err != nil || !slices.Equal(ids(got), []string{"z1", "z2", "z3"}) {
		t.Errorf("ListZonesByAnyRun() = %v, %v, want z1, z2, and z3", got, err)
	}
	if q := f.seen()[0].query; q.Get("name") != "dizzy-*" {
		t.Errorf("listing asked for %v, want dizzy-*", q)
	}
	if n := strings.Count(logs.String(), "leaving a zone without dizzy's stamp"); n != 1 {
		t.Errorf("%d warnings, want one for z4:\n%s", n, logs)
	}

	for _, token := range []map[string]any{nil, domainToken} {
		c.gc = f.service(t, token)
		if _, err := c.ListZonesByAnyRun(t.Context()); !errors.Is(err, ErrNoProject) {
			t.Errorf("ListZonesByAnyRun() without a project = %v, want ErrNoProject", err)
		}
	}
	f.wantRequests(t, "GET /v2/zones")
}
