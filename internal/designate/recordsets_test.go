package designate

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// TestCreateRecordsetRequest pins what a recordset create sends.
func TestCreateRecordsetRequest(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{"POST " + rsListPath: {{202, foundRS}}})
	c, m := f.client(t)
	got, err := c.CreateRecordset(t.Context(), plannedRS, "z1", "dizzy.test.")
	if err != nil || got != rs1 {
		t.Fatalf("CreateRecordset() = %+v, %v, want %+v", got, err, rs1)
	}
	want := map[string]any{"name": recordsetName, "type": "A", "ttl": 300.0, "records": []any{"192.0.2.1", "192.0.2.2"}, "description": rsStamp}
	req := f.seen()[0]
	if body := decode(t, req.body); !reflect.DeepEqual(body, want) {
		t.Errorf("body = %v, want %v", body, want)
	}
	if h := req.header.Values("X-Auth-All-Projects"); len(h) != 0 {
		t.Errorf("X-Auth-All-Projects = %q, want none", h)
	}
	if got, want := sampled(m), "recordset 1/0"; got != want {
		t.Errorf("samples = %q, want %q", got, want)
	}
}

// TestUpdateRecordsetKeepsStamp asserts an update sends only the TTL and the
// records, since a description it left empty would clear the stamp, and that its
// errors are told apart like those of a create.
func TestUpdateRecordsetKeepsStamp(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{"PUT " + rsPath: {{202, foundRS}, {413, overQuota}, unavailable}})
	c, m := f.client(t)
	want := plan.Recordset{Name: plannedRS.Name, Type: "A", TTL: 600, Records: []string{"192.0.2.9"}}
	if err := c.UpdateRecordset(t.Context(), rs1, "z1", want); err != nil {
		t.Fatalf("UpdateRecordset() = %v, want nil", err)
	}
	if body := decode(t, f.seen()[0].body); !reflect.DeepEqual(body, map[string]any{"ttl": 600.0, "records": []any{"192.0.2.9"}}) {
		t.Errorf("body = %v, want ttl and records alone", body)
	}
	if err := c.UpdateRecordset(t.Context(), rs1, "z1", want); !errors.Is(err, ErrQuota) || !strings.Contains(err.Error(), `updating recordset "zone-0001-rs-0001"`) {
		t.Errorf("UpdateRecordset() over quota = %v, want ErrQuota with the recordset", err)
	}
	if err := c.UpdateRecordset(t.Context(), rs1, "z1", want); !IsRetryable(err) {
		t.Errorf("UpdateRecordset() through a 503 = %v, want it retryable", err)
	}
	if got, want := sampled(m), "recordset 3/2 http_503=1 quota=1"; got != want {
		t.Errorf("samples = %q, want %q", got, want)
	}
}

func TestWaitForRecordset(t *testing.T) {
	cases := activeWaits("recordset", recordsetName, func(status string) string {
		return rsJSON("r1", recordsetName, status, "CREATE", rsStamp, 300, "192.0.2.1")
	})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, rsPath, func(ctx context.Context, c *Client) error { return c.WaitForRecordset(ctx, rs1, "z1") })
		})
	}
}

func TestWaitForRecordsetError(t *testing.T) {
	errorWait("recordset", recordsetName, rsJSON("r1", recordsetName, "ERROR", "CREATE", rsStamp, 300, "192.0.2.1"), "recordset 0/1").
		run(t, rsPath, func(ctx context.Context, c *Client) error { return c.WaitForRecordset(ctx, rs1, "z1") })
}

func TestWaitForRecordsetGoneError(t *testing.T) {
	errorWait("recordset", recordsetName, rsJSON("r1", recordsetName, "ERROR", "DELETE", rsStamp, 300, "192.0.2.1"), "").
		run(t, rsPath, func(ctx context.Context, c *Client) error { return c.WaitForRecordsetGone(ctx, rs1, "z1") })
}

func TestWaitForRecordsetGone(t *testing.T) {
	for _, tc := range goneWaits(recordsetName, rsJSON("r1", recordsetName, "PENDING", "DELETE", rsStamp, 300, "192.0.2.1")) {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, rsPath, func(ctx context.Context, c *Client) error { return c.WaitForRecordsetGone(ctx, rs1, "z1") })
		})
	}
}

// writes returns a Write for each of the recordsets r1 to rn, all answered now.
func writes(n int) []Write {
	out := make([]Write, n)
	for i := range out {
		id := fmt.Sprintf("r%d", i+1)
		out[i] = Write{Recordset: resource.Resource{Kind: KindRecordset, Name: id + ".example.", ID: id}, Answered: time.Now()}
	}
	return out
}

// statuses renders a listing of the zone's SOA, which no wait asks about, and of
// the recordsets r1 on in the given statuses, leaving out an empty one.
func statuses(states ...string) reply {
	items := []string{rsJSON("soa", "example.", "PENDING", "UPDATE", "", 0, "x")}
	for i, status := range states {
		if status != "" {
			id := fmt.Sprintf("r%d", i+1)
			items = append(items, rsJSON(id, id+".example.", status, "CREATE", rsStamp, 300, "192.0.2.1"))
		}
	}
	return list("recordsets", items...)
}

// TestWaitForRecordsets asserts one wait covers all writes of a zone, polls
// through a 503 and through a recordset missing from the list, and ends with the
// zone's 404 or its deadline.
func TestWaitForRecordsets(t *testing.T) {
	for _, tc := range []waitCase{
		{name: "all ACTIVE at once", replies: []reply{statuses("ACTIVE", "ACTIVE", "ACTIVE")}, wantReady: "recordset 3/3"},
		{name: "one after another", replies: []reply{
			statuses("PENDING", "PENDING", "PENDING"), statuses("PENDING", "ACTIVE", "PENDING"), statuses("ACTIVE", "ACTIVE", "ACTIVE"),
		}, wantReady: "recordset 3/3"},
		// A write another run or an operator makes after the poll that saw r2 ACTIVE
		// does not send the wait back.
		{name: "ACTIVE counts once", replies: []reply{
			statuses("PENDING", "ACTIVE", "PENDING"), statuses("ACTIVE", "PENDING", "ACTIVE"),
		}, wantReady: "recordset 3/3"},
		{name: "polls through a 503", replies: []reply{unavailable, statuses("ACTIVE", "ACTIVE", "ACTIVE")}, wantReady: "recordset 3/3"},
		{name: "polls through a missing recordset", replies: []reply{
			statuses("ACTIVE", "", "ACTIVE"), statuses("ACTIVE", "ACTIVE", "ACTIVE"),
		}, wantReady: "recordset 3/3"},
		{name: "404", replies: []reply{statuses("ACTIVE", "PENDING", "PENDING"), notFound},
			wantStatus: 404, wantIn: []string{"zone z1 is gone"}, wantReady: "recordset 1/3"},
		{name: "still PENDING at the deadline", replies: []reply{statuses("ACTIVE", "PENDING", "")}, timeout: 150 * time.Millisecond,
			wantErr: context.DeadlineExceeded, wantIn: []string{"zone z1", "2 not ACTIVE, among them r2.example."}, wantReady: "recordset 1/3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, rsListPath, func(ctx context.Context, c *Client) error {
				active, err := c.WaitForRecordsets(ctx, "z1", writes(3))
				if err == nil && len(active) != 3 || err != nil && active != nil {
					t.Errorf("%d times with error %v, want 3 without one and none with one", len(active), err)
				}
				return err
			})
		})
	}
}

// TestWaitForRecordsetsError asserts an ERROR ends the wait of the whole zone
// and names the recordset, while those already ACTIVE, in the same poll as well,
// keep their time-to-ready.
func TestWaitForRecordsetsError(t *testing.T) {
	waitCase{
		replies: []reply{statuses("ACTIVE", "PENDING", "PENDING", "PENDING"), statuses("ACTIVE", "ERROR", "ACTIVE", "PENDING")},
		wantErr: ErrPropagation, wantIn: []string{"r2.example.", "ERROR"},
		wantReady: "recordset 2/4", wantSamples: "recordset 1/1 propagation_error=1",
	}.run(t, rsListPath, func(ctx context.Context, c *Client) error {
		_, err := c.WaitForRecordsets(ctx, "z1", writes(4))
		return err
	})
}

func TestWaitForRecordsetsEmpty(t *testing.T) {
	f := newFakeAPI(t, nil)
	c, m := f.client(t)
	if active, err := c.WaitForRecordsets(t.Context(), "z1", nil); err != nil || len(active) != 0 {
		t.Errorf("WaitForRecordsets() without writes = %v, %v, want none", active, err)
	}
	f.wantRequests(t)
	if got := readiness(m); got != "" {
		t.Errorf("time-to-ready = %q, want none", got)
	}
}

// TestWaitForRecordsetsReadiness asserts each write's time-to-ready runs from its
// own answer to the poll that first saw it ACTIVE, which is also the time the
// wait returns for it.
func TestWaitForRecordsetsReadiness(t *testing.T) {
	ctx := fastPolls(t)
	f := newFakeAPI(t, map[string][]reply{
		"GET " + rsListPath: {statuses("PENDING", "ACTIVE", "PENDING"), statuses("ACTIVE", "ACTIVE", "ACTIVE")},
	})
	c, m := f.client(t)
	start := time.Now()
	ws := writes(3)
	ws[0].Answered = start.Add(-30 * time.Second)
	ws[1].Answered = start.Add(-10 * time.Second)
	ws[2].Answered = start.Add(-20 * time.Second)
	active, err := c.WaitForRecordsets(ctx, "z1", ws)
	if err != nil {
		t.Fatalf("WaitForRecordsets() = %v, want nil", err)
	}
	if !active[0].Equal(active[2]) || !active[1].Before(active[0]) || active[1].Before(start) {
		t.Errorf("times = %v, want the second write first and the other two together", active)
	}
	r := m.Aggregate(time.Second).Readiness
	if len(r) != 1 || r[0].Type != "recordset" || r[0].Count != 3 || r[0].OK != 3 {
		t.Fatalf("time-to-ready = %+v, want 3 recordset samples", r)
	}
	// The collector keeps the shortest and the longest exactly and the median to
	// within a few percent.
	for _, d := range []struct{ got, want, tolerance time.Duration }{
		{r[0].Latency.Min, active[1].Sub(ws[1].Answered), 0},
		{r[0].Latency.Median, active[2].Sub(ws[2].Answered), time.Second},
		{r[0].Latency.Max, active[0].Sub(ws[0].Answered), 0},
	} {
		if (d.got - d.want).Abs() > d.tolerance {
			t.Errorf("time-to-ready %v, want %v", d.got, d.want)
		}
	}
}

func TestDeleteRecordset(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{"DELETE " + rsPath: {{202, ""}, notFound}})
	c, m := f.client(t)
	if err := c.DeleteRecordset(t.Context(), rs1, "z1"); err != nil {
		t.Errorf("DeleteRecordset() = %v, want nil", err)
	}
	if err := c.DeleteRecordset(t.Context(), rs1, "z1"); !IsNotFound(err) {
		t.Errorf("DeleteRecordset() of a gone recordset = %v, want the 404", err)
	}
	if got, want := sampled(m), "recordset 2/1 http_404=1"; got != want {
		t.Errorf("samples = %q, want %q", got, want)
	}
}
