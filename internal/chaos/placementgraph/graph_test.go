package placementgraph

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
	"github.com/B42Labs/dizzy/internal/placement"
	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

func status(code int) error {
	return fmt.Errorf("calling: %w", gophercloud.ErrUnexpectedResponseCode{Actual: code})
}

var errStale = fmt.Errorf("writing: %w", placement.ErrGenerationConflict)

// provider is a resource provider the fake holds.
type provider struct {
	parent     string
	generation int
	stocked    bool
}

// fakePlacement is an in-process Placement that enforces the rules the churn
// graph relies on: a provider needs its parent, a claim needs its providers
// with their inventories, a write needs the current generation, and a delete of
// a provider with a child or an allocation gets a 409, which it also counts in
// inUse. It holds every call for a moment, so the calls of a run overlap. An
// error queued in fail under "verb:<logical>" answers one call each.
type fakePlacement struct {
	mu        sync.Mutex
	providers map[string]*provider           // logical name -> provider
	consumers map[string]map[string]struct{} // logical name -> the providers it claims from
	fail      map[string][]error
	calls     []string
	inUse     int
	conflicts int
}

func newFakePlacement() *fakePlacement {
	return &fakePlacement{providers: map[string]*provider{}, consumers: map[string]map[string]struct{}{}, fail: map[string][]error{}}
}

// call runs effect as one call named op, unless ctx ends first or an error is
// queued for op.
func (f *fakePlacement) call(ctx context.Context, op string, effect func() error) error {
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

// write is a call that needs the current generation of provider id.
func (f *fakePlacement) write(ctx context.Context, verb, id string, generation int) (int, error) {
	logical := strings.TrimPrefix(id, "id-")
	err := f.call(ctx, verb+":"+logical, func() error {
		p := f.providers[logical]
		switch {
		case p == nil:
			return status(404)
		case p.generation != generation:
			f.conflicts++
			return errStale
		}
		p.generation++
		p.stocked = p.stocked || verb == "inventories"
		return nil
	})
	return generation + 1, err
}

func (f *fakePlacement) CreateResourceClass(context.Context, plan.ResourceClass) (resource.Resource, error) {
	return resource.Resource{}, errors.New("classes are not churned")
}

func (f *fakePlacement) CreateTrait(context.Context, plan.Trait) (resource.Resource, error) {
	return resource.Resource{}, errors.New("traits are not churned")
}

func (f *fakePlacement) CreateProvider(ctx context.Context, pr plan.Provider) (created placement.Provider, err error) {
	err = f.call(ctx, "provider:"+pr.Name, func() error {
		if pr.Parent != "" && f.providers[pr.Parent] == nil {
			return status(400)
		}
		// A provider that is still there is adopted, as the client does.
		if f.providers[pr.Name] == nil {
			f.providers[pr.Name] = &provider{parent: pr.Parent}
		}
		created = placement.Provider{
			Resource:   resource.Resource{Kind: placement.KindProvider, Logical: pr.Name, ID: "id-" + pr.Name},
			Generation: f.providers[pr.Name].generation,
		}
		return nil
	})
	return created, err
}

func (f *fakePlacement) ProviderGeneration(ctx context.Context, id string) (generation int, err error) {
	logical := strings.TrimPrefix(id, "id-")
	err = f.call(ctx, "read:"+logical, func() error {
		if f.providers[logical] == nil {
			return status(404)
		}
		generation = f.providers[logical].generation
		return nil
	})
	return generation, err
}

func (f *fakePlacement) SetInventories(ctx context.Context, id string, _ []plan.Inventory, generation int) (int, error) {
	return f.write(ctx, "inventories", id, generation)
}

func (f *fakePlacement) SetTraits(ctx context.Context, id string, _ []string, generation int) (int, error) {
	return f.write(ctx, "traits", id, generation)
}

func (f *fakePlacement) JoinRunAggregate(ctx context.Context, id string, generation int) (int, error) {
	return f.write(ctx, "aggregate", id, generation)
}

func (f *fakePlacement) UpdateInventoryTotal(ctx context.Context, id string, _ plan.Inventory, generation int) (int, error) {
	return f.write(ctx, "update", id, generation)
}

func (f *fakePlacement) QueryCandidates(ctx context.Context, q plan.CandidateQuery) (int, error) {
	return 0, f.call(ctx, "query:"+q.Name, func() error { return nil })
}

func (f *fakePlacement) Claim(ctx context.Context, a plan.Allocation, _ *int) (created resource.Resource, err error) {
	err = f.call(ctx, "claim:"+a.Name, func() error {
		on := map[string]struct{}{}
		for _, cl := range a.Claims {
			p := f.providers[cl.Provider]
			if p == nil || !p.stocked {
				return status(400)
			}
			on[cl.Provider] = struct{}{}
		}
		for name := range on {
			f.providers[name].generation++
		}
		f.consumers[a.Name] = on
		created = resource.Resource{Kind: placement.KindAllocation, Logical: a.Name, ID: "id-" + a.Name}
		return nil
	})
	return created, err
}

func (f *fakePlacement) ConsumerGeneration(ctx context.Context, a plan.Allocation) (*int, error) {
	return nil, f.call(ctx, "readconsumer:"+a.Name, func() error { return nil })
}

func (f *fakePlacement) Delete(ctx context.Context, r resource.Resource) error {
	return f.call(ctx, "delete:"+r.Logical, func() error {
		if r.Kind == placement.KindAllocation {
			if f.consumers[r.Logical] == nil {
				return status(404)
			}
			delete(f.consumers, r.Logical)
			return nil
		}
		if f.providers[r.Logical] == nil {
			return status(404)
		}
		used := false
		for _, p := range f.providers {
			used = used || p.parent == r.Logical
		}
		for _, on := range f.consumers {
			_, claimed := on[r.Logical]
			used = used || claimed
		}
		if used {
			f.inUse++
			return status(409)
		}
		delete(f.providers, r.Logical)
		return nil
	})
}

// testPlan is a root with a child, one of them with a planned update, a
// consumer that claims twice from the root and once from the child, and a query.
func testPlan() *plan.Plan {
	return &plan.Plan{
		ResourceClasses: []plan.ResourceClass{{Name: "rc-0001"}, {Name: "rc-0002"}},
		Traits:          []plan.Trait{{Name: "tr-0001"}},
		Providers: []plan.Provider{
			{Name: "rp-0001", Traits: []string{"tr-0001"}, Inventories: []plan.Inventory{
				{ResourceClass: "rc-0001", Total: 8, UpdateTotalTo: 9}, {ResourceClass: "rc-0002", Total: 8},
			}},
			{Name: "rp-0002", Parent: "rp-0001", Inventories: []plan.Inventory{{ResourceClass: "rc-0001", Total: 8}}},
		},
		Queries: []plan.CandidateQuery{{Name: "query-0001", Resources: []plan.Amount{{ResourceClass: "rc-0001", Amount: 1}}}},
		Allocations: []plan.Allocation{{Name: "alloc-0001", Claims: []plan.Claim{
			{Provider: "rp-0001", ResourceClass: "rc-0001", Amount: 1},
			{Provider: "rp-0002", ResourceClass: "rc-0001", Amount: 1},
			{Provider: "rp-0001", ResourceClass: "rc-0002", Amount: 1},
		}}},
	}
}

func mustBuild(t *testing.T, p *plan.Plan, c Placement) ([]chaos.Node, []chaos.Query) {
	t.Helper()
	nodes, queries, err := Build(p, c, time.Minute)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return nodes, queries
}

// TestBuildShape asserts the parents that keep a provider alive as long as
// Placement needs it, each named once, and that only a provider with a planned
// update can be mutated.
func TestBuildShape(t *testing.T) {
	nodes, queries := mustBuild(t, testPlan(), newFakePlacement())
	want := []struct {
		key     string
		kind    resource.Kind
		parents []string
		mutable bool
	}{
		{"rp-0001", placement.KindProvider, nil, true},
		{"rp-0002", placement.KindProvider, []string{"rp-0001"}, false},
		{"alloc-0001", placement.KindAllocation, []string{"rp-0001", "rp-0002"}, false},
	}
	if len(nodes) != len(want) {
		t.Fatalf("Build() returned %d nodes, want %d", len(nodes), len(want))
	}
	for i, w := range want {
		if n := nodes[i]; n.Key != w.key || n.Kind != w.kind || !slices.Equal(n.Parents, w.parents) || (n.Mutate != nil) != w.mutable {
			t.Errorf("node %d = %s %s parents %q mutable %v, want %+v", i, n.Kind, n.Key, n.Parents, n.Mutate != nil, w)
		}
	}
	if len(queries) != 1 || queries[0].Key != "query-0001" || queries[0].Kind != placement.KindCandidateQuery {
		t.Errorf("queries = %+v, want query-0001 of kind %s", queries, placement.KindCandidateQuery)
	}
}

func TestBuildRejectsInvalidPlan(t *testing.T) {
	p := testPlan()
	p.Providers[1].Parent = "rp-0009"
	if _, _, err := Build(p, newFakePlacement(), time.Minute); err == nil || !strings.HasPrefix(err.Error(), "invalid plan: ") {
		t.Errorf("Build() = %v, want an invalid plan error", err)
	}
}

// TestNodeOperations drives one lifetime of every node and a query, and asserts
// the calls behind each closure.
func TestNodeOperations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakePlacement()
		nodes, queries := mustBuild(t, testPlan(), f)
		ctx := t.Context()
		res := make([]resource.Resource, len(nodes))
		step := func(what string, err error, want ...string) {
			t.Helper()
			if err != nil {
				t.Errorf("%s = %v, want nil", what, err)
			}
			if !slices.Equal(f.calls, want) {
				t.Errorf("%s called %q, want %q", what, f.calls, want)
			}
			f.calls = nil
		}
		var err error
		res[0], err = nodes[0].Create(ctx, nil)
		step("create rp-0001", err, "provider:rp-0001", "inventories:rp-0001", "traits:rp-0001", "aggregate:rp-0001")
		res[1], err = nodes[1].Create(ctx, nil)
		step("create rp-0002", err, "provider:rp-0002", "inventories:rp-0002", "aggregate:rp-0002")
		res[2], err = nodes[2].Create(ctx, nil)
		step("create alloc-0001", err, "claim:alloc-0001")
		step("mutate rp-0001", nodes[0].Mutate(ctx, nil, res[0]), "read:rp-0001", "update:rp-0001")
		step("query", queries[0].Run(ctx), "query:query-0001")

		if err := nodes[1].Delete(ctx, nil, res[1]); !gophercloud.ResponseCodeIs(err, 409) {
			t.Errorf("delete of a provider with an allocation = %v, want the 409", err)
		}
		f.calls = nil
		for i := len(nodes) - 1; i >= 0; i-- {
			step("delete "+nodes[i].Key, nodes[i].Delete(ctx, nil, res[i]), "delete:"+nodes[i].Key)
		}
		step("second delete", nodes[0].Delete(ctx, nil, res[0]), "delete:rp-0001")
	})
}

// TestNodeFailures asserts an exhausted conflict fails the create here, that a
// provider which exists is returned along with the failure to stock it, and
// that one which does not exist is not.
func TestNodeFailures(t *testing.T) {
	lost := slices.Repeat([]error{errStale}, 5)
	for _, tc := range []struct {
		op      string
		errs    []error
		node    int
		wantID  string
		wantErr string
	}{
		{"provider:rp-0001", []error{status(403)}, 0, "", "forbidden"},
		{"inventories:rp-0001", lost, 0, "id-rp-0001", "generation_conflict"},
		{"aggregate:rp-0001", lost, 0, "id-rp-0001", "generation_conflict"},
		{"claim:alloc-0001", lost, 2, "", "generation_conflict"},
	} {
		t.Run(tc.op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakePlacement()
				f.fail[tc.op] = tc.errs
				nodes, _ := mustBuild(t, testPlan(), f)
				res, err := nodes[tc.node].Create(t.Context(), nil)
				if res.ID != tc.wantID || placement.ClassifyOperationError(err) != tc.wantErr {
					t.Errorf("Create() = %q, %v, want %q and an error of kind %s", res.ID, err, tc.wantID, tc.wantErr)
				}
			})
		})
	}
}

// TestQueryRetriesTransient asserts a query survives a transient error and
// reports one that lasts.
func TestQueryRetriesTransient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakePlacement()
		_, queries := mustBuild(t, testPlan(), f)
		f.fail["query:query-0001"] = []error{status(503)}
		if err := queries[0].Run(t.Context()); err != nil {
			t.Errorf("Run() = %v, want nil on the second attempt", err)
		}
		f.fail["query:query-0001"] = slices.Repeat([]error{status(503)}, 5)
		if err := queries[0].Run(t.Context()); !gophercloud.ResponseCodeIs(err, 503) {
			t.Errorf("Run() = %v, want the 503", err)
		}
	})
}
