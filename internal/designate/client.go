// Package designate wraps the gophercloud v2 DNS (Designate) calls used to apply
// a Designate plan against a real cloud. It is the ports-and-adapters seam to
// OpenStack for DNS: dizzy creates primary zones and the recordsets in them, and
// waits after every write until Designate reports the change on its nameservers.
// A lookup then asks those nameservers over DNS for what was written.
//
// Designate has neither tags nor metadata, so a run is identified by a name and
// a stamp in the description, both sent with the create: a zone is named
// dizzy-<id>-<logical>.<suffix>, and dizzy:run=<id> dizzy:type=<kind> is the
// description of every zone and recordset. Cleanup deletes zones alone, since
// Designate removes the recordsets of a zone with it.
//
// Designate refuses a second zone or recordset of one name, so a create whose
// answer was lost is looked up by name and stamp and adopted rather than posted
// again. Each call is timed through a metrics.Collector, and the time from a
// write until Designate reports it ACTIVE is recorded as the time-to-ready of
// the kind just written.
package designate

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gophercloud/gophercloud/v2"

	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/telemetry"
)

// Designate resource kinds. They double as the metrics "type" label and the
// value written under dizzy:type in the stamp.
const (
	KindZone      resource.Kind = "zone"
	KindRecordset resource.Kind = "recordset"
)

// ErrKindPropagation is the error kind of a zone or recordset that reached
// ERROR.
const ErrKindPropagation = "propagation_error"

// Status and action strings the waits and lookups branch on. ERROR means that
// Designate failed to bring a change to its nameservers. An object whose action
// is DELETE is on its way out, so a lookup for a lost create never adopts it.
const (
	statusActive = "ACTIVE"
	statusError  = "ERROR"
	actionDelete = "DELETE"
)

// listLimit is the page size every listing asks for, the most Designate grants.
// Its default of 20 would split the recordsets of one zone over several pages in
// every poll.
const listLimit = 1000

// ErrQuota is the sentinel a write wrapper wraps when Designate rejects the
// request because a quota was exceeded. The executor matches it with errors.Is
// to fail the run fast instead of retrying.
var ErrQuota = errors.New("designate: quota exceeded")

// ErrPropagation is the sentinel a wait wraps when a zone or recordset reached
// ERROR. It is never retryable: Designate tries a failed zone again on its own,
// minutes later.
var ErrPropagation = errors.New("designate: propagation to the nameservers failed")

// ErrNoProject is the sentinel ListZonesByAnyRun wraps when the auth result
// names no project: the sweep never lists beyond the token's project.
var ErrNoProject = errors.New("designate: project id unavailable from the auth result; the sweep never lists beyond the token's project")

// Client wraps the authenticated service client a Designate run drives, binding
// every created resource to a run id and recording timing into a Collector.
type Client struct {
	gc          *gophercloud.ServiceClient
	runID       string
	metrics     *metrics.Collector
	tel         *telemetry.Telemetry
	nameservers []Nameserver // what lookups ask; empty for the zone's own

	// mu guards the maps below, because the executor writes from several goroutines
	// at once.
	mu sync.Mutex
	// pending holds, under string(kind) + "/" + the cloud name, the creates whose
	// answer was lost and whose object a lookup did not find yet. The next create
	// of the name takes the entry and looks the name up before it posts.
	pending map[string]struct{}
	// listed holds, by zone ID, the nameservers lookups asked Designate for.
	listed map[string]*listedServers
}

// New returns a Client that names and stamps resources for runID, records timing
// into m, and looks recordsets up as opts says.
func New(gc *gophercloud.ServiceClient, runID string, m *metrics.Collector, opts Options) *Client {
	return &Client{
		gc: gc, runID: runID, metrics: m, nameservers: opts.Nameservers,
		pending: map[string]struct{}{}, listed: map[string]*listedServers{},
	}
}

// SetTelemetry attaches an OTEL export seam so each timed call and readiness
// sample is recorded live alongside the in-memory collector, which stays the
// source of truth for run records and reports. A nil t (the default after New)
// leaves export disabled: every telemetry call is a no-op.
func (c *Client) SetTelemetry(t *telemetry.Telemetry) {
	c.tel = t
}

// timed runs fn, records a Sample for the attempt (including the error
// classification extracted from any gophercloud error), mirrors the same
// measurement live into telemetry under the low-cardinality op label, and
// returns fn's error unchanged. The in-memory collector stays the source of
// truth for run records and reports; the telemetry record is additive and a
// no-op when export is disabled.
func (c *Client) timed(ctx context.Context, kind resource.Kind, op string, fn func(context.Context) error) error {
	start := time.Now()
	err := fn(ctx)
	c.record(ctx, kind, op, time.Since(start), err)
	return err
}

// record adds one sample for a call of kind and op that took d and ended with
// err to the collector, and mirrors it into telemetry under op. timed records
// through it, and so do the waits for the one poll that found an ERROR.
func (c *Client) record(ctx context.Context, kind resource.Kind, op string, d time.Duration, err error) {
	ek := errKind(err)
	c.metrics.Record(metrics.Sample{Type: string(kind), Duration: d, Success: err == nil, ErrKind: ek})
	c.tel.RecordOperation(ctx, string(kind), op, d, ek)
}

// recordReady records one time-to-ready sample of kind into both the collector
// and telemetry.
func (c *Client) recordReady(ctx context.Context, kind resource.Kind, d time.Duration, ok bool) {
	c.metrics.RecordReadiness(metrics.Readiness{Type: string(kind), Duration: d, OK: ok})
	c.tel.RecordTimeToReady(ctx, string(kind), d, ok)
}

// wrapWrite adds operation context to the error of a create or an update and,
// when the error is a quota rejection, threads ErrQuota into the chain so the
// executor can fail fast while preserving the underlying gophercloud error for
// classification.
func wrapWrite(verb string, kind resource.Kind, logical string, err error) error {
	if isQuota(err) {
		return fmt.Errorf("%s %s %q: %w: %w", verb, kind, logical, ErrQuota, err)
	}
	return fmt.Errorf("%s %s %q: %w", verb, kind, logical, err)
}

// httpStatus returns the HTTP status code carried by a gophercloud error, or 0
// when the error is nil or carries none.
func httpStatus(err error) int {
	var code gophercloud.ErrUnexpectedResponseCode
	if errors.As(err, &code) {
		return code.GetStatusCode()
	}
	return 0
}

// mayHaveLanded reports whether a create that failed with err may still have
// created its resource. gophercloud's input errors fail before the request is
// sent, and a status below 500 is Designate refusing the request, so none of
// these created anything. A 5xx can come after Designate committed, and an error
// without a status (a lost connection, a deadline, a cancel) leaves unknown
// whether the request arrived, so both may have landed.
func mayHaveLanded(err error) bool {
	if err == nil {
		return false
	}
	var missing gophercloud.ErrMissingInput
	var invalid gophercloud.ErrInvalidInput
	if errors.As(err, &missing) || errors.As(err, &invalid) {
		return false
	}
	if s := httpStatus(err); s != 0 {
		return s >= 500
	}
	return true
}

// errKind classifies an error into a stable, low-cardinality label for the
// metrics error breakdown. It returns the empty string for a nil error.
func errKind(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrPropagation):
		return ErrKindPropagation
	case errors.Is(err, ErrMismatch):
		return ErrKindMismatch
	case errors.Is(err, ErrNoAnswer):
		return ErrKindNoAnswer
	case isQuota(err):
		return "quota"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	// The status is the peer's: an endpoint behind a proxy, LB, or WAF can report
	// any 3-digit code, so bound the label to the codes the DNS API itself returns
	// and collapse the rest to http_other. This keeps error.kind a bounded enum
	// like every other metric label.
	switch s := httpStatus(err); s {
	case 0:
		return "other"
	case 400, 401, 403, 404, 409, 429, 500, 502, 503, 504:
		return fmt.Sprintf("http_%d", s)
	default:
		return "http_other"
	}
}

// IsRetryable reports whether err is a transient failure worth retrying: a 5xx a
// second attempt can get past, or a 429 rate-limit. A 409 is not one, because
// Designate answers it only to a duplicate. A quota rejection (413), a
// propagation failure, and a failed lookup are not either.
func IsRetryable(err error) bool {
	switch httpStatus(err) {
	case 429, 500, 502, 503, 504:
		return true
	default:
		return false
	}
}

// IsNotFound reports whether err is a 404. Status and cleanup use it to treat a
// resource that is already gone as success rather than an error, which is what
// makes cleanup idempotent.
func IsNotFound(err error) bool { return httpStatus(err) == 404 }

// isQuota reports whether err is a quota rejection, which Designate answers with
// 413 and the error type over_quota.
func isQuota(err error) bool { return errors.Is(err, ErrQuota) || httpStatus(err) == 413 }

// pollInitial and pollMax bound the wait between two polls: it starts at
// pollInitial and grows by half after each poll up to pollMax, as Octavia's
// waits do. They are variables so tests can shrink them.
var (
	pollInitial = 200 * time.Millisecond
	pollMax     = 2 * time.Second
)

// nextBackoff returns the wait after one of backoff: half as long again, capped
// at pollMax.
func nextBackoff(backoff time.Duration) time.Duration {
	return min(backoff+backoff/2, pollMax)
}

// sleep waits for d and reports whether it did before ctx ended.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

// waitActive polls r through get, which returns its status, until it is ACTIVE,
// recording the wait as one Readiness sample of its kind, measured from the call.
// The polls record no sample of their own, so they do not flood the per-call
// latency stats.
//
// An ERROR ends the wait at once with an ErrPropagation error and records the
// poll that found it as one failed <kind>/get sample. A 404 means r is gone and
// ends the wait with an error that wraps it. Any other poll error is polled
// through. The end of ctx returns an error that wraps ctx.Err(). Each of the
// three records a failed Readiness sample.
func (c *Client) waitActive(ctx context.Context, r resource.Resource, get func(context.Context) (string, error)) error {
	start := time.Now()
	err := c.poll(ctx, r, statusActive, get)
	c.recordReady(ctx, r.Kind, time.Since(start), err == nil)
	return err
}

// waitGone polls r through get until Designate answers 404 for it. An ERROR and
// the end of ctx end it as they end waitActive. A deletion has no
// time-to-ready, so it records none.
func (c *Client) waitGone(ctx context.Context, r resource.Resource, get func(context.Context) (string, error)) error {
	return c.poll(ctx, r, statusGone, get)
}

// statusGone is the target poll reaches with a 404 instead of a status.
const statusGone = "gone"

// poll is the shared loop of waitActive and waitGone. It polls r through get
// until it reaches target.
func (c *Client) poll(ctx context.Context, r resource.Resource, target string, get func(context.Context) (string, error)) error {
	last := "never" // what the last poll before the end of ctx saw
	for backoff := pollInitial; ; backoff = nextBackoff(backoff) {
		start := time.Now()
		status, err := get(ctx)
		took := time.Since(start)
		switch {
		case IsNotFound(err) && target == statusGone:
			return nil
		case IsNotFound(err):
			return fmt.Errorf("%s %s (%s) is gone while waiting for it to be %s: %w", r.Kind, r.Name, r.ID, target, err)
		case err == nil && status == target:
			return nil
		case err == nil && status == statusError:
			err := fmt.Errorf("%w: %s %s (%s) reached ERROR", ErrPropagation, r.Kind, r.Name, r.ID)
			c.record(ctx, r.Kind, "get", took, err)
			return err
		case err == nil:
			last = status
		case ctx.Err() == nil:
			last = err.Error()
		}
		if !sleep(ctx, backoff) {
			return fmt.Errorf("waiting for %s %s (%s) to be %s, last seen: %s: %w", r.Kind, r.Name, r.ID, target, last, ctx.Err())
		}
	}
}

// observe reads the status of a created resource of kind through get, timed
// under <kind>/get. It folds a 404 into ("", false, nil), so a resource deleted
// out of band reads as gone rather than as a failure.
func (c *Client) observe(ctx context.Context, kind resource.Kind, get func(context.Context) (string, error)) (status string, exists bool, err error) {
	err = c.timed(ctx, kind, "get", func(ctx context.Context) error {
		var getErr error
		status, getErr = get(ctx)
		return getErr
	})
	if IsNotFound(err) {
		return "", false, nil
	}
	return status, err == nil, err
}
