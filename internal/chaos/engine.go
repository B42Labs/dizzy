// Package chaos runs a random churn/soak load against an OpenStack service.
// Instead of building a topology once and stopping, it keeps creating and
// deleting resources at random, seeded intervals and parallelism for a
// configured duration, or until its context is cancelled in an unbounded run,
// using a scenario plan as the spatial envelope: the live population never
// exceeds the plan's resource set, and only planned resources whose parents
// exist are ever created. It also draws an optional mutate action
// — an in-place change of a live instance (e.g. a volume extend) that is neither
// a create nor a delete, bounded to at most once per instance lifetime unless
// the node is pinned — and an optional query, a read that belongs to no node
// and leaves the population alone. A pinned node is created before any other decision and
// never deleted, so it lives until the caller's teardown. Nodes that share a
// Roll value form a rolling set, which the engine keeps whole and replaces one
// root at a time: once every node of the set is present, a delete of a root
// takes the root and its subtree down in one step, and the following steps
// create them again before any other decision. The cloud calls of one set run
// one after another, while two sets replace concurrently. The schedule of
// decisions is deterministic for a given seed and config, while the
// concurrent cloud-call completion order is not. The engine is service-neutral:
// per-service builders under subpackages (neutrongraph, cindergraph) turn a plan
// into the create/delete/mutate closures it schedules, each capturing its own
// cloud client, so nothing in the engine names a specific service. While it
// runs, the scheduler can hand a snapshot of the result to a checkpoint
// callback at a fixed interval, so a caller can persist the run's progress.
package chaos

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/resource"
)

// bucketCount is the number of equal-width time buckets a bounded run's
// duration is divided into for the time-series latency/error report.
const bucketCount = 10

// minBucketWidth is the narrowest time bucket a run may ask for. It keeps the
// series of an unbounded run, which gains one bucket per width, at no more
// than 1,440 buckets per day.
const minBucketWidth = time.Minute

// maxParallelCeiling and maxIntervalCeiling bound the churn knobs from above so
// that valid-but-absurd operator input cannot push the scheduler into runaway
// goroutine growth (a million-wide fan-out) or overflow drawDelay's interval
// span. They sit well above any sane churn setting (the defaults are a fan-out
// of a few and intervals of seconds).
const (
	maxParallelCeiling = 1024
	maxIntervalCeiling = time.Hour
)

// Config holds the resolved churn knobs. MinInterval/MaxInterval bound the
// random delay between ticks; MaxParallel caps the per-tick fan-out and, with
// the global Concurrency, the in-flight operation count. ChurnRatio is the
// neutral create bias at equilibrium and TargetFill the population level the
// controller pulls toward. ResizeRatio is the per-step probability of drawing a
// mutation (a live node's in-place change, e.g. a volume extend) instead of a
// create/delete, and is only consulted when the graph has mutable nodes.
// QueryRatio is the per-step probability of drawing one of Queries instead of
// any of these, and is only consulted when Queries is not empty; the mutation is
// then drawn on the remaining steps. Classify optionally labels an operation error for the per-bucket error
// breakdown; a service builder sets it to its own classifier so the labels
// match the metrics report, and when nil a minimal default labels only
// canceled/timeout/other. Per-operation retry and timeout are the builder's
// concern, captured inside the node closures.
//
// Unbounded selects a run without an end: it keeps going until its context is
// cancelled, Duration must be 0, and its time series is sliced into buckets of
// BucketWidth instead of into bucketCount equal parts of Duration. A bounded
// run ignores BucketWidth.
//
// OnCheckpoint, when non-nil, receives a snapshot of the result whenever at
// least CheckpointInterval has passed on the run's clock since the start or
// the previous checkpoint. The scheduler calls it on its own goroutine after a
// tick's fan-out, so a checkpoint is late by up to one tick delay plus the
// time the scheduler waited for the pending pool, and the next tick waits for
// the callback to return. A run whose context is cancelled while operations
// are in flight hands it one more snapshot before it waits for them.
type Config struct {
	Duration    time.Duration
	MinInterval time.Duration
	MaxInterval time.Duration
	MaxParallel int
	ChurnRatio  float64
	TargetFill  float64
	ResizeRatio float64
	Queries     []Query
	QueryRatio  float64
	Concurrency int
	Classify    func(error) string
	Unbounded   bool
	BucketWidth time.Duration

	CheckpointInterval time.Duration
	OnCheckpoint       func(*Result)
}

// Validate checks the merged config (defaults, YAML block, and flag overrides
// combined) for consistency. Unlike the scenario block, it requires a positive
// duration for a bounded run, since by now a flag has had its chance to supply
// one; an unbounded run instead requires a duration of 0 and a bucket width.
func (c Config) Validate() error {
	if c.Unbounded && c.Duration != 0 {
		return fmt.Errorf("chaos duration must be 0 for an unbounded run, got %s", c.Duration)
	}
	if !c.Unbounded && c.Duration <= 0 {
		return fmt.Errorf("chaos duration must be set and positive, got %s", c.Duration)
	}
	if c.Unbounded && c.BucketWidth == 0 {
		return errors.New("chaos bucket-width must be set for an unbounded run")
	}
	if c.BucketWidth != 0 && c.BucketWidth < minBucketWidth {
		return fmt.Errorf("chaos bucket-width must be at least %s, got %s", minBucketWidth, c.BucketWidth)
	}
	if c.OnCheckpoint != nil && c.CheckpointInterval <= 0 {
		return fmt.Errorf("chaos checkpoint interval must be positive, got %s", c.CheckpointInterval)
	}
	if c.MinInterval <= 0 {
		return fmt.Errorf("chaos min-interval must be positive, got %s", c.MinInterval)
	}
	if c.MinInterval > c.MaxInterval {
		return fmt.Errorf("chaos min-interval (%s) must not exceed max-interval (%s)", c.MinInterval, c.MaxInterval)
	}
	if c.MaxInterval > maxIntervalCeiling {
		return fmt.Errorf("chaos max-interval must not exceed %s, got %s", maxIntervalCeiling, c.MaxInterval)
	}
	if c.MaxParallel < 1 || c.MaxParallel > maxParallelCeiling {
		return fmt.Errorf("chaos max-parallel must be between 1 and %d, got %d", maxParallelCeiling, c.MaxParallel)
	}
	if c.Concurrency < 1 {
		return fmt.Errorf("concurrency must be at least 1, got %d", c.Concurrency)
	}
	if math.IsNaN(c.ChurnRatio) || c.ChurnRatio < 0 || c.ChurnRatio > 1 {
		return fmt.Errorf("chaos churn-ratio must be between 0 and 1, got %v", c.ChurnRatio)
	}
	if math.IsNaN(c.TargetFill) || c.TargetFill < 0 || c.TargetFill > 1 {
		return fmt.Errorf("chaos target-fill must be between 0 and 1, got %v", c.TargetFill)
	}
	if math.IsNaN(c.ResizeRatio) || c.ResizeRatio < 0 || c.ResizeRatio > 1 {
		return fmt.Errorf("chaos resize-ratio must be between 0 and 1, got %v", c.ResizeRatio)
	}
	if math.IsNaN(c.QueryRatio) || c.QueryRatio < 0 || c.QueryRatio > 1 {
		return fmt.Errorf("chaos query-ratio must be between 0 and 1, got %v", c.QueryRatio)
	}
	return nil
}

// Result is the outcome of a churn run: the deterministic decision log, the
// resources still live at the end (for the run record and cleanup), churn
// counters, the population series summary, and per-time-bucket latency/error
// statistics. Mutates counts the queries along with the mutations. An unbounded run keeps no decision log, so its Decisions is nil,
// and its BucketWidth is the width of its buckets; a bounded run's BucketWidth
// is 0.
type Result struct {
	Decisions   []Decision
	Created     []resource.Resource
	Creates     int
	Deletes     int
	Mutates     int
	Cycles      int
	PopMin      int
	PopMax      int
	PopMean     float64
	TargetFill  float64
	Buckets     []Bucket
	BucketWidth time.Duration
}

// Decision is one scheduled action in the run's deterministic schedule. Action
// is "create", "delete", "mutate", "query", or "noop"; Kind and Key name the
// query for a query and are empty for a noop.
type Decision struct {
	Offset time.Duration
	Action string
	Kind   resource.Kind
	Key    string
}

// Bucket summarizes the operations whose decision offset fell in one time slice
// of the run, so latency/error degradation over time is visible. The last
// bucket of an unbounded run may be partial; its throughput still divides by
// the full width.
type Bucket struct {
	Start  time.Duration
	Stats  metrics.Stats
	Errors []metrics.ErrorCount
}

// Node is one planned resource in the churn graph: a unit the engine can create
// and later delete. Key uniquely identifies it; Parents lists the keys of the
// nodes whose creation it depends on (and which must outlive it). Create and
// Delete are closures a per-service builder supplies, each capturing its own
// cloud client; they resolve parent cloud ids from ids (keyed by parent key,
// which equals the parent's plan logical name). A create returns the cloud
// identity of the resource; a delete removes it. Mutate, when non-nil, is an
// in-place change of a live instance (e.g. a volume extend to its planned
// target) that is neither a create nor a delete; the engine draws it at most
// once per instance lifetime unless the node is Pinned, in which case it may
// draw it any number of times. Each mutation still waits for the node's
// previous operation, so the mutations of one node run one after another in
// decision order. A nil Mutate marks a node the engine never mutates.
//
// Pinned marks a node the engine never deletes: once created it stays until the
// caller's teardown. The engine creates the pinned nodes whose parents are
// present before it draws any other decision. A node is present from the
// moment its create is decided, so a pinned node whose create failed stays
// present: it is never created again, and its mutations are skipped without an
// outcome.
//
// Roll, when non-empty, makes the node a member of the rolling set of nodes
// that carry the same value. A root of a set is a rolling node none of whose
// parents carries the same Roll value, and a set is whole when every node of it
// is present. The engine creates an absent rolling node whose parents are
// present before any other decision, as it does for a pinned node. It deletes a
// rolling node only as part of a roll: once the set is whole, a root may be
// drawn for a delete, whatever its dependents, and the engine then deletes the
// root's present descendants, children before parents, and the root last, in
// one step. Every delete of a roll waits for every earlier operation of the
// set, so the replacements of one set reach the cloud strictly one after
// another. A rolling node whose create failed stays present, so a later roll
// deletes whatever the failed create left and creates the node again. The
// builder guarantees that every descendant of a rolling node carries the same
// Roll value and that none of them is pinned; a node is either pinned or
// rolling, never both.
//
// Gate, when non-nil, serializes every operation of the nodes that share it: a
// capacity-1 channel the engine acquires before granting a concurrency slot, so
// at most one op per gate is ever in flight. A builder points a family of nodes
// at one gate when the backend rejects concurrent operations on them (e.g. a
// Cinder volume and its snapshots). Because the gate is taken before the slot, an
// op parked behind a busy family never occupies a slot the rest of the pool could
// use. A nil Gate (the common case) imposes no cross-node serialization.
type Node struct {
	Key     string
	Kind    resource.Kind
	Parents []string
	Gate    chan struct{}
	Pinned  bool
	Roll    string
	Create  func(ctx context.Context, ids map[string]string) (resource.Resource, error)
	Delete  func(ctx context.Context, ids map[string]string, res resource.Resource) error
	Mutate  func(ctx context.Context, ids map[string]string, res resource.Resource) error
}

// Query is a read that belongs to no node and changes no population. Key and
// Kind name it in the decision log. Run is a closure a per-service builder
// supplies, capturing its own cloud client; the engine may draw one query any
// number of times and run several at once.
type Query struct {
	Key  string
	Kind resource.Kind
	Run  func(ctx context.Context) error
}

// Run executes a churn/soak run over nodes, bounded temporally by cfg and
// drawing every decision from seed. nodes come from a per-service builder, each
// carrying create/delete closures that capture their cloud client. It returns
// when cfg.Duration elapses on clk or ctx is cancelled, after letting in-flight
// operations drain; an unbounded run returns only on cancellation, which is its
// normal end, so it lets the cloud calls already in flight finish rather than
// cutting them off. A non-nil error means the config was rejected before any
// work started; operation-level failures are tolerated and reported in the
// result.
func Run(ctx context.Context, nodes []Node, seed int64, cfg Config, clk Clock) (*Result, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return newEngine(nodes, seed, cfg, clk).run(ctx), nil
}

// op is one in-flight create or delete of a node instance. done is closed when
// the operation finishes (success, failure, or cancellation); the close
// publishes res to any goroutine that reads it after waiting on done. failed is
// set on a create op when the create closure returned an error, so a doomed
// child (whose parent create failed) is skipped even when the failed create
// still published a partial resource. deleteFailed is set on a delete op until
// the cloud delete confirms the resource was removed, so a delete that failed
// or was cancelled before it ran leaves a resource that may still exist;
// liveResources reads it once the op is finished to keep the run record
// authoritative. ids holds the parent cloud ids a delete op passed to the
// node's Delete, so a retry of a failed delete passes the same ones.
type op struct {
	done         chan struct{}
	res          resource.Resource
	failed       bool
	deleteFailed bool
	ids          map[string]string
}

// nodeState is the scheduler's per-node bookkeeping, mutated only by the single
// scheduler goroutine. present is the logical inventory; create points at the
// current instance's create op (the resource source for the node and its
// children); last is the most recent op (create, delete, or mutate) and
// serializes a node's own operations so its instance history stays linear.
// mutated records that the current instance has already been mutated, so the
// engine draws at most one mutation per lifetime of an unpinned node; it
// is re-armed when the node is created again. retired holds the node's deleted
// instances whose delete has not confirmed their removal.
type nodeState struct {
	present bool
	mutated bool
	create  *op
	last    *op
	retired []retired
}

// retired is a deleted instance of a node: its create and the delete that
// removes it. The instance may still be in the cloud until that delete
// confirms its removal, even once the node has been created again.
type retired struct{ create, del *op }

// retire records the instance of create as deleted by del and drops the
// earlier instances whose delete has confirmed their removal.
func (st *nodeState) retire(create, del *op) {
	kept := st.retired[:0]
	for _, r := range st.retired {
		if !finished(r.del) || r.del.deleteFailed {
			kept = append(kept, r)
		}
	}
	st.retired = append(kept, retired{create: create, del: del})
}

// deleteRetry is a second delete of a retired instance, run by the node's next
// create: prev is the delete it follows, and op takes prev's place in the
// node's retired list, so the run record follows the retry's outcome.
type deleteRetry struct {
	create, prev, op *op
	settled          bool
}

// retryDeletes puts a retry op in place of the delete of every retired
// instance whose removal is not confirmed yet, and returns the retries for
// the create the scheduler is dispatching. A delete still in flight gets one
// too: the create waits for it, and the retry runs only when it failed.
func (st *nodeState) retryDeletes() []deleteRetry {
	var retries []deleteRetry
	for i := range st.retired {
		r := &st.retired[i]
		if finished(r.del) && !r.del.deleteFailed {
			continue
		}
		retry := &op{done: make(chan struct{}), deleteFailed: true}
		retries = append(retries, deleteRetry{create: r.create, prev: r.del, op: retry})
		r.del = retry
	}
	return retries
}

// runRetries deletes again, before the create, each retired instance whose
// delete failed, with the parent ids that delete used, and records each
// attempt as a delete outcome. The create's deps hold the node's last
// operation, so every prev has finished by now. A retry that fails leaves the
// instance to the node's next create, and to the teardown.
func (e *engine) runRetries(ctx context.Context, nd Node, offset time.Duration, retries []deleteRetry) {
	for i := range retries {
		rt := &retries[i]
		res := rt.create.res
		if rt.prev.deleteFailed && res.ID != "" {
			t0 := time.Now()
			err := nd.Delete(e.opContext(ctx), rt.prev.ids, res)
			e.res.add(outcome{offset: offset, latency: time.Since(t0), success: err == nil, errKind: e.classify(err)})
			if err == nil {
				e.res.cycle()
			}
			rt.op.deleteFailed = err != nil
		} else {
			rt.op.deleteFailed = rt.prev.deleteFailed
		}
		rt.op.ids = rt.prev.ids
		rt.settled = true
		close(rt.op.done)
	}
}

// settleRetries finishes every retry the create did not run, because it was
// cancelled before it was admitted, with the outcome of the delete it follows.
// It waits for that delete, which never waits for the create.
func settleRetries(retries []deleteRetry) {
	for i := range retries {
		rt := &retries[i]
		if rt.settled {
			continue
		}
		<-rt.prev.done
		rt.op.deleteFailed = rt.prev.deleteFailed
		rt.op.ids = rt.prev.ids
		close(rt.op.done)
	}
}

// outcome records one completed operation for the time-bucketed report.
type outcome struct {
	offset  time.Duration
	latency time.Duration
	success bool
	errKind string
}

// slot gathers the outcomes of the operations whose decision offset falls in
// one time bucket. Until it is sealed it holds their raw latencies, success
// count and error tally, plus the number of those operations still in flight;
// once sealed it holds only the finished Bucket.
type slot struct {
	latencies []time.Duration
	succeeded int
	errs      map[string]int
	inFlight  int
	sealed    bool
	bucket    Bucket
}

// results accumulates operation outcomes, one slot per time bucket, and the
// completed-cycle count from the concurrent operation tasks. A bounded run has
// bucketCount slots of Duration/bucketCount from the start, and an offset past
// the last slot lands in it. An unbounded run has slots of BucketWidth, which
// advance appends as the scheduler's offset reaches them, so a bucket without
// operations is still present. advance seals a slot once the scheduler's
// offset has moved past it and none of its operations is in flight: offsets
// only grow, so a sealed slot receives nothing more and its raw data is
// released.
type results struct {
	mu     sync.Mutex // guards slots, open and cycles
	width  time.Duration
	fixed  bool // the slot count is fixed and the last slot takes later offsets
	slots  []slot
	open   int // the lowest index of a slot not yet sealed
	cycles int
}

// newResults builds the bucket slots for cfg.
func newResults(cfg Config) *results {
	if cfg.Unbounded {
		return &results{width: cfg.BucketWidth}
	}
	width := cfg.Duration / bucketCount
	if width <= 0 {
		width = 1 // a sub-bucketCount duration: collapse to unit-width buckets
	}
	return &results{width: width, fixed: true, slots: make([]slot, bucketCount)}
}

// index maps a decision offset onto its slot. The caller holds mu.
func (r *results) index(offset time.Duration) int {
	i := int(offset / r.width)
	if i < 0 {
		i = 0
	}
	if r.fixed && i >= len(r.slots) {
		i = len(r.slots) - 1
	}
	return i
}

// advance moves the series to the scheduler's current offset. The scheduler
// calls it once per tick, before the tick's operations start. It appends the
// slots up to the current one and seals every slot below the current one
// whose operations have all finished: sealing computes the slot's Bucket and
// releases its raw latencies and error tally.
func (r *results) advance(offset time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := r.index(offset)
	for len(r.slots) <= cur {
		r.slots = append(r.slots, slot{})
	}
	for i := r.open; i < cur; i++ {
		if s := &r.slots[i]; !s.sealed && s.inFlight == 0 {
			s.bucket = r.bucket(i)
			s.sealed = true
			s.latencies, s.errs = nil, nil
		}
	}
	for r.open < cur && r.slots[r.open].sealed {
		r.open++
	}
}

// begin counts an operation decided at offset as in flight, so its slot stays
// open until the operation ends. The scheduler calls it after advance has run
// for that offset.
func (r *results) begin(offset time.Duration) {
	r.mu.Lock()
	r.slots[r.index(offset)].inFlight++
	r.mu.Unlock()
}

// end counts an operation decided at offset as finished, after any outcome it
// has was added.
func (r *results) end(offset time.Duration) {
	r.mu.Lock()
	r.slots[r.index(offset)].inFlight--
	r.mu.Unlock()
}

// inFlight reports whether any operation is still in flight. A sealed slot has
// none, so only the slots from open on are checked.
func (r *results) inFlight() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := r.open; i < len(r.slots); i++ {
		if r.slots[i].inFlight > 0 {
			return true
		}
	}
	return false
}

// add stores one completed operation's outcome in the slot of its decision
// offset.
func (r *results) add(o outcome) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &r.slots[r.index(o.offset)]
	s.latencies = append(s.latencies, o.latency)
	if o.success {
		s.succeeded++
		return
	}
	if s.errs == nil {
		s.errs = make(map[string]int)
	}
	s.errs[o.errKind]++
}

func (r *results) cycle() {
	r.mu.Lock()
	r.cycles++
	r.mu.Unlock()
}

// buckets returns one Bucket per slot: a sealed slot's stored Bucket, or one
// computed on the spot, without sealing, for a slot still open.
func (r *results) buckets() []Bucket {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.slots) == 0 {
		return nil
	}
	out := make([]Bucket, len(r.slots))
	for i := range r.slots {
		out[i] = r.bucket(i)
	}
	return out
}

// bucket summarizes slot i, exposing latency and error degradation over time
// rather than only an aggregate. The caller holds mu.
func (r *results) bucket(i int) Bucket {
	s := &r.slots[i]
	if s.sealed {
		return s.bucket
	}
	attempted := len(s.latencies)
	return Bucket{
		Start: time.Duration(i) * r.width,
		Stats: metrics.Stats{
			Attempted:  attempted,
			Succeeded:  s.succeeded,
			Failed:     attempted - s.succeeded,
			Throughput: float64(s.succeeded) / r.width.Seconds(),
			Latency:    metrics.ComputeLatency(s.latencies),
		},
		Errors: sortedErrorCounts(s.errs),
	}
}

// engine drives one churn run. The fields above the divider are immutable after
// construction; states/present/decisions/counters/population are owned by the
// single scheduler goroutine; res/sem/wg are the synchronization shared with
// the operation tasks. decisions is only appended to in a bounded run.
type engine struct {
	nodes    []Node
	parents  [][]int
	children [][]int
	cfg      Config
	clk      Clock
	rng      *rand.Rand
	mutable  bool
	eager    bool
	sets     map[string][]int
	rollRoot []bool

	sem     chan struct{}
	pending chan struct{}
	wg      sync.WaitGroup
	res     *results

	states     []nodeState
	present    int
	decisions  []Decision
	creates    int
	deletes    int
	mutates    int
	popMin     int
	popMax     int
	popSum     int
	popSamples int
}

// newEngine builds the engine's static graph indices, the concurrency limiter
// (sem), and the scheduler backpressure pool (pending), both sized to limit.
func newEngine(nodes []Node, seed int64, cfg Config, clk Clock) *engine {
	index := make(map[string]int, len(nodes))
	for i, nd := range nodes {
		index[nd.Key] = i
	}
	parents := make([][]int, len(nodes))
	children := make([][]int, len(nodes))
	for i, nd := range nodes {
		for _, pk := range nd.Parents {
			pi, ok := index[pk]
			if !ok {
				continue // Build validated the plan, so every parent resolves.
			}
			parents[i] = append(parents[i], pi)
			children[pi] = append(children[pi], i)
		}
	}

	limit := cfg.MaxParallel
	if cfg.Concurrency < limit {
		limit = cfg.Concurrency
	}
	if limit < 1 {
		limit = 1
	}

	// A graph is mutable when any node carries a Mutate closure. A non-mutable
	// graph (every Neutron graph) never consults ResizeRatio, so its RNG stream —
	// and thus its decision schedule — is untouched by the mutate action.
	mutable := false
	for _, nd := range nodes {
		if nd.Mutate != nil {
			mutable = true
			break
		}
	}
	// A graph is eager when any node is pinned or rolling. Only an eager graph
	// looks on each step for an eager create: the create of an absent pinned or
	// rolling node whose parents are present, made before any other decision.
	// The rolling sets index their node indices by Roll value, in index order,
	// and mark the roots: the rolling nodes none of whose parents is in the same
	// set.
	eager := false
	sets := make(map[string][]int)
	rollRoot := make([]bool, len(nodes))
	for i, nd := range nodes {
		if nd.Pinned || nd.Roll != "" {
			eager = true
		}
		if nd.Roll == "" {
			continue
		}
		sets[nd.Roll] = append(sets[nd.Roll], i)
		rollRoot[i] = true
		for _, pi := range parents[i] {
			if nodes[pi].Roll == nd.Roll {
				rollRoot[i] = false
				break
			}
		}
	}

	return &engine{
		nodes:    nodes,
		parents:  parents,
		children: children,
		cfg:      cfg,
		clk:      clk,
		rng:      rand.New(rand.NewSource(seed)),
		mutable:  mutable,
		eager:    eager,
		sets:     sets,
		rollRoot: rollRoot,
		sem:      make(chan struct{}, limit),
		pending:  make(chan struct{}, limit),
		res:      newResults(cfg),
		states:   make([]nodeState, len(nodes)),
	}
}

// run is the single-threaded scheduler loop: until the duration elapses (or the
// context is cancelled, the only end of an unbounded run), it sleeps a random
// delay then dispatches a random fan-out of decisions, each transitioning the
// logical inventory and launching a bounded, retrying cloud operation. After
// the loop it lets in-flight work drain and assembles the result.
//
// With a checkpoint callback set, it hands the callback a snapshot after a
// tick's fan-out once CheckpointInterval has passed on the clock since the
// start or the previous checkpoint, and once more when the context is
// cancelled while operations are in flight, before the drain.
func (e *engine) run(ctx context.Context) *Result {
	start := e.clk.Now()
	lastCheckpoint := start
	for e.cfg.Unbounded || e.clk.Now().Sub(start) < e.cfg.Duration {
		if ctx.Err() != nil {
			break
		}
		if err := e.clk.Sleep(ctx, e.drawDelay()); err != nil {
			break // context cancelled
		}
		offset := e.clk.Now().Sub(start)
		e.res.advance(offset)
		fanout := 1 + e.rng.Intn(e.cfg.MaxParallel)
		for i := 0; i < fanout; i++ {
			e.step(ctx, offset)
		}
		if e.cfg.OnCheckpoint != nil {
			if now := e.clk.Now(); now.Sub(lastCheckpoint) >= e.cfg.CheckpointInterval {
				lastCheckpoint = now
				e.cfg.OnCheckpoint(e.assemble(nil))
			}
		}
	}
	if e.res.inFlight() {
		// A stopped unbounded run lets its calls in flight finish, and with its
		// retries and wait phases one call can take several op timeouts. Persist
		// where the run stands first, so a second signal or a supervisor's kill
		// during the drain still leaves a recent record.
		if ctx.Err() != nil && e.cfg.OnCheckpoint != nil {
			e.cfg.OnCheckpoint(e.assemble(nil))
		}
		slog.Info("churn stopped; draining in-flight operations")
	}
	e.wg.Wait()
	return e.assemble(e.decisions)
}

// drawDelay draws the inter-tick delay uniformly from [MinInterval, MaxInterval].
func (e *engine) drawDelay() time.Duration {
	span := int64(e.cfg.MaxInterval - e.cfg.MinInterval)
	return e.cfg.MinInterval + time.Duration(e.rng.Int63n(span+1))
}

// step makes and dispatches one churn decision. When the graph has pinned or
// rolling nodes it first creates one of the absent pinned or rolling nodes
// whose parents are present, if any. When the config has queries it then draws,
// with probability QueryRatio, one of them. When the graph is mutable it then
// draws, with probability ResizeRatio, a mutation of a live node that is not yet
// mutated or is pinned; otherwise it picks a create or a delete from the
// currently valid candidates, biased by the controller. A delete of a rolling
// root rolls its set. It transitions the logical inventory, records the
// decision, and launches the operation. With no valid action it records a
// no-op.
//
// The eager create draws only from a non-empty candidate list, the query draw is
// gated on Queries and QueryRatio, and the mutate draw on mutable and
// ResizeRatio, so a graph without pinned, rolling or mutable nodes and without
// queries never touches the RNG here, keeping the create/delete decision
// schedule for such a graph byte-for-byte what it was before any of them
// existed.
func (e *engine) step(ctx context.Context, offset time.Duration) {
	if cands := e.eagerCreateCandidates(); len(cands) > 0 {
		idx := cands[e.rng.Intn(len(cands))]
		nd := e.nodes[idx]
		e.record(Decision{Offset: offset, Action: "create", Kind: nd.Kind, Key: nd.Key})
		slog.Info("churn create", "kind", nd.Kind, "key", nd.Key, "offset", offset.Round(time.Millisecond))
		e.dispatchCreate(ctx, idx, offset)
		e.samplePopulation()
		return
	}

	if len(e.cfg.Queries) > 0 && e.cfg.QueryRatio > 0 && e.rng.Float64() < e.cfg.QueryRatio {
		q := e.cfg.Queries[e.rng.Intn(len(e.cfg.Queries))]
		e.record(Decision{Offset: offset, Action: "query", Kind: q.Kind, Key: q.Key})
		slog.Info("churn query", "kind", q.Kind, "key", q.Key, "offset", offset.Round(time.Millisecond))
		e.dispatchQuery(ctx, q, offset)
		e.samplePopulation()
		return
	}

	if e.mutable && e.cfg.ResizeRatio > 0 && e.rng.Float64() < e.cfg.ResizeRatio {
		if cands := e.mutateCandidates(); len(cands) > 0 {
			idx := cands[e.rng.Intn(len(cands))]
			nd := e.nodes[idx]
			e.record(Decision{Offset: offset, Action: "mutate", Kind: nd.Kind, Key: nd.Key})
			slog.Info("churn mutate", "kind", nd.Kind, "key", nd.Key, "offset", offset.Round(time.Millisecond))
			e.dispatchMutate(ctx, idx, offset)
			e.samplePopulation()
			return
		}
		// No live candidate this tick: fall through to create/delete.
	}

	creates := e.createCandidates()
	deletes := e.deleteCandidates()

	var action string
	var idx int
	switch {
	case len(creates) == 0 && len(deletes) == 0:
		e.record(Decision{Offset: offset, Action: "noop"})
		e.samplePopulation()
		return
	case len(deletes) == 0:
		action, idx = "create", creates[e.rng.Intn(len(creates))]
	case len(creates) == 0:
		action, idx = "delete", deletes[e.rng.Intn(len(deletes))]
	case e.rng.Float64() < e.pCreate():
		action, idx = "create", creates[e.rng.Intn(len(creates))]
	default:
		action, idx = "delete", deletes[e.rng.Intn(len(deletes))]
	}

	nd := e.nodes[idx]
	if action == "delete" && nd.Roll != "" {
		e.roll(ctx, idx, offset)
		e.samplePopulation()
		return
	}
	e.record(Decision{Offset: offset, Action: action, Kind: nd.Kind, Key: nd.Key})
	// Announce each scheduled action so a churn run shows what it is doing
	// instead of going silent until its final report. Logged at info (per
	// action); silence it with --log-level warn. No-ops are not logged.
	slog.Info("churn "+action, "kind", nd.Kind, "key", nd.Key, "offset", offset.Round(time.Millisecond))
	if action == "create" {
		e.dispatchCreate(ctx, idx, offset)
	} else {
		e.dispatchDelete(ctx, idx, offset, nil)
	}
	e.samplePopulation()
}

// roll replaces the rolling root idx: it deletes the root's present
// descendants depth-first in post-order, following children in index order
// and each node once, and the root last, recording a delete decision at offset
// for each. Every delete also waits for the last operation every node of the
// set had before the roll, so the cloud sees the replacements of one set
// strictly one after another. The following steps create the nodes again
// through the eager create. roll draws nothing from the generator, so the
// schedule depends only on the draw of the root.
func (e *engine) roll(ctx context.Context, idx int, offset time.Duration) {
	var extra []*op
	for _, i := range e.sets[e.nodes[idx].Roll] {
		if last := e.states[i].last; last != nil {
			extra = append(extra, last)
		}
	}
	// A visited node is absent once its delete is dispatched, so a node two
	// paths reach is deleted once.
	var visit func(i int)
	visit = func(i int) {
		for _, ci := range e.children[i] {
			if e.states[ci].present {
				visit(ci)
			}
		}
		nd := e.nodes[i]
		e.record(Decision{Offset: offset, Action: "delete", Kind: nd.Kind, Key: nd.Key})
		slog.Info("churn delete", "kind", nd.Kind, "key", nd.Key, "offset", offset.Round(time.Millisecond))
		e.dispatchDelete(ctx, i, offset, extra)
	}
	visit(idx)
}

// record counts decision d and, in a bounded run, appends it to the decision
// log. An unbounded run keeps no log, so its memory does not grow with every
// decision.
func (e *engine) record(d Decision) {
	switch d.Action {
	case "create":
		e.creates++
	case "delete":
		e.deletes++
	case "mutate", "query":
		e.mutates++
	}
	if !e.cfg.Unbounded {
		e.decisions = append(e.decisions, d)
	}
}

// pCreate is the controller's create probability: the churn ratio plus the gap
// between the target fill and the current fill, clamped to [0,1]. At equilibrium
// (current fill == target fill) it is exactly the churn ratio; below target it
// rises toward 1, above target it falls toward 0.
func (e *engine) pCreate() float64 {
	fill := float64(e.present) / float64(len(e.nodes))
	p := e.cfg.ChurnRatio + (e.cfg.TargetFill - fill)
	switch {
	case p < 0:
		return 0
	case p > 1:
		return 1
	default:
		return p
	}
}

// createCandidates returns the indices of absent nodes whose parents are all
// present — the nodes that may be created without a dependency violation.
func (e *engine) createCandidates() []int {
	var out []int
	for i := range e.nodes {
		if e.states[i].present {
			continue
		}
		ready := true
		for _, pi := range e.parents[i] {
			if !e.states[pi].present {
				ready = false
				break
			}
		}
		if ready {
			out = append(out, i)
		}
	}
	return out
}

// eagerCreateCandidates returns the entries of createCandidates whose node is
// pinned or rolling. A graph without such nodes has none, so it skips the scan.
func (e *engine) eagerCreateCandidates() []int {
	if !e.eager {
		return nil
	}
	var out []int
	for _, i := range e.createCandidates() {
		if e.nodes[i].Pinned || e.nodes[i].Roll != "" {
			out = append(out, i)
		}
	}
	return out
}

// setWhole reports whether every node of the rolling set roll is present.
func (e *engine) setWhole(roll string) bool {
	for _, i := range e.sets[roll] {
		if !e.states[i].present {
			return false
		}
	}
	return true
}

// deleteCandidates returns the indices of present, non-pinned nodes whose
// dependents are all absent — the nodes that may be deleted without a
// dependency violation. A parent of a present pinned node is never a candidate,
// since that dependent stays present. A rolling node is a candidate exactly
// when it is a root of a whole set, whatever its dependents, since a roll
// deletes them with it.
func (e *engine) deleteCandidates() []int {
	// Every root of a set asks whether the set is whole, so each set is checked
	// once up front rather than once per root.
	var whole map[string]bool
	if len(e.sets) > 0 {
		whole = make(map[string]bool, len(e.sets))
		for roll := range e.sets {
			whole[roll] = e.setWhole(roll)
		}
	}
	var out []int
	for i := range e.nodes {
		if !e.states[i].present || e.nodes[i].Pinned {
			continue
		}
		if roll := e.nodes[i].Roll; roll != "" {
			if e.rollRoot[i] && whole[roll] {
				out = append(out, i)
			}
			continue
		}
		free := true
		for _, ci := range e.children[i] {
			if e.states[ci].present {
				free = false
				break
			}
		}
		if free {
			out = append(out, i)
		}
	}
	return out
}

// mutateCandidates returns the indices of present, mutable nodes whose current
// instance has not yet been mutated or that are pinned — the nodes a
// mutation may target. A node stays a candidate across dependency changes (a
// mutation does not touch the graph), so the only bounds are liveness and,
// unless the node is pinned, the once-per-lifetime flag.
func (e *engine) mutateCandidates() []int {
	var out []int
	for i := range e.nodes {
		st, nd := &e.states[i], &e.nodes[i]
		if st.present && nd.Mutate != nil && (!st.mutated || nd.Pinned) {
			out = append(out, i)
		}
	}
	return out
}

// samplePopulation records the live-node count after a decision into the
// population series summary.
func (e *engine) samplePopulation() {
	if e.popSamples == 0 || e.present < e.popMin {
		e.popMin = e.present
	}
	if e.popSamples == 0 || e.present > e.popMax {
		e.popMax = e.present
	}
	e.popSum += e.present
	e.popSamples++
}

// dispatchCreate marks node idx present and launches its create. The create
// waits for the node's previous operation (serialization) and its parents'
// creates (so parent cloud ids are resolved) before acquiring a slot. It first
// deletes again each earlier instance of the node whose delete failed, since
// that instance still holds its share of the project's quota.
func (e *engine) dispatchCreate(ctx context.Context, idx int, offset time.Duration) {
	nd := e.nodes[idx]
	st := &e.states[idx]
	newOp := &op{done: make(chan struct{})}

	deps := make([]*op, 0, len(e.parents[idx])+1)
	if st.last != nil {
		deps = append(deps, st.last)
	}
	parentKeys, parentOps := e.parentOps(idx, &deps)
	retries := st.retryDeletes()

	st.present = true
	st.mutated = false // a fresh instance re-arms its at-most-once mutation
	st.create = newOp
	st.last = newOp
	e.present++

	e.launch(ctx, newOp, offset, func() {
		defer settleRetries(retries)
		if !e.await(ctx, deps, nd.Gate) {
			return
		}
		defer e.release(nd.Gate)
		e.runRetries(ctx, nd, offset, retries)
		if parentOpFailed(parentOps) {
			return // a parent's create failed (or produced no cloud id); skip the
			// doomed child create instead of recording a bookkeeping-artifact failure
		}
		ids := resolveIDs(parentKeys, parentOps)
		t0 := time.Now()
		// Publish whatever the closure returned even on failure: a create that
		// yielded a resource but failed readiness (a cinder volume stuck at
		// error) must stay deletable and in the run record, while a create that
		// yielded nothing publishes a zero resource. failed skips its doomed
		// children regardless of whether an id was produced.
		res, err := nd.Create(e.opContext(ctx), ids)
		newOp.res = res
		newOp.failed = err != nil
		e.res.add(outcome{offset: offset, latency: time.Since(t0), success: err == nil, errKind: e.classify(err)})
	})
}

// dispatchDelete marks node idx absent and launches its delete. The delete waits
// for the node's create (resource source), its parents' creates (cloud ids for a
// router-interface removal), the deletes of any former dependents (so a
// parent is never deleted while a child's cloud delete is still in flight), and
// the operations in extra, which a roll passes to order the replacements of
// one set.
func (e *engine) dispatchDelete(ctx context.Context, idx int, offset time.Duration, extra []*op) {
	nd := e.nodes[idx]
	st := &e.states[idx]
	// Assume the resource survives until the delete confirms otherwise, so a
	// delete cancelled before it ran, or a failed (or panicking) one, keeps it in
	// the run record rather than leaking it — address scopes can only be
	// reclaimed by recorded id.
	newOp := &op{done: make(chan struct{}), deleteFailed: true}
	createOp := st.create // node is present, so this is its current create

	deps := make([]*op, 0, len(e.parents[idx])+len(e.children[idx])+1)
	deps = append(deps, st.last) // == createOp: serializes and provides the resource
	parentKeys, parentOps := e.parentOps(idx, &deps)
	for _, ci := range e.children[idx] {
		cs := &e.states[ci]
		if !cs.present && cs.last != nil {
			deps = append(deps, cs.last)
		}
	}
	deps = append(deps, extra...)

	st.present = false
	st.last = newOp
	st.retire(createOp, newOp)
	e.present--

	e.launch(ctx, newOp, offset, func() {
		if !e.await(ctx, deps, nd.Gate) {
			return // never ran: the resource may still be there
		}
		defer e.release(nd.Gate)
		ids := resolveIDs(parentKeys, parentOps)
		newOp.ids = ids
		res := createOp.res
		if res.ID == "" {
			newOp.deleteFailed = false
			return // the create never produced a cloud resource; nothing to delete
		}
		// The delete closure owns retry and already-gone (404) tolerance.
		t0 := time.Now()
		err := nd.Delete(e.opContext(ctx), ids, res)
		newOp.deleteFailed = err != nil
		e.res.add(outcome{offset: offset, latency: time.Since(t0), success: err == nil, errKind: e.classify(err)})
		if err == nil {
			e.res.cycle() // a create and its delete both succeeded: one full cycle
		}
	})
}

// dispatchMutate marks node idx mutated and launches its in-place change. It
// mirrors dispatchDelete minus the population change and the dependent-delete
// waits: the mutation waits for the node's previous operation (serialization and
// resource source) and its parents' creates (cloud ids). Marking mutated at
// decision time bounds attempts, not just successes, so the schedule stays
// deterministic even when the mutation fails; the population is untouched, so
// the churn controller's economics are unchanged.
func (e *engine) dispatchMutate(ctx context.Context, idx int, offset time.Duration) {
	nd := e.nodes[idx]
	st := &e.states[idx]
	newOp := &op{done: make(chan struct{})}
	createOp := st.create // node is present, so this is its current create

	deps := make([]*op, 0, len(e.parents[idx])+1)
	deps = append(deps, st.last) // serializes this node's operations
	parentKeys, parentOps := e.parentOps(idx, &deps)

	st.mutated = true
	st.last = newOp

	e.launch(ctx, newOp, offset, func() {
		if !e.await(ctx, deps, nd.Gate) {
			return
		}
		defer e.release(nd.Gate)
		if parentOpFailed(parentOps) {
			return
		}
		res := createOp.res
		if createOp.failed || res.ID == "" {
			return // the create failed (e.g. never reached available) or produced no
			// resource; a not-ready instance cannot be reliably mutated
		}
		ids := resolveIDs(parentKeys, parentOps)
		t0 := time.Now()
		err := nd.Mutate(e.opContext(ctx), ids, res)
		e.res.add(outcome{offset: offset, latency: time.Since(t0), success: err == nil, errKind: e.classify(err)})
	})
}

// dispatchQuery launches a query. It waits for no other operation and touches no
// node, so all it needs is a concurrency slot.
func (e *engine) dispatchQuery(ctx context.Context, q Query, offset time.Duration) {
	e.launch(ctx, &op{done: make(chan struct{})}, offset, func() {
		if !e.await(ctx, nil, nil) {
			return
		}
		defer e.release(nil)
		t0 := time.Now()
		err := q.Run(e.opContext(ctx))
		e.res.add(outcome{offset: offset, latency: time.Since(t0), success: err == nil, errKind: e.classify(err)})
	})
}

// parentOps gathers node idx's parents' keys and current create ops, appending
// those ops to deps so the caller waits on them before resolving parent ids.
func (e *engine) parentOps(idx int, deps *[]*op) (keys []string, ops []*op) {
	keys = make([]string, len(e.parents[idx]))
	ops = make([]*op, len(e.parents[idx]))
	for j, pi := range e.parents[idx] {
		keys[j] = e.nodes[pi].Key
		ops[j] = e.states[pi].create
		*deps = append(*deps, e.states[pi].create)
	}
	return keys, ops
}

// launch starts an operation goroutine, tracking it on the wait group and
// closing its done channel when it finishes so dependents (and the drain) can
// proceed. The done channel closes even on early cancellation.
//
// It first blocks the scheduler on the pending pool, giving the scheduler
// backpressure: the pool caps how many operations are launched-but-unfinished,
// so the scheduler cannot outrun the worker pool and accumulate parked
// goroutines until the process runs out of memory. While shutting down (ctx
// cancelled) it launches anyway without a token, so the drain and bookkeeping
// stay consistent; the operation then early-returns on the cancelled context.
//
// A deferred recover keeps a panic in a cloud-call path (e.g. a nil-deref on a
// malformed API response) from unwinding the goroutine and crashing the whole
// run before the record is written: it logs the panic, records it as a failed
// operation, and lets the wait group, pending pool, and done channel release as
// usual. Any concurrency slot acquired in work is released by work's own defer
// during the unwind.
//
// The operation counts as in flight in the bucket of its decision offset from
// launch until after its outcome, a panic's included, is recorded and before
// done closes, so the bucket is not sealed while the operation can still add
// to it.
func (e *engine) launch(ctx context.Context, o *op, offset time.Duration, work func()) {
	acquired := false
	select {
	case e.pending <- struct{}{}:
		acquired = true
	case <-ctx.Done():
	}
	e.res.begin(offset)
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer close(o.done)
		if acquired {
			defer func() { <-e.pending }()
		}
		defer e.res.end(offset) // runs after the recover below has recorded a panic
		defer func() {
			if r := recover(); r != nil {
				slog.Error("chaos operation panicked; recording it as a failed operation",
					"panic", r, "stack", string(debug.Stack()))
				e.res.add(outcome{offset: offset, success: false, errKind: "panic"})
			}
		}()
		work()
	}()
}

// opContext returns the context an admitted operation's cloud call runs on.
// ctx still gates scheduling, the pending pool and await. In an unbounded run
// its cancellation is the normal end, so a call already in flight finishes
// within its own op timeout instead of being cut off mid-create, which would
// leave an untagged resource behind and count a failure that is not one. A
// bounded run's cancellation is an interruption and cuts the call short.
func (e *engine) opContext(ctx context.Context) context.Context {
	if e.cfg.Unbounded {
		return context.WithoutCancel(ctx)
	}
	return ctx
}

// await blocks until every dependency operation has finished, then takes the
// node's family gate (if any) and a concurrency slot. It returns false once the
// context is cancelled, even if all else is ready, in which case nothing is held
// and the operation must not run. Acquiring the slot only after dependencies are
// satisfied keeps a blocked dependent from holding a slot its dependency needs,
// so the bounded pool cannot deadlock. Taking the gate before the slot keeps an
// op parked behind a busy family from occupying a slot: only the family's running
// op holds one, leaving the pool free for other families to make progress.
func (e *engine) await(ctx context.Context, deps []*op, gate chan struct{}) bool {
	for _, d := range deps {
		select {
		case <-d.done:
		case <-ctx.Done():
			return false
		}
	}
	if gate != nil {
		select {
		case gate <- struct{}{}:
		case <-ctx.Done():
			return false
		}
	}
	select {
	case e.sem <- struct{}{}:
		// select picks at random among ready cases, so the slot may win over a
		// cancelled context. Admitting the op then would start, in an unbounded
		// run, a cloud call that ignores the stop.
		if ctx.Err() != nil {
			e.release(gate)
			return false
		}
		return true
	case <-ctx.Done():
		if gate != nil {
			<-gate // release the gate we took; no slot was acquired
		}
		return false
	}
}

// release returns the concurrency slot and, when the node has a family gate, the
// gate — the mirror of a successful await, run once per admitted operation. The
// slot is returned before the gate, the reverse of the acquire order.
func (e *engine) release(gate chan struct{}) {
	<-e.sem
	if gate != nil {
		<-gate
	}
}

// assemble builds a Result carrying decisions from the engine's counters,
// population summary, buckets and live resources. It runs on the scheduler
// goroutine. A mid-run snapshot for a checkpoint carries no decision log, and
// its Created lists only the resources whose create has finished.
func (e *engine) assemble(decisions []Decision) *Result {
	r := &Result{
		Decisions:  decisions,
		Created:    e.liveResources(),
		Creates:    e.creates,
		Deletes:    e.deletes,
		Mutates:    e.mutates,
		TargetFill: e.cfg.TargetFill,
		PopMin:     e.popMin,
		PopMax:     e.popMax,
		Buckets:    e.res.buckets(),
	}
	if e.cfg.Unbounded {
		r.BucketWidth = e.cfg.BucketWidth
	}
	if e.popSamples > 0 {
		r.PopMean = float64(e.popSum) / float64(e.popSamples)
	}

	e.res.mu.Lock()
	r.Cycles = e.res.cycles
	e.res.mu.Unlock()
	return r
}

// liveResources returns the cloud resources that may still exist, the run
// record's Created list. It runs on the scheduler goroutine, mid-run for a
// checkpoint or after the drain, and reads an op's outcome only once the op is
// finished. An instance whose create has finished with a cloud id is recorded
// when the node is logically present, or, for a deleted instance, while its
// delete is in flight or when it did not confirm removal, even if the node has
// been created again: the resource may still be in the cloud, and dropping it
// would leak a kind cleanup can only reclaim by recorded id (address scopes)
// silently. A create still in flight is not listed. After the drain every op
// is finished.
func (e *engine) liveResources() []resource.Resource {
	var live []resource.Resource
	for i := range e.nodes {
		st := &e.states[i]
		for _, r := range st.retired {
			if finished(r.create) && r.create.res.ID != "" && (!finished(r.del) || r.del.deleteFailed) {
				live = append(live, r.create.res)
			}
		}
		if st.present && finished(st.create) && st.create.res.ID != "" {
			live = append(live, st.create.res)
		}
	}
	return live
}

// finished reports, without blocking, whether o has completed. Once it has,
// o's outcome fields are published to the caller.
func finished(o *op) bool {
	select {
	case <-o.done:
		return true
	default:
		return false
	}
}

// parentOpFailed reports whether any parent's create op failed or produced no
// cloud id. Such a parent cannot support a child operation, so callers skip the
// child to keep the cascade of a failed create out of the latency/error report.
func parentOpFailed(ops []*op) bool {
	for _, o := range ops {
		if o.failed || o.res.ID == "" {
			return true
		}
	}
	return false
}

// resolveIDs maps each parent key to its created cloud id. It is called after
// the parent ops have finished, so reading their resources is safe.
func resolveIDs(keys []string, ops []*op) map[string]string {
	ids := make(map[string]string, len(keys))
	for i, k := range keys {
		ids[k] = ops[i].res.ID
	}
	return ids
}

// sortedErrorCounts turns an error-kind tally into a slice sorted by kind, for a
// deterministic report.
func sortedErrorCounts(m map[string]int) []metrics.ErrorCount {
	if len(m) == 0 {
		return nil
	}
	out := make([]metrics.ErrorCount, 0, len(m))
	for kind, count := range m {
		out = append(out, metrics.ErrorCount{Kind: kind, Count: count})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out
}

// classify labels an operation error for the per-bucket error breakdown. It
// defers to the service-supplied Config.Classify when set so the labels match
// the kinds operators already see in that service's metrics report; otherwise a
// minimal default covers only the service-agnostic outcomes.
func (e *engine) classify(err error) string {
	if e.cfg.Classify != nil {
		return e.cfg.Classify(err)
	}
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "other"
	}
}
