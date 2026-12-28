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

	"github.com/gophercloud/gophercloud/v2"
	"github.com/spf13/cobra"

	"github.com/B42Labs/dizzy/internal/chaos"
	"github.com/B42Labs/dizzy/internal/config"
	"github.com/B42Labs/dizzy/internal/designate"
	designateexec "github.com/B42Labs/dizzy/internal/designate/executor"
	designateplan "github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/run"
	"github.com/B42Labs/dizzy/internal/telemetry"
)

// errDesignateMonitorNoProject is returned when the startup auth result names no
// project. The pre-flight sweep is scoped to the token's project, so a monitor
// without one could only sweep unscoped, which it never does.
var errDesignateMonitorNoProject = errors.New("designate monitor needs a project-scoped credential: the auth result carries no project id, and the pre-flight sweep never lists beyond the token's project")

// newDesignateMonitorCmd builds "designate monitor": the DNS counterpart to the
// other monitors. It drives the same service-agnostic loop (runMonitorLoop,
// runIteration) with a runOnce that composes the single-shot pipeline
// (project-scoped pre-flight sweep, quota pre-check and apply, cleanup)
// continuously, which is the default, or on a fixed cadence, unattended, for days
// or weeks. It exports the same per-operation and per-iteration metrics, tagged
// service=designate. The command refuses to start when the auth result names no
// project. At startup it checks the plan against the quota limits alone, since the
// zones a killed monitor left are only swept by the first iteration; each
// iteration then counts the existing zones too.
func newDesignateMonitorCmd(opts *globalOptions) *cobra.Command {
	var (
		scenarioPath   string
		sets           []string
		keepRunRecords bool
		nameservers    []string
		cfg            monitorConfig
	)

	cmd := &cobra.Command{
		Use:   "monitor",
		Short: "Run sweep→apply→cleanup zone iterations continuously or on a cadence and export metrics",
		Long: "Run sweep→apply→cleanup zone iterations continuously or on a cadence and export metrics.\n\n" +
			"Run only one dizzy process per project: the pre-flight sweep is always on and, before every " +
			"iteration, deletes every zone in the token's project whose name starts with dizzy- and whose " +
			"description carries dizzy's stamp, with its recordsets, so a concurrent designate apply, chaos, " +
			"or monitor in the same project is torn down mid-flight.",
		RunE: func(cmd *cobra.Command, args []string) error {
			_, p, err := buildDesignatePlanFromFlags(cmd, opts, scenarioPath, sets)
			if err != nil {
				return err
			}
			clientOpts, err := designateOptions(nameservers, p)
			if err != nil {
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
				Cloud: opts.cloudName(), Scenario: p.Scenario, Service: "designate",
			})
			if err != nil {
				return fmt.Errorf("setting up telemetry: %w", err)
			}
			defer flushTelemetry(tel)
			cfg.health = opts.health()

			// The checks run once, on a client of their own; each iteration
			// authenticates again (see the runOnce closure), so a multi-day loop is
			// not at the mercy of token expiry.
			gc, err := config.NewDNSClient(ctx, opts.osCloud)
			if err != nil {
				return fmt.Errorf("creating dns client: %w", err)
			}
			if _, ok := designate.ProjectIDFromAuth(gc); !ok {
				return errDesignateMonitorNoProject
			}
			if err := designatePrecheck(ctx, gc, p, opts.timeout, designate.PrecheckLimits); err != nil {
				return err
			}

			// 0 means continuous; log it as such so the startup line explains itself.
			interval := cfg.interval.String()
			if cfg.interval == 0 {
				interval = "continuous"
			}
			slog.Info("starting monitor", append(designatePlanAttrs(p), "interval", interval,
				"iterations", cfg.iterations, "errorWait", cfg.errorWait, "otel", opts.otel)...)

			runOnce := designateMonitorRunOnce(opts, p, clientOpts, tel, keepRunRecords)

			iterations, failures := runMonitorLoop(ctx, cfg, chaos.RealClock{}, runOnce)
			slog.Info("monitor finished", "iterations", iterations, "failures", failures)
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&scenarioPath, "scenario", "", "path to the scenario YAML file (required)")
	flags.StringArrayVar(&sets, "set", nil, "override a scenario value, e.g. --set distribution.lookup_ratio=1 (repeatable)")
	flags.DurationVar(&cfg.interval, "interval", 0, "target cadence between iteration starts, e.g. 15m; a longer iteration starts the next immediately (default 0 = continuous: iterations run back-to-back)")
	flags.IntVar(&cfg.iterations, "iterations", 0, "stop after this many iterations (0 = run forever)")
	flags.DurationVar(&cfg.errorWait, "error-wait", 0, "extra pause after a failed iteration before the next starts (0 = off)")
	flags.BoolVar(&keepRunRecords, "keep-run-records", false, "write a run-<id>.json per iteration (off by default: in monitor mode they accumulate unboundedly)")
	registerDesignateNameserver(flags, &nameservers)
	// MarkFlagRequired only fails for an unknown flag; scenario was just added.
	_ = cmd.MarkFlagRequired("scenario")

	return cmd
}

// designateMonitorRunOnce builds the production per-iteration closure the loop
// drives. Each iteration gets a fresh run id, a fresh metrics collector, and its
// own authenticated client; it runs the three phases of designateIterationDeps,
// then records the per-iteration summary metrics and logs a one-line summary.
func designateMonitorRunOnce(opts *globalOptions, p *designateplan.Plan, clientOpts designate.Options, tel *telemetry.Telemetry, keepRunRecords bool) func(ctx context.Context, iter int) bool {
	return func(ctx context.Context, iter int) bool {
		runID, err := newRunID()
		if err != nil {
			slog.Error("generating run id failed; skipping iteration", "iteration", iter, "error", err)
			return false
		}
		// A fresh Keystone auth per iteration sidesteps token expiry over a
		// multi-day loop and turns an unhealthy Keystone into a failed iteration
		// rather than a dead loop.
		gc, err := config.NewDNSClient(ctx, opts.osCloud)
		if err != nil {
			slog.Error("iteration authentication failed", "iteration", iter, "run", runID, "error", err)
			return false
		}
		collector := metrics.NewCollector()
		client := designate.New(gc, runID, collector, clientOpts)
		client.SetTelemetry(tel)

		start := time.Now()
		hb := startHeartbeat(ctx, "monitor iteration in progress",
			collectorSnapshot(collector, start, "iteration", iter, "run", runID))
		res := runIteration(ctx, designateIterationDeps(gc, client, p, runID, opts.concurrency, opts.timeout))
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
				Service:    "designate",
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
		}
		if res.err != nil {
			attrs = append(attrs, "error", res.err.Error())
		}
		slog.Info("iteration complete", attrs...)
		return res.ok
	}
}

// designateIterationDeps builds one iteration's three phases over gc and client,
// which is bound to runID. The pre-flight sweep deletes every zone of the token's
// project that carries dizzy's stamp, whatever run created it; apply checks the
// quotas on this iteration's own client before anything is created, counting the
// zones the sweep left, and then runs the plan; cleanup deletes the zones of this
// run, unioned with what apply created.
func designateIterationDeps(gc *gophercloud.ServiceClient, client *designate.Client, p *designateplan.Plan, runID string, concurrency int, opTimeout time.Duration) iterationDeps {
	return iterationDeps{
		preflight: func(ctx context.Context) (int, error) {
			// The fresh run id satisfies Cleanup's guard; the orphan adapter ignores
			// it.
			return designateexec.Cleanup(ctx, designateOrphanCleaner{client}, runID, nil, concurrency, opTimeout)
		},
		apply: func(ctx context.Context) ([]resource.Resource, error) {
			if err := designatePrecheck(ctx, gc, p, opTimeout, designate.PrecheckQuota); err != nil {
				return nil, err
			}
			r, err := designateexec.Apply(ctx, client, p, concurrency, opTimeout)
			return r.Created, err
		},
		cleanup: func(ctx context.Context, created []resource.Resource) (int, error) {
			n, err := designateexec.Cleanup(ctx, client, runID, created, concurrency, opTimeout)
			if err != nil {
				// runIteration drops this error when the apply failed too.
				slog.Warn("cleanup failed; zones may be left behind", "run", runID, "error", err, "reclaim", "designate cleanup --run-id "+runID)
			}
			return n, err
		},
	}
}

// designateOrphanCleaner adapts a Designate client to the designateexec.Cleaner
// seam for the pre-flight sweep: it ignores the run id and discovers the stamped
// zones of every run in the token's project. The delete and its wait promote from
// the embedded client.
type designateOrphanCleaner struct{ *designate.Client }

// The sweep adapter must satisfy the same seam as the client it wraps.
var _ designateexec.Cleaner = designateOrphanCleaner{}

// ListZonesByRun ignores the run id and lists the zones of every run, so the
// sweep reclaims what a crashed iteration left whose run id is no longer known.
func (o designateOrphanCleaner) ListZonesByRun(ctx context.Context, _ string) ([]resource.Resource, error) {
	return o.ListZonesByAnyRun(ctx)
}
