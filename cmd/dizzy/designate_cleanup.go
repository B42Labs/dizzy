package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/B42Labs/dizzy/internal/config"
	"github.com/B42Labs/dizzy/internal/designate"
	designateexec "github.com/B42Labs/dizzy/internal/designate/executor"
	"github.com/B42Labs/dizzy/internal/metrics"
)

// newDesignateCleanupCmd builds "designate cleanup", which deletes every zone a
// run created, identified by its name and the run's stamp in its description, and
// waits until each is gone. Designate removes the recordsets of a zone with it.
// It is idempotent: a second run deletes nothing. The run is identified either by
// its record (--run) or directly by id (--run-id); exactly one is required, and
// the id alone finds every zone whatever suffix the run used. A record adds the
// ids of its zones, so one that lost its stamp is deleted as well.
func newDesignateCleanupCmd(opts *globalOptions) *cobra.Command {
	var (
		runPath string
		runID   string
	)

	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Delete all zones belonging to a run, with their recordsets, by identity",
		RunE: func(cmd *cobra.Command, args []string) error {
			id, rec, err := resolveRun(runPath, runID)
			if err != nil {
				return err
			}
			if err := requireService(rec, "designate"); err != nil {
				return err
			}

			// Stop cleanly on Ctrl-C / SIGTERM, like apply.
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			gc, err := config.NewDNSClient(ctx, opts.osCloud)
			if err != nil {
				return fmt.Errorf("creating dns client: %w", err)
			}
			collector := metrics.NewCollector()
			client := designate.New(gc, id, collector, designate.Options{})

			hb := startHeartbeat(ctx, "cleanup in progress", collectorSnapshot(collector, time.Now()))
			deleted, cleanupErr := designateexec.Cleanup(ctx, client, id, recordedFrom(rec), opts.concurrency, opts.timeout)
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
	flags.StringVar(&runPath, "run", "", "path to the run record (run-<id>.json) whose zones to delete")
	flags.StringVar(&runID, "run-id", "", "delete the zones of this run id directly, without a run record")

	return cmd
}
