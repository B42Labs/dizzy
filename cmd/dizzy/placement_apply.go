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

	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/placement"
	placementexec "github.com/B42Labs/dizzy/internal/placement/executor"
	placementplan "github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/run"
	"github.com/B42Labs/dizzy/internal/telemetry"
)

// newPlacementApplyCmd builds "placement apply". With --dry-run it expands the
// scenario into a plan and prints a summary without making any API calls.
// Without --dry-run it authenticates, runs the pre-checks (connectPlacement),
// creates the plan's classes, traits, providers with their inventories, runs its
// candidate queries, claims its allocations, updates the inventories it marks,
// writes a run record and prints the collected timing metrics.
//
// A write that lost every attempt to a generation conflict is logged and does
// not fail the run. A run that does fail, or that Ctrl-C / SIGTERM interrupts,
// writes its record and is torn down by identity, unless --keep-on-abort leaves
// it in place. The other services keep a failed apply for inspection; a failed
// one here would leave objects behind that belong to no project, so nobody else
// can tell whose they are. A second signal aborts hard, leaving the record for a
// manual cleanup.
func newPlacementApplyCmd(opts *globalOptions) *cobra.Command {
	var (
		scenarioPath    string
		dryRun          bool
		sets            []string
		keepOnAbort     bool
		privilege       string
		resourceClasses string
	)

	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Create providers with inventories, query candidates, claim allocations, update inventories, and record a run",
		RunE: func(cmd *cobra.Command, args []string) error {
			_, p, err := buildPlacementPlanFromFlags(cmd, opts, scenarioPath, sets)
			if err != nil {
				return err
			}
			if err := checkPlacementPrivilege(privilege); err != nil {
				return err
			}
			classes, err := placementClasses(resourceClasses, p)
			if err != nil {
				return err
			}

			if dryRun {
				if _, err := fmt.Fprint(cmd.OutOrStdout(), p.Summary()); err != nil {
					return fmt.Errorf("writing summary: %w", err)
				}
				return nil
			}

			// Two-phase shutdown: the first Ctrl-C / SIGTERM cancels the run so no
			// new operation starts and those under way finish, then the epilogue below
			// tears down what was created. Unregistering the handler right after means
			// a second signal takes the default disposition and kills the process.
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

			// The pre-checks run before the collector exists and before any write, so
			// a refused run leaves nothing in the cloud and no run record.
			gc, clientOpts, err := connectPlacement(ctx, opts, privilege)
			if err != nil {
				return err
			}
			clientOpts.Classes = classes
			if classes != nil {
				slog.Warn("standard resource classes: Nova can schedule real servers onto this run's providers until cleanup; use only on a lab cloud", "run", runID)
			}

			collector := metrics.NewCollector()
			client := placement.New(gc, runID, collector, clientOpts)
			client.SetTelemetry(tel)

			slog.Info("applying plan", append(placementPlanAttrs(p), "run", runID, "concurrency", opts.concurrency)...)

			start := time.Now()
			hb := startHeartbeat(ctx, "apply in progress", collectorSnapshot(collector, start))
			res, applyErr := placementexec.Apply(ctx, client, p, opts.concurrency, opts.timeout)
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
			if printErr != nil {
				slog.Warn("writing metrics to output failed", "run", runID, "error", printErr)
			}

			rec := &run.Record{
				RunID:      runID,
				Service:    "placement",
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
			recordPath, werr := writeAbortedRunRecord(cmd.OutOrStdout(), rec)

			if applyErr != nil {
				return finishFailedPlacementApply(ctx, cmd.OutOrStdout(), client, runID, recordPath, res.Created, keepOnAbort, applyErr, opts.concurrency, opts.timeout)
			}
			if werr != nil {
				return fmt.Errorf("apply succeeded but writing run record failed (run %s): %w", runID, werr)
			}
			if printErr != nil {
				return fmt.Errorf("writing metrics (run %s): %w", runID, printErr)
			}

			slog.Info("apply complete", "run", runID, "created", len(res.Created), "wall", wall)
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&scenarioPath, "scenario", "", "path to the scenario YAML file (required)")
	flags.BoolVar(&dryRun, "dry-run", false, "validate the scenario and print the plan summary without making API calls")
	flags.StringArrayVar(&sets, "set", nil, "override a scenario value, e.g. --set resources.providers=20 (repeatable)")
	flags.BoolVar(&keepOnAbort, "keep-on-abort", false, "when the apply fails or is interrupted, leave already-created resources in place and print the cleanup hint instead of tearing them down")
	flags.StringVar(&resourceClasses, "resource-classes", "custom", "classes of the inventories: custom (dizzy's own, which no server asks for) or standard (VCPU, MEMORY_MB, DISK_GB; Nova can then schedule real servers onto the providers, so use it only on a lab cloud)")
	registerPlacementPrivilege(flags, &privilege)
	// MarkFlagRequired only fails for an unknown flag; "scenario" was just added.
	_ = cmd.MarkFlagRequired("scenario")

	return cmd
}

// standardPlacementClasses are the classes --resource-classes standard gives a
// plan's classes, in plan order: the ones a Nova flavor asks for.
var standardPlacementClasses = []string{"VCPU", "MEMORY_MB", "DISK_GB"}

// placementClasses returns the class mapping --resource-classes selects: nil for
// custom, or each logical class of p to a standard one. It refuses an unknown
// value and a plan with more classes than there are standard ones to map.
func placementClasses(value string, p *placementplan.Plan) (map[string]string, error) {
	switch value {
	case "custom":
		return nil, nil
	case "standard":
	default:
		return nil, fmt.Errorf("invalid --resource-classes %q: want custom or standard", value)
	}
	if n, most := len(p.ResourceClasses), len(standardPlacementClasses); n > most {
		return nil, fmt.Errorf("--resource-classes standard maps at most %d resource classes, the plan has %d; use --set resources.resource_classes=%d", most, n, most)
	}
	classes := make(map[string]string, len(p.ResourceClasses))
	for i, rc := range p.ResourceClasses {
		classes[rc.Name] = standardPlacementClasses[i]
	}
	return classes, nil
}

// finishFailedPlacementApply tears down what an interrupted or failed placement
// apply created, or, with keepOnAbort, leaves it in place with the cleanup hint.
// The caller has written the record already, so a teardown that fails partway,
// or a second-signal hard abort during it, still leaves a record to clean up
// from; recordPath is empty when that write failed. The teardown runs on a
// context.WithoutCancel of ctx, since a signal has cancelled ctx. Every return
// is a non-nil error naming the run id, so the command exits non-zero.
func finishFailedPlacementApply(ctx context.Context, out io.Writer, c placementexec.Cleaner, runID, recordPath string, created []resource.Resource, keepOnAbort bool, applyErr error, concurrency int, opTimeout time.Duration) error {
	hint := "--run-id " + runID
	if recordPath != "" {
		hint = "--run " + recordPath
	}
	reason := "failed"
	if runAborted(ctx, applyErr) {
		reason = "interrupted"
	}

	if keepOnAbort {
		if _, err := fmt.Fprintf(out, "apply %s; resources left in place; reclaim with: placement cleanup %s\n", reason, hint); err != nil {
			slog.Warn("writing cleanup hint to output failed", "run", runID, "error", err)
		}
		return fmt.Errorf("applying plan (run %s): %w", runID, applyErr)
	}

	deleted, cleanupErr := placementexec.Cleanup(context.WithoutCancel(ctx), c, runID, created, concurrency, opTimeout)
	if _, err := fmt.Fprintf(out, "deleted %d resource(s) for run %s\n", deleted, runID); err != nil {
		slog.Warn("writing teardown count to output failed", "run", runID, "error", err)
	}
	if cleanupErr != nil {
		return fmt.Errorf("applying plan (run %s): %w; teardown incomplete after deleting %d resource(s): %w; reclaim the rest with: placement cleanup %s", runID, applyErr, deleted, cleanupErr, hint)
	}
	return fmt.Errorf("applying plan (run %s): %w (%s; %d created resource(s) torn down%s)", runID, applyErr, reason, deleted, placementLateHint(applyErr, runID))
}
