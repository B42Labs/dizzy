package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/B42Labs/dizzy/internal/config"
	"github.com/B42Labs/dizzy/internal/designate"
	designateexec "github.com/B42Labs/dizzy/internal/designate/executor"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/run"
	"github.com/B42Labs/dizzy/internal/telemetry"
)

// newDesignateApplyCmd builds "designate apply". With --dry-run it expands the
// scenario into a plan and prints a summary without making any API calls.
// Without --dry-run it authenticates, checks the project's Designate quotas,
// creates the plan's zones, creates their recordsets, sends the planned updates,
// waits after each stage until Designate reports the changes on its nameservers,
// and looks up the recordsets the plan marks. It then writes a run record and
// prints the collected timing metrics.
//
// Ctrl-C / SIGTERM cancels the run; an interrupted run is then torn down by
// identity (unless --keep-on-abort leaves it in place), with the record written
// first so a partial teardown stays reclaimable. A run that failed without a
// signal keeps its zones for inspection. A second signal aborts hard, leaving the
// record for a manual cleanup.
func newDesignateApplyCmd(opts *globalOptions) *cobra.Command {
	var (
		scenarioPath string
		dryRun       bool
		sets         []string
		keepOnAbort  bool
		nameservers  []string
	)

	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Create zones and recordsets, update recordsets, wait until the nameservers have them, and record a run",
		RunE: func(cmd *cobra.Command, args []string) error {
			_, p, err := buildDesignatePlanFromFlags(cmd, opts, scenarioPath, sets)
			if err != nil {
				return err
			}
			clientOpts, err := designateOptions(nameservers, p)
			if err != nil {
				return err
			}

			if dryRun {
				if _, err := fmt.Fprint(cmd.OutOrStdout(), p.Summary()); err != nil {
					return fmt.Errorf("writing summary: %w", err)
				}
				return nil
			}

			// Two-phase shutdown: the first Ctrl-C / SIGTERM cancels the run so
			// in-flight operations unwind instead of being killed, then the abort
			// epilogue below tears down what was created. Unregistering the handler
			// right after means a second signal takes the default disposition and
			// kills the process, so there is always a hard way out mid-teardown.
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
			// The pre-check runs before the collector exists and before any write, so
			// an oversized plan leaves nothing in the cloud and no run record.
			if err := designatePrecheck(ctx, gc, p, opts.timeout, designate.PrecheckQuota); err != nil {
				return err
			}

			collector := metrics.NewCollector()
			client := designate.New(gc, runID, collector, clientOpts)
			client.SetTelemetry(tel)

			slog.Info("applying plan", append(designatePlanAttrs(p), "run", runID, "concurrency", opts.concurrency)...)

			start := time.Now()
			hb := startHeartbeat(ctx, "apply in progress", collectorSnapshot(collector, start))
			res, applyErr := designateexec.Apply(ctx, client, p, opts.concurrency, opts.timeout)
			hb.stop()
			finished := time.Now()
			wall := finished.Sub(start)
			agg := collector.Aggregate(wall)

			// A one-shot apply is a single iteration: export the same per-iteration
			// summary metrics so ad-hoc and periodic runs share one schema.
			tel.RecordIteration(ctx, wall, applyErr == nil)
			tel.RecordIterationOperations(ctx, agg.Overall.Attempted, agg.Overall.Succeeded, agg.Overall.Failed)

			// Print metrics even on partial failure so the run is never silent. An
			// output that cannot be written must not cost the record or the teardown,
			// so its error is returned last.
			_, printErr := fmt.Fprint(cmd.OutOrStdout(), agg.Summary())

			rec := &run.Record{
				RunID:      runID,
				Service:    "designate",
				Scenario:   p.Scenario,
				Seed:       p.Seed,
				StartedAt:  start,
				FinishedAt: finished,
				Created:    res.Created,
				Metrics:    agg,
			}
			if applyErr != nil {
				rec.Error = applyErr.Error()
			}
			recordPath, werr := run.Write(".", rec)
			if werr != nil {
				slog.Error("writing run record failed; clean up by run id", "run", runID, "error", werr)
			} else if _, err := fmt.Fprintf(cmd.OutOrStdout(), "run record written to %s\n", recordPath); err != nil {
				printErr = err
			}
			if printErr != nil {
				slog.Warn("writing to output failed", "run", runID, "error", printErr)
			}

			switch {
			case runAborted(ctx, applyErr):
				return finishAbortedDesignateApply(ctx, cmd.OutOrStdout(), client, runID, recordPath, res.Created, keepOnAbort, applyErr, opts.concurrency, opts.timeout)
			case applyErr != nil:
				return fmt.Errorf("applying plan (run %s): %w", runID, applyErr)
			case werr != nil:
				return fmt.Errorf("apply succeeded but writing run record failed (run %s): %w", runID, werr)
			case printErr != nil:
				return fmt.Errorf("writing output (run %s): %w", runID, printErr)
			}

			slog.Info("apply complete", "run", runID, "created", len(res.Created), "wall", wall)
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&scenarioPath, "scenario", "", "path to the scenario YAML file (required)")
	flags.BoolVar(&dryRun, "dry-run", false, "validate the scenario and print the plan summary without making API calls")
	flags.StringArrayVar(&sets, "set", nil, "override a scenario value, e.g. --set zone_suffix=dizzy.example.org. (repeatable)")
	flags.BoolVar(&keepOnAbort, "keep-on-abort", false, "on interrupt, leave already-created zones in place and print the cleanup hint instead of tearing them down")
	registerDesignateNameserver(flags, &nameservers)
	// MarkFlagRequired only fails for an unknown flag; "scenario" was just added.
	_ = cmd.MarkFlagRequired("scenario")

	return cmd
}

// finishAbortedDesignateApply tears down what an interrupted designate apply
// created, or, with keepOnAbort, leaves it in place with the cleanup hint. The
// caller has written the record already, so a teardown that fails partway, or a
// second-signal hard abort during it, still leaves a record to clean up from;
// recordPath is empty when that write failed. The teardown runs on a
// context.WithoutCancel of ctx, since the signal has cancelled ctx, and Cleanup
// bounds every call by opTimeout. Every return is a non-nil error naming the run
// id, so the command exits non-zero.
func finishAbortedDesignateApply(ctx context.Context, out io.Writer, c designateexec.Cleaner, runID, recordPath string, created []resource.Resource, keepOnAbort bool, applyErr error, concurrency int, opTimeout time.Duration) error {
	hint := "--run-id " + runID
	if recordPath != "" {
		hint = "--run " + recordPath
	}

	if keepOnAbort {
		if _, err := fmt.Fprintf(out, "apply interrupted; resources left in place; reclaim with: designate cleanup %s\n", hint); err != nil {
			slog.Warn("writing interrupt hint to output failed", "run", runID, "error", err)
		}
		return fmt.Errorf("applying plan (run %s): %w", runID, applyErr)
	}

	deleted, cleanupErr := designateexec.Cleanup(context.WithoutCancel(ctx), c, runID, created, concurrency, opTimeout)
	if _, err := fmt.Fprintf(out, "deleted %d resource(s) for run %s\n", deleted, runID); err != nil {
		slog.Warn("writing teardown count to output failed", "run", runID, "error", err)
	}
	if cleanupErr != nil {
		return fmt.Errorf("applying plan (run %s): %w; teardown incomplete after deleting %d resource(s): %w; reclaim the rest with: designate cleanup %s", runID, applyErr, deleted, cleanupErr, hint)
	}
	return fmt.Errorf("applying plan (run %s): %w (interrupted; %d created resource(s) torn down)", runID, applyErr, deleted)
}
