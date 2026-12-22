package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/B42Labs/dizzy/internal/chaos"
	"github.com/B42Labs/dizzy/internal/chaos/placementgraph"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/placement"
	placementexec "github.com/B42Labs/dizzy/internal/placement/executor"
	placementplan "github.com/B42Labs/dizzy/internal/placement/plan"
	placementscenario "github.com/B42Labs/dizzy/internal/placement/scenario"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/run"
	"github.com/B42Labs/dizzy/internal/telemetry"
)

// defaultChaosQueryRatio is the built-in per-step probability of one candidate
// query, used when neither the scenario chaos block nor the --query-ratio flag
// supplies one. The temporal defaults it joins live in chaos.go, and
// defaultChaosLifecycleRatio, which the inventory updates use, in nova_chaos.go.
const defaultChaosQueryRatio = 0.5

// newPlacementChaosCmd builds "placement chaos": a random churn/soak run that,
// for a configured duration or until it is stopped (--duration 0), continuously
// creates and deletes providers with their inventories and claims and releases
// allocations, queries allocation candidates, and occasionally updates a live
// provider's inventory totals, bounded by the scenario as the spatial envelope.
// It authenticates, runs the pre-checks, provisions the classes and traits once,
// runs the churn, rewrites its run record every chaosCheckpointInterval while it
// runs, records the run, and — whether it completed or was interrupted, unless
// --no-cleanup — tears everything down by identity and reports any leak.
func newPlacementChaosCmd(opts *globalOptions) *cobra.Command {
	var (
		scenarioPath   string
		sets           []string
		noCleanup      bool
		f              chaosFlags
		queryRatio     float64
		lifecycleRatio float64
		privilege      string
	)

	cmd := &cobra.Command{
		Use:   "chaos",
		Short: "Run continuous randomized provider/allocation churn with candidate queries within a scenario envelope",
		Long: "Run continuous randomized provider/allocation churn with candidate queries within a scenario envelope.\n\n" +
			"Placement objects are global to the cloud. Do not run it while a placement monitor --reclaim-orphans\n" +
			"runs anywhere on the same cloud, from whatever project: that sweep deletes every dizzy provider,\n" +
			"trait and resource class, so this run's would be torn down mid-flight.",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, p, err := buildPlacementPlanFromFlags(cmd, opts, scenarioPath, sets)
			if err != nil {
				return err
			}
			if err := checkPlacementPrivilege(privilege); err != nil {
				return err
			}

			cfg := mergePlacementChaosConfig(cmd, opts, s, f, queryRatio, lifecycleRatio)
			cfg.Classify = placement.ClassifyOperationError
			if err := cfg.Validate(); err != nil {
				return err
			}

			// Two-phase shutdown: the first Ctrl-C / SIGTERM cancels the run so the
			// churn stops, then the teardown below runs. Unregistering the handler
			// right after means a second signal takes the default disposition and
			// kills the process.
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

			runID, err := newRunID()
			if err != nil {
				return err
			}

			gc, clientOpts, err := connectPlacement(ctx, opts, privilege)
			if err != nil {
				return err
			}

			collector := metrics.NewCollector()
			client := placement.New(gc, runID, collector, clientOpts)
			client.SetTelemetry(tel)

			nodes, queries, err := placementgraph.Build(p, client, opts.timeout)
			if err != nil {
				return fmt.Errorf("building churn graph: %w", err)
			}
			cfg.Queries = queries

			// The classes and traits are the stable scaffold every provider refers
			// to: created once here, and part of the run record from the first
			// checkpoint on.
			scaffold, err := placementScaffold(ctx, client, p, runID, opts)
			if err != nil {
				return err
			}

			slog.Info("starting churn run", append(placementPlanAttrs(p), "run", runID,
				"duration", chaosDurationLabel(cfg), "minInterval", cfg.MinInterval, "maxInterval", cfg.MaxInterval,
				"maxParallel", cfg.MaxParallel, "queryRatio", cfg.QueryRatio, "lifecycleRatio", cfg.ResizeRatio, "concurrency", cfg.Concurrency)...)

			start := time.Now()
			// buildRecord builds the run record as of finished, for the
			// checkpoints written while the churn runs and for the final record.
			buildRecord := func(r *chaos.Result, finished time.Time) *run.Record {
				return &run.Record{
					RunID:      runID,
					Service:    "placement",
					Scenario:   p.Scenario,
					Seed:       p.Seed,
					StartedAt:  start,
					FinishedAt: finished,
					Created:    slices.Concat(scaffold, r.Created),
					Metrics:    collector.Aggregate(finished.Sub(start)),
					Chaos:      chaosStats(r),
				}
			}
			cfg.CheckpointInterval = chaosCheckpointInterval
			cfg.OnCheckpoint = chaosCheckpoint(".", buildRecord)

			hb := startHeartbeat(ctx, "churn in progress", collectorSnapshot(collector, start, "duration", chaosDurationLabel(cfg)))
			result, runErr := chaos.Run(ctx, nodes, p.Seed, cfg, chaos.RealClock{})
			hb.stop()
			finished := time.Now()
			if runErr != nil {
				return fmt.Errorf("running churn (run %s): %w", runID, runErr)
			}
			rec := buildRecord(result, finished)

			// A churn run is a single iteration: export the same per-iteration
			// summary metrics from the pre-teardown aggregate. An interrupted run
			// counts as a failed iteration.
			interrupted := chaosInterrupted(ctx, cfg)
			tel.RecordIteration(ctx, rec.Metrics.Wall, !interrupted)
			tel.RecordIterationOperations(ctx, rec.Metrics.Overall.Attempted, rec.Metrics.Overall.Succeeded, rec.Metrics.Overall.Failed)

			// An output that cannot be written must not cost the record or the
			// teardown, so its error is returned last.
			_, printErr := fmt.Fprint(cmd.OutOrStdout(), rec.Metrics.Summary())

			recordPath, werr := run.Write(".", rec)
			if werr != nil {
				slog.Error("writing run record failed; clean up by run id", "run", runID, "error", werr)
			} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "run record written to %s\n", recordPath); err != nil {
				printErr = err
			}

			if err := finishPlacementChurn(ctx, cmd, client, runID, recordPath, rec.Created, interrupted, noCleanup, opts.concurrency, opts.timeout); err != nil {
				return err
			}
			if printErr != nil {
				return fmt.Errorf("writing output (run %s): %w", runID, printErr)
			}
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&scenarioPath, "scenario", "", "path to the scenario YAML file (required)")
	flags.StringArrayVar(&sets, "set", nil, "override a scenario value, e.g. --set resources.providers=20 (repeatable)")
	flags.DurationVar(&f.duration, "duration", 0, "total wall-clock runtime of the churn; 0 runs until interrupted (required via flag or the scenario chaos block)")
	flags.DurationVar(&f.bucketWidth, "bucket-width", defaultChaosBucketWidth, "width of one time bucket in an unbounded run's time series, at least 1m")
	flags.DurationVar(&f.minInterval, "min-interval", defaultChaosMinInterval, "minimum random delay between scheduled actions")
	flags.DurationVar(&f.maxInterval, "max-interval", defaultChaosMaxInterval, "maximum random delay between scheduled actions")
	flags.IntVar(&f.maxParallel, "max-parallel", 0, "maximum concurrent in-flight churn operations (default: --concurrency)")
	flags.Float64Var(&f.churnRatio, "churn-ratio", defaultChaosChurnRatio, "create bias at steady state, between 0 and 1")
	flags.Float64Var(&f.targetFill, "target-fill", defaultChaosTargetFill, "fraction of the envelope to keep populated on average, between 0 and 1")
	flags.Float64Var(&queryRatio, "query-ratio", defaultChaosQueryRatio, "probability per churn step of one allocation-candidate query, between 0 and 1")
	flags.Float64Var(&lifecycleRatio, "lifecycle-ratio", defaultChaosLifecycleRatio, "probability per churn step without a query of updating a live provider's inventory totals, between 0 and 1")
	flags.BoolVar(&noCleanup, "no-cleanup", false, "leave the resources in place — at the end of the run or on interrupt — instead of tearing them down by identity")
	registerPlacementPrivilege(flags, &privilege)
	// MarkFlagRequired only fails for an unknown flag; "scenario" was just added.
	_ = cmd.MarkFlagRequired("scenario")

	return cmd
}

// placementScaffold provisions the plan's classes and traits. When that fails or
// is interrupted, no churn starts and no record is written, so placementScaffold
// deletes what was created right away, on a context that outlives the signal,
// and returns the error, with the cleanup command should that fail too.
func placementScaffold(ctx context.Context, c *placement.Client, p *placementplan.Plan, runID string, opts *globalOptions) ([]resource.Resource, error) {
	scaffold, err := placementexec.Scaffold(ctx, c, p, opts.concurrency, opts.timeout)
	if err == nil {
		return scaffold, nil
	}
	err = fmt.Errorf("creating the classes and traits (run %s): %w", runID, err)
	if _, cleanupErr := placementexec.Cleanup(context.WithoutCancel(ctx), c, runID, nil, opts.concurrency, opts.timeout); cleanupErr != nil {
		return nil, fmt.Errorf("%w; teardown incomplete: %w; reclaim the rest with: placement cleanup --run-id %s", err, cleanupErr, runID)
	}
	return nil, fmt.Errorf("%w%s", err, placementLateHint(err, runID))
}

// mergePlacementChaosConfig builds the churn config from three layers, lowest
// precedence first: built-in defaults, the scenario's chaos block (each non-zero
// field), and the dedicated flags (each one explicitly set). A zero field in the
// chaos block falls back to the default; to set a field to zero use the flag —
// except query_ratio and lifecycle_ratio, pointers whose explicit 0 switches the
// queries or the inventory updates off while an omitted key falls back to the
// default. The lifecycle ratio maps onto the engine's mutate probability
// (chaos.Config.ResizeRatio).
func mergePlacementChaosConfig(cmd *cobra.Command, opts *globalOptions, s placementscenario.Scenario, f chaosFlags, queryRatio, lifecycleRatio float64) chaos.Config {
	cfg := chaos.Config{
		MinInterval: defaultChaosMinInterval,
		MaxInterval: defaultChaosMaxInterval,
		MaxParallel: opts.concurrency,
		ChurnRatio:  defaultChaosChurnRatio,
		TargetFill:  defaultChaosTargetFill,
		QueryRatio:  defaultChaosQueryRatio,
		ResizeRatio: defaultChaosLifecycleRatio,
		Concurrency: opts.concurrency,
		BucketWidth: defaultChaosBucketWidth,
	}

	if c := s.Chaos; c != nil {
		if c.Duration > 0 {
			cfg.Duration = time.Duration(c.Duration)
		}
		if c.Interval.Min > 0 {
			cfg.MinInterval = time.Duration(c.Interval.Min)
		}
		if c.Interval.Max > 0 {
			cfg.MaxInterval = time.Duration(c.Interval.Max)
		}
		if c.Parallel.Max > 0 {
			cfg.MaxParallel = c.Parallel.Max
		}
		if c.ChurnRatio > 0 {
			cfg.ChurnRatio = c.ChurnRatio
		}
		if c.TargetFill > 0 {
			cfg.TargetFill = c.TargetFill
		}
		if c.BucketWidth > 0 {
			cfg.BucketWidth = time.Duration(c.BucketWidth)
		}
		if c.QueryRatio != nil {
			cfg.QueryRatio = *c.QueryRatio
		}
		if c.LifecycleRatio != nil {
			cfg.ResizeRatio = *c.LifecycleRatio
		}
	}

	if cmd.Flags().Changed("duration") {
		cfg.Duration = f.duration
		cfg.Unbounded = f.duration == 0
	}
	if cmd.Flags().Changed("bucket-width") {
		cfg.BucketWidth = f.bucketWidth
	}
	if cmd.Flags().Changed("min-interval") {
		cfg.MinInterval = f.minInterval
	}
	if cmd.Flags().Changed("max-interval") {
		cfg.MaxInterval = f.maxInterval
	}
	if cmd.Flags().Changed("max-parallel") {
		cfg.MaxParallel = f.maxParallel
	}
	if cmd.Flags().Changed("churn-ratio") {
		cfg.ChurnRatio = f.churnRatio
	}
	if cmd.Flags().Changed("target-fill") {
		cfg.TargetFill = f.targetFill
	}
	if cmd.Flags().Changed("query-ratio") {
		cfg.QueryRatio = queryRatio
	}
	if cmd.Flags().Changed("lifecycle-ratio") {
		cfg.ResizeRatio = lifecycleRatio
	}
	return cfg
}

// finishPlacementChurn applies the teardown policy. Unless --no-cleanup is set,
// the run — whether it completed or was interrupted — is torn down by identity,
// followed by a leak check, both on a context.WithoutCancel of ctx so a
// first-signal interrupt does not kill the teardown it triggered. With
// --no-cleanup the resources are left in place and the cleanup hint is printed.
func finishPlacementChurn(ctx context.Context, cmd *cobra.Command, c placementexec.Cleaner, runID, recordPath string, created []resource.Resource, interrupted, noCleanup bool, concurrency int, opTimeout time.Duration) error {
	out := cmd.OutOrStdout()
	if noCleanup {
		reason := "churn complete"
		if interrupted {
			reason = "churn interrupted"
		}
		hint := "--run-id " + runID
		if recordPath != "" {
			hint = "--run " + recordPath
		}
		_, err := fmt.Fprintf(out, "%s; resources left in place — reclaim with: placement cleanup %s\n", reason, hint)
		return err
	}

	tctx := context.WithoutCancel(ctx)
	deleted, cleanupErr := placementexec.Cleanup(tctx, c, runID, created, concurrency, opTimeout)
	if _, err := fmt.Fprintf(out, "deleted %d resource(s) for run %s\n", deleted, runID); err != nil {
		slog.Warn("writing teardown count to output failed", "run", runID, "error", err)
	}
	if cleanupErr != nil {
		return fmt.Errorf("tearing down run %s: %w", runID, cleanupErr)
	}

	leaked, err := placementLeakCheck(tctx, c, runID, opTimeout)
	if err != nil {
		return err
	}
	if leaked > 0 {
		_, err = fmt.Fprintf(out, "leak check: %d run-named resource(s) still present after teardown\n", leaked)
	} else {
		_, err = fmt.Fprintf(out, "leak check: no run-named resources remain\n")
	}
	return err
}

// placementLeakCheck counts the providers, traits and resource classes that
// still carry the run's identity after teardown, each listing bounded by
// opTimeout per attempt. An allocation cannot outlive its provider, so the
// providers stand for it.
func placementLeakCheck(ctx context.Context, c placementexec.Cleaner, runID string, opTimeout time.Duration) (int, error) {
	var total int
	for _, kind := range []struct {
		name  string
		count func(context.Context) (int, error)
	}{
		{"providers", func(ctx context.Context) (int, error) {
			found, err := c.ListProvidersByRun(ctx, runID)
			return len(found), err
		}},
		{"traits", func(ctx context.Context) (int, error) {
			found, err := c.ListTraitsByRun(ctx, runID)
			return len(found), err
		}},
		{"resource classes", func(ctx context.Context) (int, error) {
			found, err := c.ListResourceClassesByRun(ctx, runID)
			return len(found), err
		}},
	} {
		if err := placementexec.WithRetry(ctx, opTimeout, func(ctx context.Context) error {
			n, err := kind.count(ctx)
			total += n
			return err
		}); err != nil {
			return total, fmt.Errorf("leak check listing %s: %w", kind.name, err)
		}
	}
	return total, nil
}
