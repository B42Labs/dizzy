package placement

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

const alloc1 = "efda2e6d-8dc9-5983-bbca-ef843f39214c" // ConsumerID(testRun, "alloc-0001")

// TestClaim asserts the claims of one provider share an entry, that a mapped
// class goes by its standard name, that a new consumer carries a null generation
// and an existing one its own, and that a lost race is reported.
func TestClaim(t *testing.T) {
	f := newFakeAPI(t, map[string][]answer{"PUT /allocations/" + alloc1: {{204, ""}, {409, concurrentUpdate}, {403, ""}}})
	c, m := f.client(Options{ProjectID: "pid", UserID: "uid", Classes: map[string]string{"rc-0002": "MEMORY_MB"}})
	a := plan.Allocation{Name: "alloc-0001", Claims: []plan.Claim{
		{Provider: "rp-0001", ResourceClass: "rc-0001", Amount: 2},
		{Provider: "rp-0002", ResourceClass: "rc-0001", Amount: 3},
		{Provider: "rp-0001", ResourceClass: "rc-0002", Amount: 4},
	}}
	if got, err := c.Claim(t.Context(), a, nil); got != (resource.Resource{Kind: KindAllocation, Logical: "alloc-0001", ID: alloc1}) || err != nil {
		t.Errorf("Claim() = %+v, %v, want consumer %s", got, err, alloc1)
	}
	generation := 5
	if _, err := c.Claim(t.Context(), a, &generation); !errors.Is(err, ErrGenerationConflict) {
		t.Errorf("Claim() = %v, want ErrGenerationConflict", err)
	}
	if _, err := c.Claim(t.Context(), a, nil); !errors.Is(err, ErrForbidden) {
		t.Errorf("Claim() = %v, want ErrForbidden", err)
	}
	for i, wantGeneration := range []string{"null", "5"} {
		wantJSON(t, f.requests[i].body, `{"allocations":{
			"`+rp1+`":{"resources":{"CUSTOM_DIZZY_A1B2C3D4_RC_0001":2,"MEMORY_MB":4}},
			"`+ProviderID(testRun, "rp-0002")+`":{"resources":{"CUSTOM_DIZZY_A1B2C3D4_RC_0001":3}}},
			"project_id":"pid","user_id":"uid","consumer_generation":`+wantGeneration+`,"consumer_type":"DIZZY"}`)
	}
	wantSamples(t, m, "allocation 1/3", "generation_conflict x1", "http_403 x1")
}

// TestConsumerGeneration asserts nil for a consumer without allocations, whose
// answer names no generation, and the generation of one that has some.
func TestConsumerGeneration(t *testing.T) {
	f := newFakeAPI(t, map[string][]answer{"GET /allocations/" + alloc1: {
		{200, `{"allocations":{}}`},
		{200, `{"allocations":{"u1":{"generation":3,"resources":{"X":1}}},"consumer_generation":2,"consumer_type":"DIZZY"}`},
		{500, ""},
	}})
	c, m := f.client(Options{})
	if got, err := c.ConsumerGeneration(t.Context(), plan.Allocation{Name: "alloc-0001"}); got != nil || err != nil {
		t.Errorf("ConsumerGeneration() = %v, %v, want nil, nil", got, err)
	}
	if got, err := c.ConsumerGeneration(t.Context(), plan.Allocation{Name: "alloc-0001"}); got == nil || *got != 2 || err != nil {
		t.Errorf("ConsumerGeneration() = %v, %v, want 2, nil", got, err)
	}
	if _, err := c.ConsumerGeneration(t.Context(), plan.Allocation{Name: "alloc-0001"}); !IsRetryable(err) {
		t.Errorf("ConsumerGeneration() = %v, want the retryable 500", err)
	}
	wantSamples(t, m, "allocation 2/3", "http_500 x1")
}

// TestListConsumers asserts only DIZZY consumers are returned: one of another
// type, or of none, is named in a warning, and one released since the listing
// is skipped in silence.
func TestListConsumers(t *testing.T) {
	log := captureLog(t)
	consumer := func(typ string) []answer {
		return []answer{{200, `{"allocations":{"u1":{"resources":{"X":1}}},"consumer_generation":1` + typ + `}`}}
	}
	f := newFakeAPI(t, map[string][]answer{
		"GET /resource_providers/u1/allocations": {{200, `{"resource_provider_generation":1,"allocations":{"c5":{},"c4":{},"c3":{},"c2":{},"c1":{}}}`}, {500, ""}},
		"GET /allocations/c1":                    consumer(`,"consumer_type":"DIZZY"`),
		"GET /allocations/c2":                    consumer(`,"consumer_type":"INSTANCE"`),
		"GET /allocations/c3":                    {{200, `{"allocations":{}}`}},
		"GET /allocations/c4":                    consumer(``),
		"GET /allocations/c5":                    consumer(`,"consumer_type":"DIZZY"`),
	})
	c, m := f.client(Options{})
	got, err := c.ListConsumers(t.Context(), "u1")
	if want := []resource.Resource{{Kind: KindAllocation, ID: "c1"}, {Kind: KindAllocation, ID: "c5"}}; err != nil || !slices.Equal(got, want) {
		t.Errorf("ListConsumers() = %+v, %v, want %+v", got, err, want)
	}
	if n := strings.Count(log.String(), "level=WARN"); n != 2 {
		t.Errorf("%d warnings, want 2:\n%s", n, log)
	}
	if !strings.Contains(log.String(), "consumer=c2 consumer_type=INSTANCE") {
		t.Errorf("no warning names the foreign consumer and its type:\n%s", log)
	}
	if _, err := c.ListConsumers(t.Context(), "u1"); !IsRetryable(err) {
		t.Errorf("ListConsumers() = %v, want the retryable 500", err)
	}
	wantSamples(t, m, "allocation 6/7", "http_500 x1")
}

// TestListConsumersReadFails asserts a consumer that cannot be read fails the
// listing rather than passing for foreign.
func TestListConsumersReadFails(t *testing.T) {
	c, _ := newFakeAPI(t, map[string][]answer{
		"GET /resource_providers/u1/allocations": {{200, `{"allocations":{"c1":{}}}`}},
		"GET /allocations/c1":                    {{503, ""}},
	}).client(Options{})
	if got, err := c.ListConsumers(t.Context(), "u1"); !IsRetryable(err) || got != nil {
		t.Errorf("ListConsumers() = %+v, %v, want nil and the retryable 503", got, err)
	}
}
