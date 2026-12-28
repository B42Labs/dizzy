package designategraph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gophercloud/gophercloud/v2"

	"github.com/B42Labs/dizzy/internal/chaos"
	"github.com/B42Labs/dizzy/internal/designate"
	"github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

func status(code int) error {
	return fmt.Errorf("calling: %w", gophercloud.ErrUnexpectedResponseCode{Actual: code})
}

// object is a zone or recordset the fake holds.
type object struct {
	logical string
	zoneID  string // of a recordset
	data    string // of a recordset: its TTL and records
	updated bool
}

// fakeDesignate is an in-process Designate that enforces the rules the churn
// graph relies on: a name is held by one object at a time, a recordset needs its
// zone, and a lookup finds what the last write left. It holds every call for a
// moment, so the calls of a run overlap. An error queued in fail under
// "verb:<logical>" answers one call each.
type fakeDesignate struct {
	mu     sync.Mutex
	nextID int
	live   map[string]object // by ID
	fail   map[string][]error
	calls  []string

	maxZones, maxRecordsets int
	orphaned                []string // deletes of a zone with live recordsets
}

func newFakeDesignate() *fakeDesignate {
	return &fakeDesignate{live: map[string]object{}, fail: map[string][]error{}}
}

// call runs effect as one call named op, unless ctx ends first or an error is
// queued for op.
func (f *fakeDesignate) call(ctx context.Context, op string, effect func() error) error {
	select {
	case <-time.After(50 * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, op)
	if q := f.fail[op]; len(q) > 0 {
		f.fail[op] = q[1:]
		return q[0]
	}
	return effect()
}

func data(rs plan.Recordset) string { return fmt.Sprint(rs.TTL, rs.Records) }

// create adds o and returns it as a resource of kind.
func (f *fakeDesignate) create(ctx context.Context, kind resource.Kind, o object) (r resource.Resource, err error) {
	err = f.call(ctx, "create:"+o.logical, func() error {
		if _, ok := f.live[o.zoneID]; o.zoneID != "" && !ok {
			return status(404)
		}
		counts := map[bool]int{}
		for _, other := range f.live {
			if other.logical == o.logical {
				return status(409)
			}
			counts[other.zoneID == ""]++
		}
		counts[o.zoneID == ""]++
		f.maxZones, f.maxRecordsets = max(f.maxZones, counts[true]), max(f.maxRecordsets, counts[false])
		f.nextID++
		r = resource.Resource{Kind: kind, Logical: o.logical, ID: fmt.Sprintf("id-%d", f.nextID)}
		f.live[r.ID] = o
		return nil
	})
	return r, err
}

// on runs effect on the live object r as one call named verb:<logical>. A
// recordset is only found below its own zone.
func (f *fakeDesignate) on(ctx context.Context, verb string, r resource.Resource, zoneID string, effect func(object) error) error {
	return f.call(ctx, verb+":"+r.Logical, func() error {
		o, ok := f.live[r.ID]
		if !ok || o.zoneID != zoneID {
			return status(404)
		}
		return effect(o)
	})
}

func (f *fakeDesignate) gone(ctx context.Context, r resource.Resource) error {
	return f.call(ctx, "wait-gone:"+r.Logical, func() error {
		if _, ok := f.live[r.ID]; ok {
			return fmt.Errorf("%s is still there", r.Logical)
		}
		return nil
	})
}

func (f *fakeDesignate) CreateZone(ctx context.Context, z plan.Zone, suffix string) (resource.Resource, error) {
	if suffix != "dizzy.test." {
		return resource.Resource{}, fmt.Errorf("suffix %q", suffix)
	}
	return f.create(ctx, designate.KindZone, object{logical: z.Name})
}

func (f *fakeDesignate) WaitForZone(ctx context.Context, r resource.Resource) error {
	return f.on(ctx, "wait", r, "", func(object) error { return nil })
}

func (f *fakeDesignate) DeleteZone(ctx context.Context, r resource.Resource) error {
	return f.on(ctx, "delete", r, "", func(object) error {
		for id, o := range f.live {
			if o.zoneID == r.ID {
				f.orphaned = append(f.orphaned, o.logical)
				delete(f.live, id) // as Designate does
			}
		}
		delete(f.live, r.ID)
		return nil
	})
}

func (f *fakeDesignate) WaitForZoneGone(ctx context.Context, r resource.Resource) error {
	return f.gone(ctx, r)
}

func (f *fakeDesignate) CreateRecordset(ctx context.Context, rs plan.Recordset, zoneID, suffix string) (resource.Resource, error) {
	if zoneID == "" || suffix != "dizzy.test." {
		return resource.Resource{}, fmt.Errorf("zone %q, suffix %q", zoneID, suffix)
	}
	return f.create(ctx, designate.KindRecordset, object{logical: rs.Name, zoneID: zoneID, data: data(rs)})
}

func (f *fakeDesignate) UpdateRecordset(ctx context.Context, r resource.Resource, zoneID string, want plan.Recordset) error {
	return f.on(ctx, "update", r, zoneID, func(o object) error {
		if o.updated {
			return errors.New("updated twice in one lifetime")
		}
		o.data, o.updated = data(want), true
		f.live[r.ID] = o
		return nil
	})
}

func (f *fakeDesignate) WaitForRecordset(ctx context.Context, r resource.Resource, zoneID string) error {
	return f.on(ctx, "wait", r, zoneID, func(object) error { return nil })
}

func (f *fakeDesignate) DeleteRecordset(ctx context.Context, r resource.Resource, zoneID string) error {
	return f.on(ctx, "delete", r, zoneID, func(object) error { delete(f.live, r.ID); return nil })
}

func (f *fakeDesignate) WaitForRecordsetGone(ctx context.Context, r resource.Resource, zoneID string) error {
	if zoneID == "" {
		return errors.New("no zone")
	}
	return f.gone(ctx, r)
}

func (f *fakeDesignate) LookupRecordset(ctx context.Context, r resource.Resource, zoneID string, want plan.Recordset, active time.Time) error {
	since := time.Since(active) // before the fake's own delay
	return f.on(ctx, "lookup", r, zoneID, func(o object) error {
		if since != 0 {
			return fmt.Errorf("the delay starts %v before the lookup, want the end of the wait", since)
		}
		if o.data != data(want) {
			return fmt.Errorf("%w: %s holds %s, want %s", designate.ErrMismatch, r.Logical, o.data, data(want))
		}
		return nil
	})
}

// testPlan returns a plan of two zones: the first with a marked recordset that
// has an update and one that is neither, the second with one that is marked only.
func testPlan() *plan.Plan {
	return &plan.Plan{
		ZoneSuffix: "dizzy.test.",
		Zones:      []plan.Zone{{Name: "zone-0001"}, {Name: "zone-0002"}},
		Recordsets: []plan.Recordset{
			{Name: "zone-0001-rs-0001", Zone: "zone-0001", Label: "rs-0001", Type: "A", TTL: 300, Records: []string{"192.0.2.1"}, Lookup: true,
				Update: &plan.Update{TTL: 600, Records: []string{"192.0.2.2", "192.0.2.3"}}},
			{Name: "zone-0001-rs-0002", Zone: "zone-0001", Label: "rs-0002", Type: "TXT", TTL: 300, Records: []string{`"text"`}},
			{Name: "zone-0002-rs-0001", Zone: "zone-0002", Label: "rs-0001", Type: "A", TTL: 300, Records: []string{"192.0.2.1"}, Lookup: true},
		},
	}
}

func mustBuild(t *testing.T, p *plan.Plan, c Designate) []chaos.Node {
	t.Helper()
	nodes, err := Build(p, c, time.Second)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return nodes
}

// wantCalls fails the test unless the fake received exactly want since the last
// check.
func (f *fakeDesignate) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}
	f.calls = nil
}

func TestBuildShape(t *testing.T) {
	var got []string
	for _, nd := range mustBuild(t, testPlan(), newFakeDesignate()) {
		got = append(got, fmt.Sprintf("%s %s %v", nd.Kind, nd.Key, nd.Parents))
		if nd.Gate != nil || nd.Pinned || nd.Roll != "" || nd.Create == nil || nd.Delete == nil {
			t.Errorf("node %s = %+v, want a plain node without a gate", nd.Key, nd)
		}
	}
	want := []string{
		"zone zone-0001 []", "zone zone-0002 []",
		"recordset zone-0001-rs-0001 [zone-0001]", "recordset zone-0001-rs-0002 [zone-0001]", "recordset zone-0002-rs-0001 [zone-0002]",
	}
	if !slices.Equal(got, want) {
		t.Errorf("nodes = %q, want %q", got, want)
	}
}

func TestBuildEmptyPlan(t *testing.T) {
	if nodes := mustBuild(t, &plan.Plan{}, newFakeDesignate()); len(nodes) != 0 {
		t.Errorf("Build() of an empty plan = %d nodes, want none", len(nodes))
	}
}

func TestBuildRejectsInvalidPlan(t *testing.T) {
	p := testPlan()
	p.Zones = p.Zones[:1]
	if nodes, err := Build(p, newFakeDesignate(), time.Second); nodes != nil || err == nil || !strings.HasPrefix(err.Error(), "invalid plan: ") {
		t.Errorf("Build() = %v, %v, want an error that starts with invalid plan", nodes, err)
	}
}

// TestBuildOperations asserts what each operation of a zone and of a recordset
// does, and that a transient error is retried.
func TestBuildOperations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDesignate()
		nodes := mustBuild(t, testPlan(), f)
		zone, rs, plain := nodes[0], nodes[2], nodes[3]
		for _, op := range []string{"create:zone-0001", "create:zone-0001-rs-0001", "delete:zone-0001-rs-0001", "delete:zone-0001"} {
			f.fail[op] = []error{status(503)}
		}

		z, err := zone.Create(t.Context(), nil)
		if err != nil || z.Logical != "zone-0001" {
			t.Fatalf("creating the zone = %+v, %v", z, err)
		}
		f.wantCalls(t, "create:zone-0001", "create:zone-0001", "wait:zone-0001")
		ids := map[string]string{"zone-0001": z.ID}
		r, err := rs.Create(t.Context(), ids)
		if err != nil || r.Logical != "zone-0001-rs-0001" {
			t.Fatalf("creating the recordset = %+v, %v", r, err)
		}
		f.wantCalls(t, "create:zone-0001-rs-0001", "create:zone-0001-rs-0001", "wait:zone-0001-rs-0001", "lookup:zone-0001-rs-0001")
		if _, err := plain.Create(t.Context(), ids); err != nil {
			t.Errorf("creating the unmarked recordset = %v", err)
		}
		f.wantCalls(t, "create:zone-0001-rs-0002", "wait:zone-0001-rs-0002")

		if err := rs.Delete(t.Context(), ids, r); err != nil {
			t.Errorf("deleting the recordset = %v", err)
		}
		f.wantCalls(t, "delete:zone-0001-rs-0001", "delete:zone-0001-rs-0001", "wait-gone:zone-0001-rs-0001")
		if err := zone.Delete(t.Context(), nil, z); err != nil {
			t.Errorf("deleting the zone = %v", err)
		}
		f.wantCalls(t, "delete:zone-0001", "delete:zone-0001", "wait-gone:zone-0001")
	})
}

// TestBuildLookupIsRetried asserts a lookup whose nameserver listing failed is
// tried again.
func TestBuildLookupIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		g := graph{c: lookupFake{lookup: func(active time.Time) error {
			if calls++; calls == 1 {
				return status(503)
			}
			if since := time.Since(active); since != 250*time.Millisecond {
				t.Errorf("the second attempt counts from %v ago, want the end of the wait 250ms ago", since)
			}
			return nil
		}}, opTimeout: time.Second}
		if err := g.serve(t.Context(), resource.Resource{}, "z", plan.Recordset{Lookup: true}); err != nil || calls != 2 {
			t.Errorf("serve() = %v after %d lookups, want nil after 2", err, calls)
		}
	})
}

// lookupFake is a Designate that only waits for recordsets, at once, and looks
// them up through lookup.
type lookupFake struct {
	Designate
	lookup func(active time.Time) error
}

func (f lookupFake) WaitForRecordset(context.Context, resource.Resource, string) error { return nil }

func (f lookupFake) LookupRecordset(_ context.Context, _ resource.Resource, _ string, _ plan.Recordset, active time.Time) error {
	return f.lookup(active)
}

// TestBuildMutate asserts only a recordset with an update is mutable, and that
// the mutation sends the planned records and TTL, waits, and looks them up.
func TestBuildMutate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDesignate()
		nodes := mustBuild(t, testPlan(), f)
		for _, nd := range nodes {
			if mutable := nd.Mutate != nil; mutable != (nd.Key == "zone-0001-rs-0001") {
				t.Errorf("node %s is mutable: %v", nd.Key, mutable)
			}
		}
		z, _ := nodes[0].Create(t.Context(), nil)
		ids := map[string]string{"zone-0001": z.ID}
		r, _ := nodes[2].Create(t.Context(), ids)
		f.calls = nil
		f.fail["update:zone-0001-rs-0001"] = []error{status(503)}
		if err := nodes[2].Mutate(t.Context(), ids, r); err != nil {
			t.Errorf("Mutate() = %v, want nil", err)
		}
		f.wantCalls(t, "update:zone-0001-rs-0001", "update:zone-0001-rs-0001", "wait:zone-0001-rs-0001", "lookup:zone-0001-rs-0001")
		if got := f.live[r.ID].data; got != "600 [192.0.2.2 192.0.2.3]" {
			t.Errorf("the update left %s, want the planned TTL and records", got)
		}

		f.fail["update:zone-0001-rs-0001"] = []error{status(400)}
		if err := nodes[2].Mutate(t.Context(), ids, r); err == nil || Classify(err) != "other" {
			t.Errorf("Mutate() refused with a 400 = %v, want it", err)
		}
		f.wantCalls(t, "update:zone-0001-rs-0001")
	})
}

// TestBuildCreateFailureKeepsResource asserts a create whose wait or lookup fails
// returns its resource with the error, so the run record lists it, and that a
// failed create returns none.
func TestBuildCreateFailureKeepsResource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDesignate()
		nodes := mustBuild(t, testPlan(), f)
		propagation := fmt.Errorf("%w: x reached ERROR", designate.ErrPropagation)
		mismatch := fmt.Errorf("%w: x", designate.ErrMismatch)
		z, err := nodes[1].Create(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			node chaos.Node
			op   string
			err  error
		}{{nodes[0], "wait:zone-0001", propagation}, {nodes[4], "wait:zone-0002-rs-0001", propagation}, {nodes[4], "lookup:zone-0002-rs-0001", mismatch}} {
			f.fail[tc.op] = []error{tc.err}
			ids := map[string]string{"zone-0002": z.ID}
			r, err := tc.node.Create(t.Context(), ids)
			if r.ID == "" || !errors.Is(err, tc.err) {
				t.Errorf("Create() with a failed %s = %+v, %v, want the resource and the error", tc.op, r, err)
			}
			if err := tc.node.Delete(t.Context(), ids, r); err != nil {
				t.Errorf("Delete() after a failed %s = %v, want nil", tc.op, err)
			}
		}

		f.fail["create:zone-0001"] = []error{status(400)}
		f.fail["create:zone-0002-rs-0001"] = []error{status(400)}
		for _, nd := range []chaos.Node{nodes[0], nodes[4]} {
			if r, err := nd.Create(t.Context(), map[string]string{"zone-0002": z.ID}); r != (resource.Resource{}) || err == nil {
				t.Errorf("refused Create() of %s = %+v, %v, want no resource and the error", nd.Key, r, err)
			}
		}
	})
}

// TestBuildDeleteToleratesNotFound asserts a 404 on a delete is success without a
// wait, that any other error is not, and that a failed wait is returned.
func TestBuildDeleteToleratesNotFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeDesignate()
		nodes := mustBuild(t, testPlan(), f)
		ids := map[string]string{"zone-0001": "id-9"}
		for _, nd := range []chaos.Node{nodes[0], nodes[2]} {
			r := resource.Resource{Kind: nd.Kind, Logical: nd.Key, ID: "id-8"}
			if err := nd.Delete(t.Context(), ids, r); err != nil {
				t.Errorf("Delete() of the gone %s = %v, want nil", nd.Key, err)
			}
			f.wantCalls(t, "delete:"+nd.Key)

			f.fail["delete:"+nd.Key] = []error{status(403)}
			if err := nd.Delete(t.Context(), ids, r); err == nil {
				t.Errorf("Delete() of %s refused with a 403 = nil, want the error", nd.Key)
			}
			f.wantCalls(t, "delete:"+nd.Key)
		}

		z, _ := nodes[0].Create(t.Context(), nil)
		f.fail["wait-gone:zone-0001"] = []error{fmt.Errorf("%w: x", designate.ErrPropagation)}
		if err := nodes[0].Delete(t.Context(), nil, z); !errors.Is(err, designate.ErrPropagation) {
			t.Errorf("Delete() whose wait failed = %v, want ErrPropagation", err)
		}
	})
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{fmt.Errorf("x: %w", designate.ErrPropagation), "propagation_error"},
		{fmt.Errorf("x: %w", designate.ErrMismatch), "mismatch"},
		{fmt.Errorf("x: %w", designate.ErrNoAnswer), "no_answer"},
		{fmt.Errorf("%w: %w", designate.ErrNoAnswer, context.DeadlineExceeded), "no_answer"},
		{fmt.Errorf("x: %w", context.Canceled), "canceled"},
		{fmt.Errorf("x: %w", context.DeadlineExceeded), "timeout"},
		{fmt.Errorf("x: %w: %w", designate.ErrQuota, status(413)), "quota"},
		{status(404), "not-found"},
		{status(429), "transient"},
		{status(503), "transient"},
		{status(409), "other"},
		{designate.ErrNoProject, "other"},
		{errors.New("x"), "other"},
	} {
		if got := Classify(tc.err); got != tc.want {
			t.Errorf("Classify(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
