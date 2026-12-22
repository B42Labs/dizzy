package placement

import (
	"errors"
	"slices"
	"testing"

	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

const (
	rp1 = "94411d44-44e9-57c3-8889-c224bc5f9578" // ProviderID(testRun, "rp-0001")
	agg = "694897fe-b930-5dbe-bdcd-6d26e63e0acf" // AggregateID(testRun)
)

// TestCreateProvider asserts the derived UUIDs of the provider and its parent,
// and that a root names no parent.
func TestCreateProvider(t *testing.T) {
	child := ProviderID(testRun, "rp-0002")
	f := newFakeAPI(t, map[string][]answer{"POST /resource_providers": {
		{200, `{"uuid":"` + rp1 + `","name":"dizzy-a1b2c3d4-rp-0001","generation":0}`},
		{200, `{"uuid":"` + child + `","name":"dizzy-a1b2c3d4-rp-0002","generation":0,"parent_provider_uuid":"` + rp1 + `"}`},
		{403, ""},
	}})
	c, m := f.client(Options{})
	root, err := c.CreateProvider(t.Context(), plan.Provider{Name: "rp-0001"})
	if want := (Provider{Resource: resource.Resource{Kind: KindProvider, Logical: "rp-0001", Name: "dizzy-a1b2c3d4-rp-0001", ID: rp1}}); root != want || err != nil {
		t.Errorf("CreateProvider(root) = %+v, %v, want %+v, nil", root, err, want)
	}
	got, err := c.CreateProvider(t.Context(), plan.Provider{Name: "rp-0002", Parent: "rp-0001"})
	if got.ID != child || got.ParentID != rp1 || err != nil {
		t.Errorf("CreateProvider(child) = %+v, %v, want id %s below %s", got, err, child, rp1)
	}
	if got, err := c.CreateProvider(t.Context(), plan.Provider{Name: "rp-0001"}); got != (Provider{}) || !errors.Is(err, ErrForbidden) {
		t.Errorf("CreateProvider() = %+v, %v, want the zero Provider and ErrForbidden", got, err)
	}
	wantJSON(t, f.requests[0].body, `{"name":"dizzy-a1b2c3d4-rp-0001","uuid":"`+rp1+`"}`)
	wantJSON(t, f.requests[1].body, `{"name":"dizzy-a1b2c3d4-rp-0002","uuid":"`+child+`","parent_provider_uuid":"`+rp1+`"}`)
	wantSamples(t, m, "resource_provider 2/3", "http_403 x1")
}

// TestCreateProviderConflict asserts a create refused for a duplicate name
// adopts the provider under the derived UUID only when that one has the
// expected name, and records one sample either way: the lookup is untimed.
func TestCreateProviderConflict(t *testing.T) {
	get := "GET /resource_providers/" + rp1
	for _, tc := range []struct {
		name    string
		answers map[string][]answer
		// wantGeneration is the adopted provider's; -1 when the 409 stands.
		wantGeneration int
	}{
		{"adopted", map[string][]answer{"POST /resource_providers": {{409, duplicateName}}, get: {{200, `{"uuid":"` + rp1 + `","name":"dizzy-a1b2c3d4-rp-0001","generation":3}`}}}, 3},
		{"other name", map[string][]answer{"POST /resource_providers": {{409, duplicateName}}, get: {{200, `{"uuid":"` + rp1 + `","name":"somebody-else","generation":3}`}}}, -1},
		{"lookup finds nothing", map[string][]answer{"POST /resource_providers": {{409, duplicateName}}, get: {{404, ""}}}, -1},
		{"other conflict", map[string][]answer{"POST /resource_providers": {{409, conflictBody("placement.undefined_code")}}}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, m := newFakeAPI(t, tc.answers).client(Options{})
			got, err := c.CreateProvider(t.Context(), plan.Provider{Name: "rp-0001"})
			if tc.wantGeneration < 0 {
				if httpStatus(err) != 409 || got != (Provider{}) {
					t.Errorf("CreateProvider() = %+v, %v, want the 409", got, err)
				}
				wantSamples(t, m, "resource_provider 0/1", "http_409 x1")
				return
			}
			if err != nil || got.ID != rp1 || got.Generation != tc.wantGeneration {
				t.Errorf("CreateProvider() = %+v, %v, want %s at generation %d", got, err, rp1, tc.wantGeneration)
			}
			wantSamples(t, m, "resource_provider 1/1")
		})
	}
}

func TestProviderGeneration(t *testing.T) {
	f := newFakeAPI(t, map[string][]answer{"GET /resource_providers/u1": {{200, `{"uuid":"u1","generation":9}`}, {404, ""}}})
	c, m := f.client(Options{})
	if got, err := c.ProviderGeneration(t.Context(), "u1"); got != 9 || err != nil {
		t.Errorf("ProviderGeneration() = %d, %v, want 9, nil", got, err)
	}
	if _, err := c.ProviderGeneration(t.Context(), "u1"); !IsNotFound(err) {
		t.Errorf("ProviderGeneration() = %v, want a 404", err)
	}
	wantSamples(t, m, "resource_provider 1/2", "http_404 x1")
}

// TestJoinRunAggregate asserts the generation-checked body, sent for generation
// 0 too, and an answer that names no generation.
func TestJoinRunAggregate(t *testing.T) {
	f := newFakeAPI(t, map[string][]answer{"PUT /resource_providers/u1/aggregates": {
		{200, `{"aggregates":["` + agg + `"],"resource_provider_generation":1}`},
		{409, concurrentUpdate},
		{200, `{"aggregates":["` + agg + `"]}`},
	}})
	c, m := f.client(Options{})
	if got, err := c.JoinRunAggregate(t.Context(), "u1", 0); got != 1 || err != nil {
		t.Errorf("JoinRunAggregate() = %d, %v, want 1, nil", got, err)
	}
	if _, err := c.JoinRunAggregate(t.Context(), "u1", 0); !errors.Is(err, ErrGenerationConflict) {
		t.Errorf("JoinRunAggregate() = %v, want ErrGenerationConflict", err)
	}
	if _, err := c.JoinRunAggregate(t.Context(), "u1", 0); err == nil {
		t.Error("JoinRunAggregate() = nil for an answer without a generation, want an error")
	}
	wantJSON(t, f.requests[0].body, `{"aggregates":["`+agg+`"],"resource_provider_generation":0}`)
	wantSamples(t, m, "resource_provider 1/3", "generation_conflict x1", "other x1")
}

// TestListProviders asserts the three listings: which filter each sends, and
// that a provider with a dizzy name but another UUID is in none of them.
func TestListProviders(t *testing.T) {
	child, foreign := ProviderID(testRun, "rp-0002"), ProviderID("ffffffff", "rp-0001")
	body := `{"resource_providers":[
		{"uuid":"0b0b0b0b-0000-4000-8000-000000000000","name":"compute-01","generation":50},
		{"uuid":"0c0c0c0c-0000-4000-8000-000000000000","name":"dizzy-a1b2c3d4-rp-0009","generation":50},
		{"uuid":"` + rp1 + `","name":"dizzy-a1b2c3d4-rp-0001","generation":2,"parent_provider_uuid":null},
		{"uuid":"` + child + `","name":"dizzy-a1b2c3d4-rp-0002","generation":1,"parent_provider_uuid":"` + rp1 + `"},
		{"uuid":"` + foreign + `","name":"dizzy-ffffffff-rp-0001","generation":1}]}`
	f := newFakeAPI(t, map[string][]answer{"GET /resource_providers": {{200, body}, {200, body}, {200, body}, {500, ""}}})
	c, m := f.client(Options{})
	mine := []Provider{
		{Resource: resource.Resource{Kind: KindProvider, Logical: "rp-0001", Name: "dizzy-a1b2c3d4-rp-0001", ID: rp1}, Generation: 2},
		{Resource: resource.Resource{Kind: KindProvider, Logical: "rp-0002", Name: "dizzy-a1b2c3d4-rp-0002", ID: child}, ParentID: rp1, Generation: 1},
	}
	other := Provider{Resource: resource.Resource{Kind: KindProvider, Logical: "rp-0001", Name: "dizzy-ffffffff-rp-0001", ID: foreign}, Generation: 1}

	if got, err := c.ListProvidersByRun(t.Context(), testRun); err != nil || !slices.Equal(got, mine) {
		t.Errorf("ListProvidersByRun() = %+v, %v, want %+v", got, err, mine)
	}
	if got, err := c.ListProvidersByAggregate(t.Context(), testRun); err != nil || !slices.Equal(got, mine) {
		t.Errorf("ListProvidersByAggregate() = %+v, %v, want %+v", got, err, mine)
	}
	if got, err := c.ListProvidersByAnyRun(t.Context()); err != nil || !slices.Equal(got, append(slices.Clone(mine), other)) {
		t.Errorf("ListProvidersByAnyRun() = %+v, %v, want %+v and %+v", got, err, mine, other)
	}
	if _, err := c.ListProvidersByRun(t.Context(), testRun); !IsRetryable(err) {
		t.Errorf("ListProvidersByRun() = %v, want the retryable 500", err)
	}
	want := []string{"GET /resource_providers", "GET /resource_providers?member_of=" + agg, "GET /resource_providers", "GET /resource_providers"}
	if !slices.Equal(f.lines(), want) {
		t.Errorf("requests = %q, want %q", f.lines(), want)
	}
	wantSamples(t, m, "resource_provider 3/4", "http_500 x1")
}
