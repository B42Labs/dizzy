package placement

import (
	"errors"
	"slices"
	"testing"

	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
)

// TestCreateResourceClass asserts the idempotent PUT under the custom name, and
// a 403 that wraps ErrForbidden.
func TestCreateResourceClass(t *testing.T) {
	f := newFakeAPI(t, map[string][]answer{"PUT /resource_classes/CUSTOM_DIZZY_A1B2C3D4_RC_0001": {{201, ""}, {204, ""}, {403, ""}}})
	c, m := f.client(Options{})
	want := resource.Resource{Kind: KindResourceClass, Logical: "rc-0001", Name: "CUSTOM_DIZZY_A1B2C3D4_RC_0001", ID: "CUSTOM_DIZZY_A1B2C3D4_RC_0001"}
	for range 2 {
		if got, err := c.CreateResourceClass(t.Context(), plan.ResourceClass{Name: "rc-0001"}); got != want || err != nil {
			t.Errorf("CreateResourceClass() = %+v, %v, want %+v, nil", got, err, want)
		}
	}
	if got, err := c.CreateResourceClass(t.Context(), plan.ResourceClass{Name: "rc-0001"}); got != (resource.Resource{}) || !errors.Is(err, ErrForbidden) {
		t.Errorf("CreateResourceClass() = %+v, %v, want the zero Resource and ErrForbidden", got, err)
	}
	wantSamples(t, m, "resource_class 2/3", "http_403 x1")
}

// TestCreateResourceClassMapped asserts a class mapped to a standard one sends
// no request and names nothing cleanup could delete.
func TestCreateResourceClassMapped(t *testing.T) {
	f := newFakeAPI(t, nil)
	c, m := f.client(Options{Classes: map[string]string{"rc-0001": "VCPU"}})
	if got, err := c.CreateResourceClass(t.Context(), plan.ResourceClass{Name: "rc-0001"}); got != (resource.Resource{}) || err != nil {
		t.Errorf("CreateResourceClass() = %+v, %v, want the zero Resource, nil", got, err)
	}
	wantSamples(t, m)
}

// TestListResourceClasses asserts the client-side filter by run and by any run.
func TestListResourceClasses(t *testing.T) {
	body := `{"resource_classes":[{"name":"VCPU"},{"name":"CUSTOM_DIZZY_A1B2C3D4_RC_0002"},{"name":"CUSTOM_DIZZY_FFFFFFFF_RC_0001"},{"name":"CUSTOM_DIZZY_A1B2C3D4_GOLD"}]}`
	f := newFakeAPI(t, map[string][]answer{"GET /resource_classes": {{200, body}, {200, body}, {500, ""}}})
	c, m := f.client(Options{})
	mine := resource.Resource{Kind: KindResourceClass, Logical: "rc-0002", Name: "CUSTOM_DIZZY_A1B2C3D4_RC_0002", ID: "CUSTOM_DIZZY_A1B2C3D4_RC_0002"}
	other := resource.Resource{Kind: KindResourceClass, Logical: "rc-0001", Name: "CUSTOM_DIZZY_FFFFFFFF_RC_0001", ID: "CUSTOM_DIZZY_FFFFFFFF_RC_0001"}
	if got, err := c.ListResourceClassesByRun(t.Context(), testRun); err != nil || !slices.Equal(got, []resource.Resource{mine}) {
		t.Errorf("ListResourceClassesByRun() = %+v, %v, want only %+v", got, err, mine)
	}
	if got, err := c.ListResourceClassesByAnyRun(t.Context()); err != nil || !slices.Equal(got, []resource.Resource{mine, other}) {
		t.Errorf("ListResourceClassesByAnyRun() = %+v, %v, want %+v and %+v", got, err, mine, other)
	}
	if _, err := c.ListResourceClassesByRun(t.Context(), testRun); !IsRetryable(err) {
		t.Errorf("ListResourceClassesByRun() = %v, want the retryable 500", err)
	}
	wantSamples(t, m, "resource_class 2/3", "http_500 x1")
}
