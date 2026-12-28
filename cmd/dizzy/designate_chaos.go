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
	"github.com/B42Labs/dizzy/internal/chaos/designategraph"
	"github.com/B42Labs/dizzy/internal/config"
	"github.com/B42Labs/dizzy/internal/designate"
	designateexec "github.com/B42Labs/dizzy/internal/designate/executor"
	designatescenario "github.com/B42Labs/dizzy/internal/designate/scenario"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/run"
	"github.com/B42Labs/dizzy/internal/telemetry"
)

// newDesignateChaosCmd builds "designate chaos": a random churn/soak run that,
// for a configured duration or until it is stopped (--duration 0), continuously
// creates and deletes zones and recordsets, waits for each change to reach the
// nameservers, looks up the recordsets the plan marks, and occasionally updates a
// live recordset, bounded by the scenario as the spatial envelope. It
// authenticates, pre-checks the quotas against the whole plan, runs the churn,
// rewrites its run record every chaosCheckpointInterval while it runs, records
// the run, and, whether it completed or was interrupted, deletes its zones by
// identity and reports any leak unless --no-cleanup is set. A lookup that found a
// wrong answer or none makes it exit non-zero after that.
func newDesignateChaosCmd(opts *globalOptions) *cobra.Command {
	var (
		scenarioPath string
		sets         []string
		noCleanup    bool
		f            chaosFlags
		updateRatio  float64
		nameservers  []string
	)

	cmd := &cobra.Command{
		Use:   "chaos",
		Short: "Run continuous randomized zone/recordset churn with recordset updates within a scenario envelope",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, p, err := buildDesignatePlanFromFlags(cmd, opts, scenarioPath, sets)
			if err != nil {
				return err
			}
			clientOpts, err := designateOptions(nameservers, p)
			if err != nil {
				return err
			}

			cfg := mergeDesignateChaosConfig(cmd, opts, s, f, updateRatio)
			cfg.Classify = designategraph.Classify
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
				Cloud: opts.cloudName(), Scenario: p.Scenario, Service: "designate",
			})
			if err != nil {
				return fmt.Errorf("setting up telemetry: %w", err)
			}
			defer flushTelemetry(tel)

			runID, err := newRunID()
			if err != nil {
				return err
			}

			gc, err := config.NewDNSClient(ctx, opts.osCloud)
			if err != nil {
				return fmt.Errorf("creating dns client: %w", err)
			}
			// The plan is the envelope the churn never exceeds, so the pre-check sizes
			// all of it, before any write and before there is a record.
			if err := designatePrecheck(ctx, gc, p, opts.timeout, designate.PrecheckQuota); err != nil {
				return err
			}

			collector := metrics.NewCollector()
			client := designate.New(gc, runID, collector, clientOpts)
			client.SetTelemetry(tel)

			nodes, err := designategraph.Build(p, client, opts.timeout)
			if err != nil {
				return fmt.Errorf("building churn graph: %w", err)
			}

			slog.Info("starting churn run", append(designatePlanAttrs(p), "run", runID,
				"duration", chaosDurationLabel(cfg), "minInterval", cfg.MinInterval, "maxInterval", cfg.MaxInterval,
				"maxParallel", cfg.MaxParallel, "updateRatio", cfg.ResizeRatio, "concurrency", cfg.Concurrency)...)

			start := time.Now()
			// buildRecord builds the run record as of finished, for the
			// checkpoints written while the churn runs and for the final record.
			buildRecord := func(r *chaos.Result, finished time.Time) *run.Record {
				rec := &run.Record{
					RunID:      runID,
					Service:    "designate",
					Scenario:   p.Scenario,
					Seed:       p.Seed,
					StartedAt:  start,
					FinishedAt: finished,
					Created:    r.Created,
					Metrics:    collector.Aggregate(finished.Sub(start)),
					Chaos:      chaosStats(r),
				}
				if err := designateLookupError(runID, rec.Metrics); err != nil {
					rec.Error = err.Error()
				}
				return rec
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
			lookupErr := designateLookupError(runID, rec.Metrics)

			// A churn run is a single iteration: export the same per-iteration
			// summary metrics from the pre-teardown aggregate. An interrupted run and
			// one with a failed lookup count as a failed iteration.
			interrupted := chaosInterrupted(ctx, cfg)
			tel.RecordIteration(ctx, rec.Metrics.Wall, !interrupted && lookupErr == nil)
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
			if printErr != nil {
				printErr = fmt.Errorf("writing output (run %s): %w", runID, printErr)
			}

			finishErr := finishDesignateChurn(ctx, cmd, client, runID, recordPath, rec.Created, interrupted, noCleanup, lookupErr, opts.concurrency, opts.timeout)
			return errors.Join(finishErr, printErr)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&scenarioPath, "scenario", "", "path to the scenario YAML file (required)")
	flags.StringArrayVar(&sets, "set", nil, "override a scenario value, e.g. --set distribution.lookup_ratio=1 (repeatable)")
	flags.DurationVar(&f.duration, "duration", 0, "total wall-clock runtime of the churn; 0 runs until interrupted (required via flag or the scenario chaos block)")
	flags.DurationVar(&f.bucketWidth, "bucket-width", defaultChaosBucketWidth, "width of one time bucket in an unbounded run's time series, at least 1m")
	flags.DurationVar(&f.minInterval, "min-interval", defaultChaosMinInterval, "minimum random delay between scheduled actions")
	flags.DurationVar(&f.maxInterval, "max-interval", defaultChaosMaxInterval, "maximum random delay between scheduled actions")
	flags.IntVar(&f.maxParallel, "max-parallel", 0, "maximum concurrent in-flight churn operations (default: --concurrency)")
	flags.Float64Var(&f.churnRatio, "churn-ratio", defaultChaosChurnRatio, "create bias at steady state, between 0 and 1")
	flags.Float64Var(&f.targetFill, "target-fill", defaultChaosTargetFill, "fraction of the envelope to keep populated on average, between 0 and 1")
	flags.Float64Var(&updateRatio, "update-ratio", defaultChaosUpdateRatio, "probability per churn step of sending a live recordset its planned update, between 0 and 1")
	flags.BoolVar(&noCleanup, "no-cleanup", false, "leave the zones in place, at the end of the run or on interrupt, instead of deleting them by identity")
	registerDesignateNameserver(flags, &nameservers)
	// MarkFlagRequired only fails for an unknown flag; "scenario" was just added.
	_ = cmd.MarkFlagRequired("scenario")

	return cmd
}

// mergeDesignateChaosConfig builds the churn config from three layers, lowest
// precedence first: built-in defaults, the scenario's chaos block (each non-zero
// field), and the dedicated flags (each one explicitly set). A zero field in the
// chaos block falls back to the default; to set a field to zero use the flag,
// except update_ratio, a pointer whose explicit 0 switches the updates off while
// an omitted key falls back to the default. The update ratio maps onto the
// engine's mutate probability (chaos.Config.ResizeRatio).
func mergeDesignateChaosConfig(cmd *cobra.Command, opts *globalOptions, s designatescenario.Scenario, f chaosFlags, updateRatio float64) chaos.Config {
	cfg := chaos.Config{
		MinInterval: defaultChaosMinInterval,
		MaxInterval: defaultChaosMaxInterval,
		MaxParallel: opts.concurrency,
		ChurnRatio:  defaultChaosChurnRatio,
		TargetFill:  defaultChaosTargetFill,
		ResizeRatio: defaultChaosUpdateRatio,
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
		if c.UpdateRatio != nil {
			cfg.ResizeRatio = *c.UpdateRatio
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
	if cmd.Flags().Changed("update-ratio") {
		cfg.ResizeRatio = updateRatio
	}
	return cfg
}

// designateLookupError returns the error a churn run whose lookups failed exits
// with, or nil when none did. It sums the mismatch and no_answer entries of the
// run's error breakdown. A propagation_error or an API error does not fail the
// run, as in the other chaos commands.
func designateLookupError(runID string, agg metrics.Aggregate) error {
	var mismatches, silent int
	for _, e := range agg.Errors {
		switch e.Kind {
		case designate.ErrKindMismatch:
			mismatches += e.Count
		case designate.ErrKindNoAnswer:
			silent += e.Count
		}
	}
	if mismatches+silent == 0 {
		return nil
	}
	return fmt.Errorf("nameserver lookups failed (run %s): %d mismatch, %d no answer", runID, mismatches, silent)
}

// finishDesignateChurn applies the teardown policy. Unless --no-cleanup is set,
// the run, whether it completed or was interrupted, has its zones deleted by
// identity, followed by a leak check, both on a context.WithoutCancel of ctx so a
// first-signal interrupt does not kill the teardown it triggered. With
// --no-cleanup the zones are left in place and the cleanup hint is printed. On
// every path lookupErr is joined to the outcome, so the teardown always runs
// first, and a failed teardown and a failed lookup are both reported.
func finishDesignateChurn(ctx context.Context, cmd *cobra.Command, c designateexec.Cleaner, runID, recordPath string, created []resource.Resource, interrupted, noCleanup bool, lookupErr error, concurrency int, opTimeout time.Duration) (err error) {
	defer func() { err = errors.Join(err, lookupErr) }()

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
		_, err := fmt.Fprintf(out, "%s; resources left in place; reclaim with: designate cleanup %s\n", reason, hint)
		return err
	}

	tctx := context.WithoutCancel(ctx)
	deleted, cleanupErr := designateexec.Cleanup(tctx, c, runID, created, concurrency, opTimeout)
	if _, err := fmt.Fprintf(out, "deleted %d resource(s) for run %s\n", deleted, runID); err != nil {
		slog.Warn("writing teardown count to output failed", "run", runID, "error", err)
	}
	if cleanupErr != nil {
		return fmt.Errorf("tearing down run %s: %w", runID, cleanupErr)
	}

	leaked, err := designateLeakCheck(tctx, c, runID, opTimeout)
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

// designateLeakCheck counts the zones that still carry the run's identity after
// the teardown. A recordset cannot outlive its zone, so the zones stand for it.
// The teardown's context has no deadline, so opTimeout bounds each attempt: an
// API that never answers would hang the command otherwise.
func designateLeakCheck(ctx context.Context, c designateexec.Cleaner, runID string, opTimeout time.Duration) (int, error) {
	var leaked int
	err := designateexec.WithRetry(ctx, opTimeout, func(ctx context.Context) error {
		found, err := c.ListZonesByRun(ctx, runID)
		leaked = len(found)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("leak check listing zones: %w", err)
	}
	return leaked, nil
}
