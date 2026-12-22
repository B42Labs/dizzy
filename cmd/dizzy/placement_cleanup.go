package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/B42Labs/dizzy/internal/config"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/placement"
	placementexec "github.com/B42Labs/dizzy/internal/placement/executor"
)

// newPlacementCleanupCmd builds "placement cleanup", which deletes every
// allocation, provider, trait, and resource class a run created, in that order,
// identified strictly by the run's identity. It is idempotent: a second run
// deletes nothing. The run is identified either by its record (--run) or
// directly by id (--run-id); exactly one is required, and either reaches
// everything, since the UUIDs and names of a run follow from its id. A record
// only saves the reads that find the allocations.
func newPlacementCleanupCmd(opts *globalOptions) *cobra.Command {
	var (
		runPath string
		runID   string
	)

	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Delete all allocations, providers, traits, and resource classes belonging to a run, by identity",
		RunE: func(cmd *cobra.Command, args []string) error {
			id, rec, err := resolveRun(runPath, runID)
			if err != nil {
				return err
			}
			if err := requireService(rec, "placement"); err != nil {
				return err
			}

			// Stop cleanly on Ctrl-C / SIGTERM, like apply.
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			gc, err := config.NewPlacementClient(ctx, opts.osCloud)
			if err != nil {
				return fmt.Errorf("creating placement client: %w", err)
			}
			collector := metrics.NewCollector()
			client := placement.New(gc, id, collector, placement.Options{})

			hb := startHeartbeat(ctx, "cleanup in progress", collectorSnapshot(collector, time.Now()))
			deleted, cleanupErr := placementexec.Cleanup(ctx, client, id, recordedFrom(rec), opts.concurrency, opts.timeout)
			hb.stop()
			// Report progress even on partial failure so an interrupted sweep is
			// never silent about what it already removed.
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "deleted %d resource(s) for run %s\n", deleted, id); err != nil {
				return fmt.Errorf("writing output: %w", err)
			}
			if cleanupErr != nil {
				return fmt.Errorf("cleaning up run %s: %w", id, cleanupErr)
			}
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&runPath, "run", "", "path to the run record (run-<id>.json) whose allocations, providers, traits, and resource classes to delete")
	flags.StringVar(&runID, "run-id", "", "delete the allocations, providers, traits, and resource classes of this run id directly, without a run record")

	return cmd
}
