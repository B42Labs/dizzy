package placement

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// TestCreateTrait asserts the idempotent PUT under the custom name, and a 403
// that wraps ErrForbidden.
func TestCreateTrait(t *testing.T) {
	f := newFakeAPI(t, map[string][]answer{"PUT /traits/CUSTOM_DIZZY_A1B2C3D4_TR_0001": {{201, ""}, {204, ""}, {403, ""}}})
	c, m := f.client(Options{})
	want := resource.Resource{Kind: KindTrait, Logical: "tr-0001", Name: "CUSTOM_DIZZY_A1B2C3D4_TR_0001", ID: "CUSTOM_DIZZY_A1B2C3D4_TR_0001"}
	for range 2 {
		if got, err := c.CreateTrait(t.Context(), plan.Trait{Name: "tr-0001"}); got != want || err != nil {
			t.Errorf("CreateTrait() = %+v, %v, want %+v, nil", got, err, want)
		}
	}
	if _, err := c.CreateTrait(t.Context(), plan.Trait{Name: "tr-0001"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("CreateTrait() = %v, want ErrForbidden", err)
	}
	wantSamples(t, m, "trait 2/3", "http_403 x1")
}

// TestSetTraits asserts the write carries the given generation and the custom
// names and returns the new generation, and that a stale one is reported.
func TestSetTraits(t *testing.T) {
	f := newFakeAPI(t, map[string][]answer{"PUT /resource_providers/u1/traits": {
		{200, `{"resource_provider_generation":4,"traits":["CUSTOM_DIZZY_A1B2C3D4_TR_0001"]}`},
		{409, concurrentUpdate},
	}})
	c, m := f.client(Options{})
	if got, err := c.SetTraits(t.Context(), "u1", []string{"tr-0001", "tr-0003"}, 3); got != 4 || err != nil {
		t.Errorf("SetTraits() = %d, %v, want 4, nil", got, err)
	}
	if _, err := c.SetTraits(t.Context(), "u1", nil, 3); !errors.Is(err, ErrGenerationConflict) {
		t.Errorf("SetTraits() = %v, want ErrGenerationConflict", err)
	}
	wantJSON(t, f.requests[0].body, `{"resource_provider_generation":3,"traits":["CUSTOM_DIZZY_A1B2C3D4_TR_0001","CUSTOM_DIZZY_A1B2C3D4_TR_0003"]}`)
	wantSamples(t, m, "trait 1/2", "generation_conflict x1")
}

// TestListTraits asserts the server is asked for the run's prefix, and that the
// names its LIKE filter lets through beyond it are dropped.
func TestListTraits(t *testing.T) {
	body := `{"traits":["CUSTOM_DIZZY_A1B2C3D4_TR_0001","CUSTOMXDIZZY_A1B2C3D4_TR_0001","CUSTOM_DIZZY_A1B2C3D4XTR_0001","CUSTOM_DIZZY_FFFFFFFF_TR_0001"]}`
	f := newFakeAPI(t, map[string][]answer{"GET /traits": {{200, body}, {200, body}, {200, `{"traits":[]}`}, {500, ""}}})
	c, m := f.client(Options{})
	mine := resource.Resource{Kind: KindTrait, Logical: "tr-0001", Name: "CUSTOM_DIZZY_A1B2C3D4_TR_0001", ID: "CUSTOM_DIZZY_A1B2C3D4_TR_0001"}
	other := resource.Resource{Kind: KindTrait, Logical: "tr-0001", Name: "CUSTOM_DIZZY_FFFFFFFF_TR_0001", ID: "CUSTOM_DIZZY_FFFFFFFF_TR_0001"}
	if got, err := c.ListTraitsByRun(t.Context(), testRun); err != nil || !slices.Equal(got, []resource.Resource{mine}) {
		t.Errorf("ListTraitsByRun() = %+v, %v, want only %+v", got, err, mine)
	}
	if got, err := c.ListTraitsByAnyRun(t.Context()); err != nil || !slices.Equal(got, []resource.Resource{mine, other}) {
		t.Errorf("ListTraitsByAnyRun() = %+v, %v, want %+v and %+v", got, err, mine, other)
	}
	if got, err := c.ListTraitsByRun(t.Context(), testRun); err != nil || got != nil {
		t.Errorf("ListTraitsByRun() = %+v, %v for an empty listing, want nil, nil", got, err)
	}
	if _, err := c.ListTraitsByRun(t.Context(), testRun); !IsRetryable(err) {
		t.Errorf("ListTraitsByRun() = %v, want the retryable 500", err)
	}
	for i, prefix := range []string{"CUSTOM_DIZZY_A1B2C3D4_", "CUSTOM_DIZZY_"} {
		if want := "GET /traits?name=startswith%3A" + prefix; f.lines()[i] != want {
			t.Errorf("request %d = %s, want %s", i, f.lines()[i], want)
		}
	}
	wantSamples(t, m, "trait 3/4", "http_500 x1")
}

// TestListingsRefuseInvalidRunIDs asserts no listing by run sends a request for
// a run id that could widen it.
func TestListingsRefuseInvalidRunIDs(t *testing.T) {
	c, m := newFakeAPI(t, nil).client(Options{})
	for _, runID := range []string{"", "A1B2C3D4", "xyz"} {
		for name, list := range map[string]func() error{
			"ListProvidersByRun":       func() error { _, err := c.ListProvidersByRun(t.Context(), runID); return err },
			"ListProvidersByAggregate": func() error { _, err := c.ListProvidersByAggregate(t.Context(), runID); return err },
			"ListTraitsByRun":          func() error { _, err := c.ListTraitsByRun(t.Context(), runID); return err },
			"ListResourceClassesByRun": func() error { _, err := c.ListResourceClassesByRun(t.Context(), runID); return err },
		} {
			if err := list(); err == nil || !strings.HasSuffix(err.Error(), `invalid run id "`+runID+`": want 8 lowercase hex characters`) {
				t.Errorf("%s(%q) = %v, want an invalid run id error", name, runID, err)
			}
		}
	}
	wantSamples(t, m)
}
