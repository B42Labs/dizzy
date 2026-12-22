package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/B42Labs/dizzy/internal/chaos"
	"github.com/B42Labs/dizzy/internal/config"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/placement"
	placementexec "github.com/B42Labs/dizzy/internal/placement/executor"
	placementplan "github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/run"
	"github.com/B42Labs/dizzy/internal/telemetry"
)

// newPlacementMonitorCmd builds "placement monitor": the Placement counterpart
// to the other monitors. It drives the same service-agnostic loop
// (runMonitorLoop, runIteration) with a runOnce that composes the single-shot
// pipeline — opt-in pre-flight sweep (--reclaim-orphans) → apply → cleanup —
// continuously (the default) or on a fixed cadence, unattended, exporting the
// same per-operation and per-iteration metrics (via --otel, tagged
// service=placement). The pre-checks run once at startup, so a wrong cloud or
// token fails fast. An iteration whose cleanup fails, or whose apply timed out,
// is cleaned up again before each later iteration until that succeeds, and any
// still pending at shutdown is logged with the command that reclaims it.
func newPlacementMonitorCmd(opts *globalOptions) *cobra.Command {
	var (
		scenarioPath   string
		sets           []string
		keepRunRecords bool
		reclaimOrphans bool
		privilege      string
		cfg            monitorConfig
	)

	cmd := &cobra.Command{
		Use:   "monitor",
		Short: "Run apply→cleanup provider iterations continuously or on a cadence and export metrics",
		Long: "Run apply→cleanup provider iterations continuously or on a cadence and export metrics.\n\n" +
			"An iteration cleans up after itself by its own run id, so several monitors can share a cloud.\n" +
			"With --reclaim-orphans it first deletes what any dizzy run left behind. Placement objects are\n" +
			"global to the cloud, so that sweep also hits a run that is still active in another project: use it\n" +
			"only when no other dizzy process targets Placement on this cloud.",
		RunE: func(cmd *cobra.Command, args []string) error {
			_, p, err := buildPlacementPlanFromFlags(cmd, opts, scenarioPath, sets)
			if err != nil {
				return err
			}
			if err := checkPlacementPrivilege(privilege); err != nil {
				return err
			}
			if err := cfg.validate(); err != nil {
				return err
			}

			// Two-phase shutdown: the first SIGINT/SIGTERM cancels the loop for a
			// graceful stop; a second signal takes the default disposition and kills
			// the process.
			//
			// A Ctrl-C also ends the tee this command may be piped into. With SIGPIPE
			// ignored, the next write to it returns an error instead of killing the
			// process before the teardown.
			signal.Ignore(syscall.SIGPIPE)
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			go func() {
				<-ctx.Done()
				stop()
			}()

			tel, err := setupTelemetry(ctx, opts, telemetry.Config{
				Cloud: opts.cloudName(), Scenario: p.Scenario, Service: "placement",
			})
			if err != nil {
				return fmt.Errorf("setting up telemetry: %w", err)
			}
			defer flushTelemetry(tel)
			cfg.health = opts.health()

			// The checks run once, on a client of their own; each iteration
			// authenticates again (see the runOnce closure), so a multi-day loop is
			// not at the mercy of token expiry.
			if _, _, err := connectPlacement(ctx, opts, privilege); err != nil {
				return err
			}

			// 0 means continuous; log it as such so the startup line explains itself.
			interval := cfg.interval.String()
			if cfg.interval == 0 {
				interval = "continuous"
			}
			slog.Info("starting monitor", "scenario", p.Scenario, "interval", interval,
				"iterations", cfg.iterations, "errorWait", cfg.errorWait, "reclaimOrphans", reclaimOrphans, "otel", opts.otel)

			pending := &placementPendingCleanups{}
			runOnce := placementMonitorRunOnce(opts, p, tel, keepRunRecords, reclaimOrphans, pending)

			iterations, failures := runMonitorLoop(ctx, cfg, chaos.RealClock{}, runOnce)
			pending.logRemaining()
			slog.Info("monitor finished", "iterations", iterations, "failures", failures)
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&scenarioPath, "scenario", "", "path to the scenario YAML file (required)")
	flags.StringArrayVar(&sets, "set", nil, "override a scenario value, e.g. --set resources.providers=20 (repeatable)")
	flags.DurationVar(&cfg.interval, "interval", 0, "target cadence between iteration starts, e.g. 15m; a longer iteration starts the next immediately (default 0 = continuous: iterations run back-to-back)")
	flags.IntVar(&cfg.iterations, "iterations", 0, "stop after this many iterations (0 = run forever)")
	flags.DurationVar(&cfg.errorWait, "error-wait", 0, "extra pause after a failed iteration before the next starts (0 = off)")
	flags.BoolVar(&keepRunRecords, "keep-run-records", false, "write a run-<id>.json per iteration (off by default: in monitor mode they accumulate unboundedly)")
	flags.BoolVar(&reclaimOrphans, "reclaim-orphans", false, "before each iteration, delete the leftover providers, allocations, traits and resource classes of ALL dizzy runs cloud-wide (off by default); only safe when no other dizzy process targets Placement on this cloud, from any project")
	registerPlacementPrivilege(flags, &privilege)
	// MarkFlagRequired only fails for an unknown flag; scenario was just added.
	_ = cmd.MarkFlagRequired("scenario")

	return cmd
}

// placementMonitorRunOnce builds the production per-iteration closure the loop
// drives. Each iteration gets a fresh run id, a fresh metrics collector, and its
// own authenticated client. It first cleans up again the earlier iterations
// that are still pending, recorded into a collector of their own so the
// iteration's op counts and wall time stay comparable; a signal during that
// ends the iteration before it starts. It then runs the three phases of
// placementIterationDeps, records the per-iteration summary metrics and logs a
// one-line summary.
func placementMonitorRunOnce(opts *globalOptions, p *placementplan.Plan, tel *telemetry.Telemetry, keepRunRecords, reclaimOrphans bool, pending *placementPendingCleanups) func(ctx context.Context, iter int) bool {
	return func(ctx context.Context, iter int) bool {
		runID, err := newRunID()
		if err != nil {
			slog.Error("generating run id failed; skipping iteration", "iteration", iter, "error", err)
			return false
		}
		gc, err := config.NewPlacementClient(ctx, opts.osCloud)
		if err != nil {
			slog.Error("iteration authentication failed", "iteration", iter, "run", runID, "error", err)
			return false
		}
		clientOpts, err := placementOptions(gc)
		if err != nil {
			slog.Error("iteration token is unusable", "iteration", iter, "run", runID, "error", err)
			return false
		}
		collector := metrics.NewCollector()
		client := placement.New(gc, runID, collector, clientOpts)
		client.SetTelemetry(tel)

		// A client's run id only names what it creates; each pending run id reaches
		// Cleanup as its argument.
		reclaimClient := placement.New(gc, runID, metrics.NewCollector(), clientOpts)
		reclaimClient.SetTelemetry(tel)
		pending.reclaim(ctx, func(ctx context.Context, id string) (int, error) {
			return placementexec.Cleanup(ctx, reclaimClient, id, nil, opts.concurrency, opts.timeout)
		})
		if ctx.Err() != nil {
			return false
		}

		start := time.Now()
		hb := startHeartbeat(ctx, "monitor iteration in progress",
			collectorSnapshot(collector, start, "iteration", iter, "run", runID))
		res := runIteration(ctx, placementIterationDeps(client, p, runID, reclaimOrphans, pending, opts.concurrency, opts.timeout))
		hb.stop()

		wall := time.Since(start)
		agg := collector.Aggregate(wall)
		// Record on a context that survives a first-signal cancel so the final
		// iteration's metrics still make it into the export.
		tel.RecordIteration(context.WithoutCancel(ctx), wall, res.ok)
		tel.RecordIterationOperations(context.WithoutCancel(ctx),
			agg.Overall.Attempted, agg.Overall.Succeeded, agg.Overall.Failed)

		if keepRunRecords {
			rec := &run.Record{
				RunID:      runID,
				Service:    "placement",
				Scenario:   p.Scenario,
				Seed:       p.Seed,
				StartedAt:  start,
				FinishedAt: start.Add(wall),
				Created:    res.created,
				Metrics:    agg,
			}
			if res.err != nil {
				rec.Error = res.err.Error()
			}
			writeIterationRecord(rec)
		}

		attrs := []any{
			"iteration", iter, "run", runID,
			"duration", wall.Round(time.Millisecond),
			"ok", res.ok, "ops", agg.Overall.Attempted, "failed", agg.Overall.Failed,
			"swept", res.swept, "deleted", res.deleted,
			"pending", len(pending.runIDs),
		}
		if res.err != nil {
			attrs = append(attrs, "error", res.err.Error())
		}
		slog.Info("iteration complete", attrs...)
		return res.ok
	}
}

// placementIterationDeps builds one iteration's three phases over client, bound
// to runID. The pre-flight sweep tears down what any dizzy run left behind, but
// only with reclaimOrphans: the listings are cloud-wide, so an unconditional
// sweep would delete a concurrent run's providers. Off, it sends no request.
// A cleanup that fails adds the run to pending, so a later iteration tries again,
// and so does an apply that timed out: Placement completes a request its client
// gave up on, so a create can land after the cleanup listed the providers.
func placementIterationDeps(client *placement.Client, p *placementplan.Plan, runID string, reclaimOrphans bool, pending *placementPendingCleanups, concurrency int, opTimeout time.Duration) iterationDeps {
	var timedOut bool
	return iterationDeps{
		preflight: func(ctx context.Context) (int, error) {
			if !reclaimOrphans {
				return 0, nil
			}
			// The fresh run id satisfies Cleanup's guard; the orphan adapter ignores
			// it.
			return placementexec.Cleanup(ctx, placementOrphanCleaner{client}, runID, nil, concurrency, opTimeout)
		},
		apply: func(ctx context.Context) ([]resource.Resource, error) {
			r, err := placementexec.Apply(ctx, client, p, concurrency, opTimeout)
			timedOut = errors.Is(err, context.DeadlineExceeded)
			return r.Created, err
		},
		cleanup: func(ctx context.Context, created []resource.Resource) (int, error) {
			n, err := placementexec.Cleanup(ctx, client, runID, created, concurrency, opTimeout)
			if err != nil {
				pending.add(runID)
				slog.Warn("cleanup failed; retrying it before the next iteration", "run", runID, "pending", len(pending.runIDs), "error", err)
			} else if timedOut {
				pending.add(runID)
				slog.Warn("a request timed out and may still land; cleaning up again before the next iteration", "run", runID, "pending", len(pending.runIDs))
			}
			return n, err
		},
	}
}

// maxPendingPlacementCleanups caps how many iterations placement monitor keeps
// for a later cleanup; past it, the oldest is dropped.
const maxPendingPlacementCleanups = 20

// placementPendingCleanups holds the run ids of the iterations whose cleanup
// failed or may have come before a create that timed out, oldest first, so each
// later iteration can clean them up again, which stays safe beside a concurrent
// run, unlike --reclaim-orphans. A run id is enough to find everything that is
// left of a run. It is kept in memory only, so a restart forgets it, and used
// only from the monitor loop's single goroutine, so it takes no lock.
type placementPendingCleanups struct{ runIDs []string }

// add appends a run to clean up again. When that exceeds the cap, the oldest is
// dropped and logged with the command that reclaims it.
func (p *placementPendingCleanups) add(runID string) {
	p.runIDs = append(p.runIDs, runID)
	if len(p.runIDs) > maxPendingPlacementCleanups {
		logUnreclaimedPlacement("too many pending cleanups; dropping the oldest", p.runIDs[0])
		p.runIDs = p.runIDs[1:]
	}
}

// reclaim runs clean for each run, oldest first, and stops before the next one
// once ctx is done. A run whose cleanup fails again is kept.
func (p *placementPendingCleanups) reclaim(ctx context.Context, clean func(ctx context.Context, runID string) (int, error)) {
	var kept []string
	for _, id := range p.runIDs {
		if ctx.Err() != nil {
			kept = append(kept, id)
			continue
		}
		n, err := clean(ctx, id)
		if err != nil {
			slog.Warn("pending cleanup failed; retrying before the next iteration", "run", id, "deleted", n, "error", err)
			kept = append(kept, id)
			continue
		}
		slog.Info("pending cleanup reclaimed", "run", id, "deleted", n)
	}
	p.runIDs = kept
}

// logRemaining logs each run still pending a cleanup, since a restart forgets
// them.
func (p *placementPendingCleanups) logRemaining() {
	for _, id := range p.runIDs {
		logUnreclaimedPlacement("cleanup still pending at shutdown", id)
	}
}

// logUnreclaimedPlacement logs a run the monitor will not clean up any more,
// with the command that does.
func logUnreclaimedPlacement(msg, runID string) {
	slog.Error(msg, "run", runID, "reclaim", "dizzy placement cleanup --run-id "+runID)
}

// placementOrphanCleaner adapts a Placement client to the placementexec.Cleaner
// seam for the pre-flight sweep: it ignores the run id and discovers the
// providers, traits and resource classes of every dizzy run, each still proven
// dizzy's own by name and, for a provider, by UUID. ListConsumers and Delete
// promote from the embedded client.
type placementOrphanCleaner struct{ *placement.Client }

// The sweep adapter must satisfy the same seam as the client it wraps.
var _ placementexec.Cleaner = placementOrphanCleaner{}

// ListProvidersByRun ignores the run id and lists the providers of every run.
func (o placementOrphanCleaner) ListProvidersByRun(ctx context.Context, _ string) ([]placement.Provider, error) {
	return o.ListProvidersByAnyRun(ctx)
}

// ListProvidersByAggregate returns nothing, since each run has an aggregate of
// its own. When the full listing fails, the sweep therefore deletes nothing and
// fails with the listing error.
func (o placementOrphanCleaner) ListProvidersByAggregate(context.Context, string) ([]placement.Provider, error) {
	return nil, nil
}

// ListTraitsByRun ignores the run id and lists the traits of every run.
func (o placementOrphanCleaner) ListTraitsByRun(ctx context.Context, _ string) ([]resource.Resource, error) {
	return o.ListTraitsByAnyRun(ctx)
}

// ListResourceClassesByRun ignores the run id and lists the resource classes of
// every run.
func (o placementOrphanCleaner) ListResourceClassesByRun(ctx context.Context, _ string) ([]resource.Resource, error) {
	return o.ListResourceClassesByAnyRun(ctx)
}
