package placement

import (
	"net/url"
	"reflect"
	"testing"

	"github.com/B42Labs/dizzy/internal/placement/plan"
)

var twoTraitQuery = plan.CandidateQuery{
	Name:      "query-0001",
	Resources: []plan.Amount{{ResourceClass: "rc-0001", Amount: 2}, {ResourceClass: "rc-0002", Amount: 1}},
	Required:  []string{"tr-0001", "tr-0003"},
}

// TestQueryCandidatesParameters asserts two traits go out as one required=
// parameter with a comma between them, that a query without traits sends none,
// and that only a query for standard classes is limited to the run's aggregate.
func TestQueryCandidatesParameters(t *testing.T) {
	noTraits := twoTraitQuery
	noTraits.Required = nil
	for _, tc := range []struct {
		name string
		o    Options
		q    plan.CandidateQuery
		want url.Values
	}{
		{"custom classes", Options{}, twoTraitQuery, url.Values{
			"resources": {"CUSTOM_DIZZY_A1B2C3D4_RC_0001:2,CUSTOM_DIZZY_A1B2C3D4_RC_0002:1"},
			"required":  {"CUSTOM_DIZZY_A1B2C3D4_TR_0001,CUSTOM_DIZZY_A1B2C3D4_TR_0003"},
		}},
		{"standard classes, no traits", Options{Classes: map[string]string{"rc-0001": "VCPU", "rc-0002": "MEMORY_MB"}}, noTraits, url.Values{
			"resources": {"VCPU:2,MEMORY_MB:1"},
			"member_of": {agg},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI(t, map[string][]answer{"GET /allocation_candidates": {{200, `{"allocation_requests":[],"provider_summaries":{}}`}}})
			c, _ := f.client(tc.o)
			if _, err := c.QueryCandidates(t.Context(), tc.q); err != nil {
				t.Fatalf("QueryCandidates() = %v, want nil", err)
			}
			got, err := url.ParseQuery(f.requests[0].query)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("query = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestQueryCandidatesResult asserts the candidate count, that no candidate is a
// success, and that a 500 is one failed sample.
func TestQueryCandidatesResult(t *testing.T) {
	f := newFakeAPI(t, map[string][]answer{"GET /allocation_candidates": {
		{200, `{"allocation_requests":[{"allocations":{"u1":{"resources":{"X":1}}},"mappings":{"":["u1"]}},{"allocations":{"u2":{"resources":{"X":1}}},"mappings":{"":["u2"]}}],"provider_summaries":{}}`},
		{200, `{"allocation_requests":[],"provider_summaries":{}}`},
		{500, ""},
	}})
	c, m := f.client(Options{})
	for _, want := range []int{2, 0} {
		if got, err := c.QueryCandidates(t.Context(), twoTraitQuery); got != want || err != nil {
			t.Errorf("QueryCandidates() = %d, %v, want %d, nil", got, err, want)
		}
	}
	wantSamples(t, m, "candidate_query 2/2")
	if _, err := c.QueryCandidates(t.Context(), twoTraitQuery); !IsRetryable(err) {
		t.Errorf("QueryCandidates() = %v, want the wrapped 500", err)
	}
	wantSamples(t, m, "candidate_query 2/3", "http_500 x1")
}
