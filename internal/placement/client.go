// Package placement wraps the gophercloud v2 Placement calls used to apply a
// Placement plan against a real cloud. It is the ports-and-adapters seam to
// OpenStack. Two properties of Placement shape it.
//
// Its objects are rows global to the cloud, not resources of a project, and
// they carry no tags or metadata. But the client chooses provider and consumer
// UUIDs, so this package derives each from the run id and the plan's logical
// name (see identity.go), and an object counts as dizzy's own only when both
// its name and its UUID say so. Resource classes and traits have a name alone.
//
// Placement guards every write with a generation: a write that carries a stale
// one is refused with a 409 that only a re-read can resolve. The client reports
// it as ErrGenerationConflict and returns the new generation from each write
// that succeeds.
//
// Each call is timed through a metrics.Collector and, when enabled, mirrored
// into OTEL. Every write is synchronous, so there is no status polling and no
// time-to-ready stage.
package placement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/allocations"
	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/resourceclasses"
	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/resourceproviders"
	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/traits"

	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/telemetry"
)

// Placement kinds. They double as the metrics "type" label. Only providers,
// resource classes, traits and allocations are resources of a run record; an
// inventory belongs to its provider, and a candidate query creates nothing.
const (
	KindProvider       resource.Kind = "resource_provider"
	KindResourceClass  resource.Kind = "resource_class"
	KindTrait          resource.Kind = "trait"
	KindInventory      resource.Kind = "inventory"
	KindAllocation     resource.Kind = "allocation"
	KindCandidateQuery resource.Kind = "candidate_query"
)

// ConsumerType is the consumer type of every allocation dizzy claims. Cleanup
// deletes no consumer of another type.
const ConsumerType = "DIZZY"

// ErrKindGenerationConflict labels a call Placement refused because its
// generation was stale.
const ErrKindGenerationConflict = "generation_conflict"

// The error codes a 409 body can carry that this package tells apart. Every
// other 409 is a plain conflict.
const (
	codeConcurrentUpdate = "placement.concurrent_update"
	codeDuplicateName    = "placement.duplicate_name"
)

// ErrForbidden is the sentinel a write wraps when Placement rejects it with
// HTTP 403 (a policy denial). The executor matches it to fail the run fast
// instead of retrying, the backstop behind the privilege pre-check.
var ErrForbidden = errors.New("placement: forbidden")

// ErrGenerationConflict is the sentinel a write wraps when it carried a stale
// generation. Resending the same body fails again; the caller must read the
// generation first.
var ErrGenerationConflict = errors.New("placement: generation conflict")

// Provider is a resource provider with what a teardown and the next write need
// to know about it. ParentID is empty for a root.
type Provider struct {
	resource.Resource
	ParentID   string
	Generation int
}

// Options carries what only a writing command needs. ProjectID and UserID own
// the claims. Classes maps a logical class name to a standard class and is nil
// by default, which gives every class a custom name of its own.
type Options struct {
	ProjectID, UserID string
	Classes           map[string]string
}

// Client wraps an authenticated PlacementV1 service client, deriving the
// identity of everything it creates from a run id and recording timing into a
// Collector.
type Client struct {
	gc      *gophercloud.ServiceClient
	runID   string
	metrics *metrics.Collector
	opts    Options
	tel     *telemetry.Telemetry
}

// New returns a Client that creates and finds the objects of runID and records
// timing into m. A command that only reads or deletes passes zero Options.
func New(gc *gophercloud.ServiceClient, runID string, m *metrics.Collector, o Options) *Client {
	return &Client{gc: gc, runID: runID, metrics: m, opts: o}
}

// SetTelemetry attaches an OTEL export seam so each timed call is recorded live
// alongside the in-memory collector, which stays the source of truth for run
// records and reports. A nil t (the default after New) leaves export disabled:
// every telemetry call is a no-op.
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

// timedFold runs fn like timed, for a call whose error can show that the
// change it requested is already in place. When fn fails, it calls applied
// with fn's error; applied reports whether that error confirms the change,
// and may send a follow-up read to find out, which records no sample. A
// confirmed call records as a success and returns nil. Any other outcome
// records and returns fn's error as timed does. The recorded duration covers fn
// alone, not applied.
func (c *Client) timedFold(ctx context.Context, kind resource.Kind, op string, fn func(context.Context) error, applied func(context.Context, error) bool) error {
	start := time.Now()
	err := fn(ctx)
	d := time.Since(start)
	if err != nil && applied(ctx, err) {
		err = nil
	}
	c.record(ctx, kind, op, d, err)
	return err
}

// record adds one sample for a call of kind and op that took d and ended with
// err to the collector, and mirrors it into telemetry under op.
func (c *Client) record(ctx context.Context, kind resource.Kind, op string, d time.Duration, err error) {
	ek := errKind(err)
	c.metrics.Record(metrics.Sample{
		Type:     string(kind),
		Duration: d,
		Success:  err == nil,
		ErrKind:  ek,
	})
	c.tel.RecordOperation(ctx, string(kind), op, d, ek)
}

// Delete removes a created resource, recording the call. A provider takes its
// inventories and its trait and aggregate associations with it. A 404 is
// returned as an error the caller matches with IsNotFound.
func (c *Client) Delete(ctx context.Context, r resource.Resource) error {
	err := c.timed(ctx, r.Kind, "delete", func(ctx context.Context) error {
		switch r.Kind {
		case KindProvider:
			return resourceproviders.Delete(ctx, c.gc, r.ID).ExtractErr()
		case KindResourceClass:
			return resourceclasses.Delete(ctx, c.gc, r.ID).ExtractErr()
		case KindTrait:
			return traits.Delete(ctx, c.gc, r.ID).ExtractErr()
		case KindAllocation:
			return allocations.Delete(ctx, c.gc, r.ID).ExtractErr()
		default:
			return errors.New("unsupported kind")
		}
	})
	return wrapWrite(err, "deleting %s %s", r.Kind, r.ID)
}

// Observe re-queries the live state of a created resource, recording the call.
// It returns the resource's status, whether the resource still exists, and any
// error other than a 404. A provider's status is its generation; the other
// kinds have none and return "", which the status table shows as "present".
// Placement answers 200 with an empty body for a consumer without allocations,
// so that one reads as gone, as a 404 does. The status command drives this over
// a run's resources.
func (c *Client) Observe(ctx context.Context, r resource.Resource) (status string, exists bool, err error) {
	err = c.timed(ctx, r.Kind, "get", func(ctx context.Context) error {
		exists = true
		switch r.Kind {
		case KindProvider:
			rp, err := resourceproviders.Get(ctx, c.gc, r.ID).Extract()
			if err != nil {
				return err
			}
			status = fmt.Sprintf("generation %d", rp.Generation)
			return nil
		case KindResourceClass:
			return resourceclasses.Get(ctx, c.gc, r.ID).Err
		case KindTrait:
			return traits.Get(ctx, c.gc, r.ID).ExtractErr()
		case KindAllocation:
			a, err := allocations.Get(ctx, c.gc, r.ID).Extract()
			if err != nil {
				return err
			}
			exists = len(a.Allocations) > 0
			return nil
		default:
			return errors.New("unsupported kind")
		}
	})
	switch {
	case IsNotFound(err):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("reading %s %s: %w", r.Kind, r.ID, err)
	}
	return status, exists, nil
}

// wrapWrite adds operation context to the error of a write, or returns nil for
// none. It threads ErrForbidden or ErrGenerationConflict into the chain when
// the error is one, and keeps the gophercloud error underneath.
func wrapWrite(err error, format string, args ...any) error {
	if err == nil {
		return nil
	}
	what := fmt.Sprintf(format, args...)
	switch {
	case gophercloud.ResponseCodeIs(err, 403):
		return fmt.Errorf("%s: %w: %w", what, ErrForbidden, err)
	case hasConflictCode(err, codeConcurrentUpdate):
		return fmt.Errorf("%s: %w: %w", what, ErrGenerationConflict, err)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// hasConflictCode reports whether err is a 409 whose body lists an error with
// the given code. A body that is empty or no JSON lists none.
func hasConflictCode(err error, code string) bool {
	var resp gophercloud.ErrUnexpectedResponseCode
	if !errors.As(err, &resp) || resp.Actual != 409 {
		return false
	}
	var body struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	if json.Unmarshal(resp.Body, &body) != nil {
		return false
	}
	for _, e := range body.Errors {
		if e.Code == code {
			return true
		}
	}
	return false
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

// errKind classifies an error into a stable, low-cardinality label for the
// metrics error breakdown. It returns the empty string for a nil error. A 409
// that names a concurrent update is a generation conflict, an expected result
// under load; every other 409 stays http_409.
func errKind(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case IsGenerationConflict(err):
		return ErrKindGenerationConflict
	}
	if s := httpStatus(err); s != 0 {
		// The status is the peer's: an endpoint behind a proxy, LB, or WAF can
		// report any 3-digit code, so bound the label to the codes Placement itself
		// returns and collapse the rest to http_other, keeping error.kind a bounded
		// enum like every other label.
		if slices.Contains([]int{400, 401, 403, 404, 409, 429, 500, 502, 503, 504}, s) {
			return fmt.Sprintf("http_%d", s)
		}
		return "http_other"
	}
	return "other"
}

// ClassifyOperationError labels an operation error for a per-bucket error
// breakdown: "" for nil, then canceled, timeout, generation_conflict, forbidden
// (a 403 policy denial), not-found (a 404), transient (a 5xx or 429) and other,
// checked in that order. Unlike errKind it collapses the HTTP status into these
// few labels.
func ClassifyOperationError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case IsGenerationConflict(err):
		return ErrKindGenerationConflict
	case IsForbidden(err):
		return "forbidden"
	case IsNotFound(err):
		return "not-found"
	case IsRetryable(err):
		return "transient"
	default:
		return "other"
	}
}

// IsRetryable reports whether err is a transient Placement failure worth
// resending as it is: a 5xx or a 429 rate-limit. A 409 is not: a generation
// conflict needs a re-read first, and every other conflict is terminal.
func IsRetryable(err error) bool {
	return slices.Contains([]int{429, 500, 502, 503, 504}, httpStatus(err))
}

// IsGenerationConflict reports whether err is (or wraps) a refusal of a stale
// generation.
func IsGenerationConflict(err error) bool {
	return errors.Is(err, ErrGenerationConflict) || hasConflictCode(err, codeConcurrentUpdate)
}

// IsForbidden reports whether err is (or wraps) a Placement 403 policy denial.
func IsForbidden(err error) bool {
	return errors.Is(err, ErrForbidden) || httpStatus(err) == 403
}

// IsNotFound reports whether err is a Placement 404. Status and cleanup use it
// to treat a resource that is already gone as success rather than an error,
// which is what makes cleanup idempotent.
func IsNotFound(err error) bool { return httpStatus(err) == 404 }
