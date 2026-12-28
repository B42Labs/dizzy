package designate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/identity/v3/tokens"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/B42Labs/dizzy/internal/designate/dnstest"
	"github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/telemetry"
)

// TestMain silences the client's log lines so the package's test output stays
// readable. A test that asserts on one installs its own handler.
func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}

// The run, the project, and the names every test of the client uses.
const (
	testRun       = "a1b2c3d4"
	testProject   = "proj-1"
	zoneName      = "dizzy-a1b2c3d4-zone-0001.dizzy.test."
	recordsetName = "rs-0001.dizzy-a1b2c3d4-zone-0001.dizzy.test."
)

var (
	zone         = resource.Resource{Kind: KindZone, Logical: "zone-0001", Name: zoneName, ID: "z1"}
	rs1          = resource.Resource{Kind: KindRecordset, Logical: "zone-0001-rs-0001", Name: recordsetName, ID: "r1"}
	plannedZone  = plan.Zone{Name: "zone-0001"}
	plannedRS    = plan.Recordset{Name: "zone-0001-rs-0001", Zone: "zone-0001", Label: "rs-0001", Type: "A", TTL: 300, Records: []string{"192.0.2.1", "192.0.2.2"}}
	zonePath     = "/v2/zones/z1"
	rsPath       = "/v2/zones/z1/recordsets/r1"
	rsListPath   = "/v2/zones/z1/recordsets"
	overQuota    = `{"code":413,"type":"over_quota","message":"Quota exceeded for zones."}`
	duplicate    = `{"code":409,"type":"duplicate_recordset","message":"Duplicate RecordSet"}`
	unavailable  = reply{503, `{"message":"no worker"}`}
	notFound     = reply{404, `{"code":404,"type":"zone_not_found"}`}
	zoneStamp    = "dizzy:run=a1b2c3d4 dizzy:type=zone"
	rsStamp      = "dizzy:run=a1b2c3d4 dizzy:type=recordset"
	emptyZones   = reply{200, `{"zones":[]}`}
	emptyRecords = reply{200, `{"recordsets":[]}`}
)

// respErr builds a gophercloud unexpected-response error for the given status,
// the shape the classifiers branch on.
func respErr(status int) error {
	return gophercloud.ErrUnexpectedResponseCode{Actual: status}
}

// reply is one canned response. A status of 0 drops the connection without an
// answer, which gophercloud reports as an error without a status.
type reply struct {
	status int
	body   string
}

// request is one request a fakeAPI received.
type request struct {
	method, path string
	query        url.Values
	header       http.Header
	body         string
}

// fakeAPI answers each "METHOD /path" with its canned replies in order, the last
// one again once they are used up, and fails the test on any other.
type fakeAPI struct {
	srv *httptest.Server

	mu       sync.Mutex
	replies  map[string][]reply
	requests []request
}

func newFakeAPI(t *testing.T, replies map[string][]reply) *fakeAPI {
	t.Helper()
	f := &fakeAPI{replies: replies}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		key := r.Method + " " + r.URL.Path
		f.mu.Lock()
		f.requests = append(f.requests, request{r.Method, r.URL.Path, r.URL.Query(), r.Header, string(body)})
		canned := f.replies[key]
		if len(canned) > 1 {
			f.replies[key] = canned[1:]
		}
		f.mu.Unlock()
		if len(canned) == 0 {
			t.Errorf("unexpected request %s?%s", key, r.URL.RawQuery)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		if canned[0].status == 0 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijacking the connection: %v", err)
				return
			}
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(canned[0].status)
		_, _ = io.WriteString(w, canned[0].body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// seen returns the requests so far.
func (f *fakeAPI) seen() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// wantRequests fails the test unless the fake received exactly want, each as
// "METHOD /path", in order.
func (f *fakeAPI) wantRequests(t *testing.T, want ...string) {
	t.Helper()
	var got []string
	for _, r := range f.seen() {
		got = append(got, r.method+" "+r.path)
	}
	if !slices.Equal(got, want) {
		t.Errorf("requests = %q, want %q", got, want)
	}
}

// service returns a service client whose calls hit the fake below /v2/, the path
// openstack.NewDNSV2 appends. token is the body of its auth result, none when it
// is nil.
func (f *fakeAPI) service(t *testing.T, token map[string]any) *gophercloud.ServiceClient {
	t.Helper()
	gc := &gophercloud.ServiceClient{
		ProviderClient: &gophercloud.ProviderClient{},
		Endpoint:       f.srv.URL + "/",
		ResourceBase:   f.srv.URL + "/v2/",
	}
	if token != nil {
		ar := tokens.CreateResult{}
		ar.Body = map[string]any{"token": token}
		if err := gc.SetTokenAndAuthResult(ar); err != nil {
			t.Fatalf("SetTokenAndAuthResult: %v", err)
		}
	}
	return gc
}

// projectToken is the auth result of a token for testProject, and domainToken
// one that names no project.
var (
	projectToken = map[string]any{"project": map[string]any{"id": testProject}}
	domainToken  = map[string]any{"domain": map[string]any{"id": "default"}}
)

// client returns a Client of testRun with a token for testProject whose calls
// hit the fake, and the Collector it records into.
func (f *fakeAPI) client(t *testing.T) (*Client, *metrics.Collector) {
	t.Helper()
	m := metrics.NewCollector()
	return New(f.service(t, projectToken), testRun, m, Options{}), m
}

// zoneJSON renders a zone of testProject as Designate does.
func zoneJSON(id, name, status, action, description string) string {
	return projectZoneJSON(testProject, id, name, status, action, description)
}

func projectZoneJSON(project, id, name, status, action, description string) string {
	return fmt.Sprintf(`{"id":%q,"project_id":%q,"name":%q,"status":%q,"action":%q,"description":%q,"type":"PRIMARY"}`,
		id, project, name, status, action, description)
}

// rsJSON renders an A recordset as Designate does.
func rsJSON(id, name, status, action, description string, ttl int, records ...string) string {
	return fmt.Sprintf(`{"id":%q,"name":%q,"type":"A","status":%q,"action":%q,"description":%q,"ttl":%d,"records":["%s"]}`,
		id, name, status, action, description, ttl, strings.Join(records, `","`))
}

// list renders a listing answer with items under key.
func list(key string, items ...string) reply {
	return reply{200, fmt.Sprintf(`{%q:[%s]}`, key, strings.Join(items, ","))}
}

// sampled renders the samples m holds as "type attempted/failed", in the order
// of the types, and its error kinds as "kind=count".
func sampled(m *metrics.Collector) string {
	agg := m.Aggregate(time.Second)
	var parts []string
	for _, s := range agg.ByType {
		parts = append(parts, fmt.Sprintf("%s %d/%d", s.Type, s.Attempted, s.Failed))
	}
	for _, e := range agg.Errors {
		parts = append(parts, fmt.Sprintf("%s=%d", e.Kind, e.Count))
	}
	return strings.Join(parts, " ")
}

// readiness renders the time-to-ready samples m holds as "type ok/count".
func readiness(m *metrics.Collector) string {
	var parts []string
	for _, r := range m.Aggregate(time.Second).Readiness {
		parts = append(parts, fmt.Sprintf("%s %d/%d", r.Type, r.OK, r.Count))
	}
	return strings.Join(parts, " ")
}

// captureLog sends the process-wide default logger to the returned buffer until
// the test ends. A test that calls it must not run in parallel.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

// fastPolls shrinks the poll intervals for the duration of the test, so waits
// finish in milliseconds, and returns a context far above what a wait needs, so
// one that never ends fails its test instead of hanging the test binary. A test
// that calls it must not run in parallel.
func fastPolls(t *testing.T) context.Context {
	t.Helper()
	prevInitial, prevMax := pollInitial, pollMax
	pollInitial, pollMax = time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { pollInitial, pollMax = prevInitial, prevMax })
	return deadline(t, 5*time.Second)
}

// deadline returns a context that ends after d.
func deadline(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

// refused returns the error of a request to a port nobody listens on.
func refused(t *testing.T) error {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	resp, err := http.Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("the closed server answered")
	}
	return err
}

func TestErrKind(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"ErrPropagation", fmt.Errorf("x: %w", ErrPropagation), "propagation_error"},
		{"ErrMismatch", fmt.Errorf("x: %w", ErrMismatch), "mismatch"},
		{"ErrNoAnswer", fmt.Errorf("x: %w", ErrNoAnswer), "no_answer"},
		{"ErrQuota", fmt.Errorf("x: %w", ErrQuota), "quota"},
		{"ErrNoProject", ErrNoProject, "other"},
		{"413", respErr(413), "quota"},
		{"wrapped 413", wrapWrite("creating", KindZone, "zone-0001", respErr(413)), "quota"},
		{"400", respErr(400), "http_400"},
		{"401", respErr(401), "http_401"},
		{"403", respErr(403), "http_403"},
		{"404", respErr(404), "http_404"},
		{"409", respErr(409), "http_409"},
		{"429", respErr(429), "http_429"},
		{"500", respErr(500), "http_500"},
		{"502", respErr(502), "http_502"},
		{"503", respErr(503), "http_503"},
		{"504", respErr(504), "http_504"},
		{"418", respErr(418), "http_other"},
		{"refused connection", refused(t), "other"},
		{"deadline", fmt.Errorf("x: %w", context.DeadlineExceeded), "timeout"},
		{"cancel", fmt.Errorf("x: %w", context.Canceled), "canceled"},
	} {
		if got := errKind(tc.err); got != tc.want {
			t.Errorf("errKind(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestIsRetryable asserts that only a rate limit and a 5xx a second attempt can
// get past are retried, and a 409, which Designate answers to a duplicate alone,
// is not.
func TestIsRetryable(t *testing.T) {
	for _, code := range []int{429, 500, 502, 503, 504} {
		if err := fmt.Errorf("x: %w", respErr(code)); !IsRetryable(err) {
			t.Errorf("IsRetryable(%d) = false, want true", code)
		}
	}
	for name, err := range map[string]error{
		"nil":                nil,
		"400":                respErr(400),
		"403":                respErr(403),
		"404":                respErr(404),
		"409":                respErr(409),
		"413":                wrapWrite("creating", KindZone, "zone-0001", respErr(413)),
		"418":                respErr(418),
		"501":                respErr(501),
		"ErrQuota":           ErrQuota,
		"ErrPropagation":     ErrPropagation,
		"ErrMismatch":        ErrMismatch,
		"ErrNoAnswer":        ErrNoAnswer,
		"ErrNoProject":       ErrNoProject,
		"refused connection": refused(t),
		"deadline":           context.DeadlineExceeded,
		"cancel":             context.Canceled,
	} {
		if IsRetryable(err) {
			t.Errorf("IsRetryable(%s) = true, want false", name)
		}
	}
}

func TestIsNotFound(t *testing.T) {
	if err := fmt.Errorf("x: %w", respErr(404)); !IsNotFound(err) {
		t.Error("IsNotFound(404) = false, want true")
	}
	for _, err := range []error{nil, respErr(400), respErr(409), respErr(503), ErrPropagation, context.DeadlineExceeded, errNoZone} {
		if IsNotFound(err) {
			t.Errorf("IsNotFound(%v) = true, want false", err)
		}
	}
}

// TestMayHaveLanded asserts a create counts as possibly done only when the
// server may have got that far. A 409 says that an earlier one is, which
// createAdopting handles on its own.
func TestMayHaveLanded(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"nil":                {nil, false},
		"missing input":      {gophercloud.ErrMissingInput{Argument: "name"}, false},
		"invalid input":      {gophercloud.ErrInvalidInput{}, false},
		"400":                {respErr(400), false},
		"409":                {respErr(409), false},
		"413":                {respErr(413), false},
		"418":                {respErr(418), false},
		"429":                {respErr(429), false},
		"503":                {respErr(503), true},
		"refused connection": {refused(t), true},
		"deadline":           {context.DeadlineExceeded, true},
		"cancel":             {context.Canceled, true},
	} {
		if got := mayHaveLanded(tc.err); got != tc.want {
			t.Errorf("mayHaveLanded(%s) = %v, want %v", name, got, tc.want)
		}
	}
}

// TestNextBackoff pins the wait between two polls: 200ms, growing by half up to
// 2s.
func TestNextBackoff(t *testing.T) {
	var got []time.Duration
	for b := pollInitial; len(got) < 8; b = nextBackoff(b) {
		got = append(got, b)
	}
	want := []time.Duration{200 * time.Millisecond, 300 * time.Millisecond, 450 * time.Millisecond, 675 * time.Millisecond,
		1012500 * time.Microsecond, 1518750 * time.Microsecond, 2 * time.Second, 2 * time.Second}
	if !slices.Equal(got, want) {
		t.Errorf("backoff = %v, want %v", got, want)
	}
}

// TestNullAnswers asserts an answer whose body is null, which gophercloud
// decodes into a nil object without an error, is an error everywhere and never
// a crash.
func TestNullAnswers(t *testing.T) {
	null := []reply{{200, "null"}}
	f := newFakeAPI(t, map[string][]reply{
		"POST /v2/zones":     {{202, "null"}},
		"GET /v2/zones":      {emptyZones},
		"GET " + zonePath:    null,
		"POST " + rsListPath: {{202, "null"}},
		"GET " + rsListPath:  {emptyRecords},
		"GET " + rsPath:      null,
	})
	ctx := fastPolls(t)
	c, _ := f.client(t)
	if _, err := c.CreateZone(ctx, plannedZone, "dizzy.test."); !errors.Is(err, errNoZone) {
		t.Errorf("CreateZone() = %v, want errNoZone", err)
	}
	if _, err := c.CreateRecordset(ctx, plannedRS, "z1", "dizzy.test."); !errors.Is(err, errNoRecordset) {
		t.Errorf("CreateRecordset() = %v, want errNoRecordset", err)
	}
	if _, exists, err := c.Observe(ctx, zone); exists || !errors.Is(err, errNoZone) {
		t.Errorf("Observe() = %v, %v, want errNoZone", exists, err)
	}
	if _, exists, err := c.ObserveRecordset(ctx, rs1, "z1"); exists || !errors.Is(err, errNoRecordset) {
		t.Errorf("ObserveRecordset() = %v, %v, want errNoRecordset", exists, err)
	}
	if err := c.WaitForZone(deadline(t, 150*time.Millisecond), zone); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), errNoZone.Error()) {
		t.Errorf("WaitForZone() = %v, want a deadline that names the last poll", err)
	}
}

// TestOperationLabels pins the kind and operation every method records live, the
// labels a dashboard or an alert selects by.
func TestOperationLabels(t *testing.T) {
	f := newFakeAPI(t, map[string][]reply{
		"POST /v2/zones":     {{202, zoneJSON("z1", zoneName, "PENDING", "CREATE", zoneStamp)}},
		"GET /v2/zones":      {emptyZones},
		"GET " + zonePath:    {{200, zoneJSON("z1", zoneName, "ERROR", "CREATE", zoneStamp)}},
		"DELETE " + zonePath: {{202, zoneJSON("z1", zoneName, "PENDING", "DELETE", zoneStamp)}},
		"POST " + rsListPath: {{202, rsJSON("r1", recordsetName, "PENDING", "CREATE", rsStamp, 300, "192.0.2.1")}},
		"GET " + rsListPath:  {list("recordsets", rsJSON("r1", recordsetName, "ERROR", "CREATE", rsStamp, 300, "192.0.2.1"))},
		"GET " + rsPath:      {{200, rsJSON("r1", recordsetName, "ERROR", "CREATE", rsStamp, 300, "192.0.2.1")}},
		"PUT " + rsPath:      {{202, rsJSON("r1", recordsetName, "PENDING", "UPDATE", rsStamp, 300, "192.0.2.1")}},
		"DELETE " + rsPath:   {{202, ""}},
		"GET " + nsPath:      {listing("ns1.")},
	})
	resolving(t, map[string][]string{"ns1.": {dnstest.New(t, serving(t, plannedRS)).Addr()}})
	ctx := fastPolls(t)
	for _, tc := range []struct {
		name string
		call func(*Client) error
		want []string
	}{
		{"CreateZone", func(c *Client) error { _, err := c.CreateZone(ctx, plannedZone, "dizzy.test."); return err }, []string{"zone/create"}},
		{"DeleteZone", func(c *Client) error { return c.DeleteZone(ctx, zone) }, []string{"zone/delete"}},
		{"ListZonesByRun", func(c *Client) error { _, err := c.ListZonesByRun(ctx, testRun); return err }, []string{"zone/list"}},
		{"ListZonesByAnyRun", func(c *Client) error { _, err := c.ListZonesByAnyRun(ctx); return err }, []string{"zone/list"}},
		{"Observe", func(c *Client) error { _, _, err := c.Observe(ctx, zone); return err }, []string{"zone/get"}},
		{"CreateRecordset", func(c *Client) error {
			_, err := c.CreateRecordset(ctx, plannedRS, "z1", "dizzy.test.")
			return err
		}, []string{"recordset/create"}},
		{"UpdateRecordset", func(c *Client) error { return c.UpdateRecordset(ctx, rs1, "z1", plannedRS) }, []string{"recordset/update"}},
		{"DeleteRecordset", func(c *Client) error { return c.DeleteRecordset(ctx, rs1, "z1") }, []string{"recordset/delete"}},
		{"ObserveRecordset", func(c *Client) error { _, _, err := c.ObserveRecordset(ctx, rs1, "z1"); return err }, []string{"recordset/get"}},
		// A wait records only the poll that found an ERROR.
		{"WaitForZone", func(c *Client) error { return wantPropagation(c.WaitForZone(ctx, zone)) }, []string{"zone/get"}},
		{"WaitForZoneGone", func(c *Client) error { return wantPropagation(c.WaitForZoneGone(ctx, zone)) }, []string{"zone/get"}},
		{"WaitForRecordset", func(c *Client) error { return wantPropagation(c.WaitForRecordset(ctx, rs1, "z1")) }, []string{"recordset/get"}},
		{"WaitForRecordsetGone", func(c *Client) error { return wantPropagation(c.WaitForRecordsetGone(ctx, rs1, "z1")) }, []string{"recordset/get"}},
		{"WaitForRecordsets", func(c *Client) error {
			_, err := c.WaitForRecordsets(ctx, "z1", []Write{{Recordset: rs1, Answered: time.Now()}})
			return wantPropagation(err)
		}, []string{"recordset/list"}},
		{"LookupRecordset", func(c *Client) error { return lookup(ctx, c, time.Now()) }, []string{"nameserver/list", "recordset/lookup"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := f.client(t)
			reader := export(t, c)
			if err := tc.call(c); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if got := exportedOperations(t, reader); !slices.Equal(got, tc.want) {
				t.Errorf("%s exported %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

// wantPropagation turns the ErrPropagation of a wait into nil and anything else
// into an error.
func wantPropagation(err error) error {
	if errors.Is(err, ErrPropagation) {
		return nil
	}
	return fmt.Errorf("want ErrPropagation, got %w", err)
}

// export attaches telemetry to c and returns the reader that collects it.
func export(t *testing.T, c *Client) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	tel, err := telemetry.NewWithProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	if err != nil {
		t.Fatalf("NewWithProvider: %v", err)
	}
	c.SetTelemetry(tel)
	return reader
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
