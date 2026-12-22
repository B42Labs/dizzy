package placement

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/telemetry"
)

// TestMain silences the client's log lines so the package's test output stays
// readable. A test that asserts on one installs its own handler.
func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}

// testRun is the run id the pinned UUIDs of identity_test.go belong to.
const testRun = "a1b2c3d4"

// The error bodies Placement answers a 409 with.
var (
	concurrentUpdate = conflictBody(codeConcurrentUpdate)
	duplicateName    = conflictBody(codeDuplicateName)
)

func conflictBody(code string) string {
	return fmt.Sprintf(`{"errors":[{"status":409,"title":"Conflict","detail":"d","request_id":"r","code":%q}]}`, code)
}

// answer is one canned response.
type answer struct {
	status int
	body   string
}

// request is one request a fakeAPI received.
type request struct {
	method, path, query, version string
	body                         map[string]any
}

// fakeAPI answers each "METHOD /path" with its canned answers in order, the
// last one again once they are used up, and fails the test on any other.
type fakeAPI struct {
	srv *httptest.Server

	mu       sync.Mutex
	answers  map[string][]answer
	requests []request
}

func newFakeAPI(t *testing.T, answers map[string][]answer) *fakeAPI {
	t.Helper()
	f := &fakeAPI{answers: answers}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		req := request{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, version: r.Header.Get("OpenStack-API-Version")}
		if len(data) > 0 {
			if err := json.Unmarshal(data, &req.body); err != nil {
				t.Errorf("%s %s: body %q is no JSON object: %v", r.Method, r.URL.Path, data, err)
			}
		}
		key := r.Method + " " + r.URL.Path
		f.mu.Lock()
		f.requests = append(f.requests, req)
		queue := f.answers[key]
		if len(queue) > 1 {
			f.answers[key] = queue[1:]
		}
		f.mu.Unlock()
		if len(queue) == 0 {
			t.Errorf("unexpected request %s", key)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(queue[0].status)
		_, _ = io.WriteString(w, queue[0].body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// serviceClient is a client pinned to 1.38 that talks to f.
func (f *fakeAPI) serviceClient() *gophercloud.ServiceClient {
	return &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{},
		Endpoint:       f.srv.URL + "/",
		Type:           "placement",
		Microversion:   "1.38",
	}
}

// client is a Client of testRun against f, with its collector.
func (f *fakeAPI) client(o Options) (*Client, *metrics.Collector) {
	m := metrics.NewCollector()
	return New(f.serviceClient(), testRun, m, o), m
}

// lines renders the received requests as "METHOD /path?query".
func (f *fakeAPI) lines() []string {
	var out []string
	for _, r := range f.requests {
		line := r.method + " " + r.path
		if r.query != "" {
			line += "?" + r.query
		}
		out = append(out, line)
	}
	return out
}

// wantSamples asserts the collector holds exactly the samples want lists, one
// "type succeeded/attempted" per type in alphabetical order, followed by one
// "errkind xcount" per error kind.
func wantSamples(t *testing.T, m *metrics.Collector, want ...string) {
	t.Helper()
	agg := m.Aggregate(0)
	var got []string
	for _, s := range agg.ByType {
		got = append(got, fmt.Sprintf("%s %d/%d", s.Type, s.Succeeded, s.Attempted))
	}
	for _, e := range agg.Errors {
		got = append(got, fmt.Sprintf("%s x%d", e.Kind, e.Count))
	}
	if !slices.Equal(got, want) {
		t.Errorf("samples = %q, want %q", got, want)
	}
}

// wantJSON asserts a decoded request body equals the JSON object want.
func wantJSON(t *testing.T, got map[string]any, want string) {
	t.Helper()
	var w map[string]any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad want %q: %v", want, err)
	}
	g, _ := json.Marshal(got)
	e, _ := json.Marshal(w)
	if !bytes.Equal(g, e) {
		t.Errorf("body = %s, want %s", g, e)
	}
}

// captureLog redirects the default logger into the returned buffer for the rest
// of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// respErr builds a gophercloud unexpected-response error for the given status
// and body, the shape the classifiers branch on.
func respErr(status int, body string) error {
	return gophercloud.ErrUnexpectedResponseCode{Actual: status, Body: []byte(body)}
}

// TestClassification pins the two labels of every kind of error, and which of
// them is resent as it is. Only a 409 whose body names a concurrent update is a
// generation conflict; any other 409 stays http_409.
func TestClassification(t *testing.T) {
	for _, tc := range []struct {
		name              string
		err               error
		errKind, opLabel  string
		retryable, stale  bool
		forbidden, absent bool
	}{
		{name: "nil"},
		{name: "concurrent update", err: respErr(409, concurrentUpdate), errKind: "generation_conflict", opLabel: "generation_conflict", stale: true},
		{name: "second error is a concurrent update", err: respErr(409, `{"errors":[{"code":"x"},{"code":"placement.concurrent_update"}]}`), errKind: "generation_conflict", opLabel: "generation_conflict", stale: true},
		{name: "duplicate name", err: respErr(409, duplicateName), errKind: "http_409", opLabel: "other"},
		{name: "provider in use", err: respErr(409, conflictBody("placement.resource_provider.inuse")), errKind: "http_409", opLabel: "other"},
		{name: "provider with children", err: respErr(409, conflictBody("placement.resource_provider.cannot_delete_parent")), errKind: "http_409", opLabel: "other"},
		{name: "inventory in use", err: respErr(409, conflictBody("placement.inventory.inuse")), errKind: "http_409", opLabel: "other"},
		{name: "undefined code", err: respErr(409, conflictBody("placement.undefined_code")), errKind: "http_409", opLabel: "other"},
		{name: "409 with an empty body", err: respErr(409, ""), errKind: "http_409", opLabel: "other"},
		{name: "409 with an HTML body", err: respErr(409, "<html>placement.concurrent_update</html>"), errKind: "http_409", opLabel: "other"},
		{name: "concurrent update on another status", err: respErr(400, concurrentUpdate), errKind: "http_400", opLabel: "other"},
		{name: "403", err: respErr(403, ""), errKind: "http_403", opLabel: "forbidden", forbidden: true},
		{name: "404", err: respErr(404, ""), errKind: "http_404", opLabel: "not-found", absent: true},
		{name: "429", err: respErr(429, ""), errKind: "http_429", opLabel: "transient", retryable: true},
		{name: "500", err: respErr(500, ""), errKind: "http_500", opLabel: "transient", retryable: true},
		{name: "503", err: respErr(503, ""), errKind: "http_503", opLabel: "transient", retryable: true},
		{name: "418 collapses", err: respErr(418, ""), errKind: "http_other", opLabel: "other"},
		{name: "timeout", err: context.DeadlineExceeded, errKind: "timeout", opLabel: "timeout"},
		{name: "canceled", err: context.Canceled, errKind: "canceled", opLabel: "canceled"},
		{name: "no status", err: errors.New("dial tcp"), errKind: "other", opLabel: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Wrapping, as every client method does, changes no answer but errKind's
			// input, which is always the raw error.
			for _, err := range []error{tc.err, wrapWrite(tc.err, "writing %s", "x")} {
				if got := ClassifyOperationError(err); got != tc.opLabel {
					t.Errorf("ClassifyOperationError(%v) = %q, want %q", err, got, tc.opLabel)
				}
				if got := IsRetryable(err); got != tc.retryable {
					t.Errorf("IsRetryable(%v) = %v, want %v", err, got, tc.retryable)
				}
				if got := IsGenerationConflict(err); got != tc.stale {
					t.Errorf("IsGenerationConflict(%v) = %v, want %v", err, got, tc.stale)
				}
				if got := IsForbidden(err); got != tc.forbidden {
					t.Errorf("IsForbidden(%v) = %v, want %v", err, got, tc.forbidden)
				}
				if got := IsNotFound(err); got != tc.absent {
					t.Errorf("IsNotFound(%v) = %v, want %v", err, got, tc.absent)
				}
			}
			if got := errKind(tc.err); got != tc.errKind {
				t.Errorf("errKind(%v) = %q, want %q", tc.err, got, tc.errKind)
			}
		})
	}
}

// TestWrapWrite asserts a write's error wraps the sentinel the executor matches
// and keeps the gophercloud error, and that success stays nil.
func TestWrapWrite(t *testing.T) {
	if err := wrapWrite(nil, "x"); err != nil {
		t.Errorf("wrapWrite(nil) = %v, want nil", err)
	}
	for _, tc := range []struct {
		err      error
		sentinel error
	}{
		{respErr(403, ""), ErrForbidden},
		{respErr(409, concurrentUpdate), ErrGenerationConflict},
		{respErr(409, duplicateName), nil},
		{respErr(500, ""), nil},
	} {
		got := wrapWrite(tc.err, "claiming %q", "alloc-0001")
		if !strings.HasPrefix(got.Error(), `claiming "alloc-0001": `) {
			t.Errorf("error %q lacks its context", got)
		}
		for _, sentinel := range []error{ErrForbidden, ErrGenerationConflict} {
			if errors.Is(got, sentinel) != (sentinel == tc.sentinel) {
				t.Errorf("errors.Is(%v, %v) = %v", got, sentinel, errors.Is(got, sentinel))
			}
		}
		if httpStatus(got) != httpStatus(tc.err) {
			t.Errorf("status of %v = %d, want %d", got, httpStatus(got), httpStatus(tc.err))
		}
	}
}

// deletable names one resource per kind with the path that addresses it.
var deletable = []struct {
	r    resource.Resource
	path string
}{
	{resource.Resource{Kind: KindProvider, ID: "u1"}, "/resource_providers/u1"},
	{resource.Resource{Kind: KindResourceClass, ID: "CUSTOM_X"}, "/resource_classes/CUSTOM_X"},
	{resource.Resource{Kind: KindTrait, ID: "CUSTOM_Y"}, "/traits/CUSTOM_Y"},
	{resource.Resource{Kind: KindAllocation, ID: "c1"}, "/allocations/c1"},
}

// TestDelete asserts each kind goes to its own collection, that a 404 is told
// apart from a failure, and that a kind without a resource of its own is
// refused.
func TestDelete(t *testing.T) {
	for _, tc := range deletable {
		t.Run(string(tc.r.Kind), func(t *testing.T) {
			f := newFakeAPI(t, map[string][]answer{"DELETE " + tc.path: {{204, ""}, {404, ""}, {409, conflictBody("placement.resource_provider.inuse")}}})
			c, m := f.client(Options{})
			if err := c.Delete(t.Context(), tc.r); err != nil {
				t.Errorf("Delete() = %v, want nil", err)
			}
			if err := c.Delete(t.Context(), tc.r); !IsNotFound(err) {
				t.Errorf("Delete() of a gone resource = %v, want a 404", err)
			}
			if err := c.Delete(t.Context(), tc.r); err == nil || IsNotFound(err) || IsGenerationConflict(err) {
				t.Errorf("Delete() of a resource in use = %v, want a plain 409", err)
			}
			wantSamples(t, m, string(tc.r.Kind)+" 1/3", "http_404 x1", "http_409 x1")
		})
	}

	c, _ := newFakeAPI(t, nil).client(Options{})
	if err := c.Delete(t.Context(), resource.Resource{Kind: KindInventory, ID: "x"}); err == nil || !strings.Contains(err.Error(), "unsupported kind") {
		t.Errorf("Delete() of an inventory = %v, want an unsupported kind error", err)
	}
}

// TestObserve asserts what the status table is built from: a provider's
// generation, an empty status for the kinds without one, and false for a 404
// and for a consumer without allocations.
func TestObserve(t *testing.T) {
	live := map[resource.Kind]answer{
		KindProvider:      {200, `{"uuid":"u1","name":"n","generation":7}`},
		KindResourceClass: {200, `{"name":"CUSTOM_X"}`},
		KindTrait:         {204, ""},
		KindAllocation:    {200, `{"allocations":{"u1":{"resources":{"CUSTOM_X":1}}},"consumer_generation":1}`},
	}
	for _, tc := range deletable {
		t.Run(string(tc.r.Kind), func(t *testing.T) {
			f := newFakeAPI(t, map[string][]answer{"GET " + tc.path: {live[tc.r.Kind], {404, ""}, {500, ""}}})
			c, _ := f.client(Options{})
			wantStatus := ""
			if tc.r.Kind == KindProvider {
				wantStatus = "generation 7"
			}
			if status, exists, err := c.Observe(t.Context(), tc.r); status != wantStatus || !exists || err != nil {
				t.Errorf("Observe() = %q, %v, %v, want %q, true, nil", status, exists, err, wantStatus)
			}
			if status, exists, err := c.Observe(t.Context(), tc.r); status != "" || exists || err != nil {
				t.Errorf("Observe() of a gone resource = %q, %v, %v, want \"\", false, nil", status, exists, err)
			}
			if _, _, err := c.Observe(t.Context(), tc.r); err == nil {
				t.Error("Observe() = nil for a 500, want an error")
			}
		})
	}

	f := newFakeAPI(t, map[string][]answer{"GET /allocations/c1": {{200, `{"allocations":{}}`}}})
	c, _ := f.client(Options{})
	if _, exists, err := c.Observe(t.Context(), resource.Resource{Kind: KindAllocation, ID: "c1"}); exists || err != nil {
		t.Errorf("Observe() of a consumer without allocations = %v, %v, want false, nil", exists, err)
	}
	if _, _, err := c.Observe(t.Context(), resource.Resource{Kind: KindCandidateQuery, ID: "x"}); err == nil || !strings.Contains(err.Error(), "unsupported kind") {
		t.Errorf("Observe() of a query = %v, want an unsupported kind error", err)
	}
}

// TestOperationLabels pins the kind and operation every method records live, the
// labels a dashboard or an alert selects by.
func TestOperationLabels(t *testing.T) {
	const provider = `{"uuid":"u1","name":"n","generation":1}`
	f := newFakeAPI(t, map[string][]answer{
		"PUT /resource_classes/CUSTOM_DIZZY_A1B2C3D4_RC_0001":                  {{201, ""}},
		"PUT /traits/CUSTOM_DIZZY_A1B2C3D4_TR_0001":                            {{201, ""}},
		"POST /resource_providers":                                             {{200, provider}},
		"GET /resource_providers":                                              {{200, `{"resource_providers":[]}`}},
		"GET /resource_providers/u1":                                           {{200, provider}},
		"DELETE /resource_providers/u1":                                        {{204, ""}},
		"PUT /resource_providers/u1/inventories":                               {{200, `{"resource_provider_generation":1}`}},
		"PUT /resource_providers/u1/inventories/CUSTOM_DIZZY_A1B2C3D4_RC_0001": {{200, `{"resource_provider_generation":1}`}},
		"PUT /resource_providers/u1/traits":                                    {{200, `{"resource_provider_generation":1}`}},
		"PUT /resource_providers/u1/aggregates":                                {{200, `{"resource_provider_generation":1}`}},
		"GET /allocation_candidates":                                           {{200, `{"allocation_requests":[]}`}},
		"PUT /allocations/" + alloc1:                                           {{204, ""}},
		"GET /allocations/" + alloc1:                                           {{200, `{"allocations":{"u1":{}},"consumer_type":"DIZZY"}`}},
		"GET /resource_providers/u1/allocations":                               {{200, `{"allocations":{"` + alloc1 + `":{}}}`}},
		"GET /traits":                                                          {{200, `{"traits":[]}`}},
		"GET /resource_classes":                                                {{200, `{"resource_classes":[]}`}},
	})
	ctx := t.Context()
	inv := plan.Inventory{ResourceClass: "rc-0001", Total: 2, UpdateTotalTo: 1}
	alloc := plan.Allocation{Name: "alloc-0001"}
	for _, tc := range []struct {
		name string
		call func(*Client) error
		want []string
	}{
		{"CreateResourceClass", func(c *Client) error {
			_, err := c.CreateResourceClass(ctx, plan.ResourceClass{Name: "rc-0001"})
			return err
		}, []string{"resource_class/create"}},
		{"CreateTrait", func(c *Client) error { _, err := c.CreateTrait(ctx, plan.Trait{Name: "tr-0001"}); return err }, []string{"trait/create"}},
		{"CreateProvider", func(c *Client) error { _, err := c.CreateProvider(ctx, plan.Provider{Name: "rp-0001"}); return err }, []string{"resource_provider/create"}},
		{"ProviderGeneration", func(c *Client) error { _, err := c.ProviderGeneration(ctx, "u1"); return err }, []string{"resource_provider/get"}},
		{"SetInventories", func(c *Client) error { _, err := c.SetInventories(ctx, "u1", nil, 0); return err }, []string{"inventory/create"}},
		{"SetTraits", func(c *Client) error { _, err := c.SetTraits(ctx, "u1", nil, 0); return err }, []string{"trait/associate"}},
		{"JoinRunAggregate", func(c *Client) error { _, err := c.JoinRunAggregate(ctx, "u1", 0); return err }, []string{"resource_provider/associate"}},
		{"QueryCandidates", func(c *Client) error { _, err := c.QueryCandidates(ctx, twoTraitQuery); return err }, []string{"candidate_query/query"}},
		{"Claim", func(c *Client) error { _, err := c.Claim(ctx, alloc, nil); return err }, []string{"allocation/claim"}},
		{"ConsumerGeneration", func(c *Client) error { _, err := c.ConsumerGeneration(ctx, alloc); return err }, []string{"allocation/get"}},
		{"UpdateInventoryTotal", func(c *Client) error { _, err := c.UpdateInventoryTotal(ctx, "u1", inv, 0); return err }, []string{"inventory/update"}},
		{"ListProvidersByRun", func(c *Client) error { _, err := c.ListProvidersByRun(ctx, testRun); return err }, []string{"resource_provider/list"}},
		{"ListTraitsByRun", func(c *Client) error { _, err := c.ListTraitsByRun(ctx, testRun); return err }, []string{"trait/list"}},
		{"ListResourceClassesByRun", func(c *Client) error { _, err := c.ListResourceClassesByRun(ctx, testRun); return err }, []string{"resource_class/list"}},
		{"ListConsumers", func(c *Client) error { _, err := c.ListConsumers(ctx, "u1"); return err }, []string{"allocation/get", "allocation/list"}},
		{"Delete", func(c *Client) error { return c.Delete(ctx, resource.Resource{Kind: KindProvider, ID: "u1"}) }, []string{"resource_provider/delete"}},
		{"Observe", func(c *Client) error {
			_, _, err := c.Observe(ctx, resource.Resource{Kind: KindProvider, ID: "u1"})
			return err
		}, []string{"resource_provider/get"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := sdkmetric.NewManualReader()
			tel, err := telemetry.NewWithProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
			if err != nil {
				t.Fatal(err)
			}
			c, _ := f.client(Options{})
			c.SetTelemetry(tel)
			if err := tc.call(c); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if got := exportedOperations(t, reader); !slices.Equal(got, tc.want) {
				t.Errorf("%s exported %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

// exportedOperations returns the sorted "kind/operation" pairs of the operation
// duration series reader holds.
func exportedOperations(t *testing.T, reader *sdkmetric.ManualReader) []string {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			data, ok := m.Data.(metricdata.Histogram[float64])
			if !ok || m.Name != "dizzy.operation.duration" {
				continue
			}
			for _, dp := range data.DataPoints {
				kind, _ := dp.Attributes.Value("kind")
				op, _ := dp.Attributes.Value("operation")
				out = append(out, kind.AsString()+"/"+op.AsString())
			}
		}
	}
	slices.Sort(out)
	return out
}
