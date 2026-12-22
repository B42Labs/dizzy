package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/B42Labs/dizzy/internal/config"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/placement"
	"github.com/B42Labs/dizzy/internal/run"
)

// newPlacementStatusCmd builds "placement status", which loads a placement run
// record, authenticates against the cloud, and re-queries the live state of
// every resource class, trait, provider, and allocation the run created,
// printing a table of logical name, kind, id, and current state: a provider's
// generation, or "present" for the kinds that have none. A resource that no
// longer exists shows as "gone", and so does a consumer without allocations.
func newPlacementStatusCmd(opts *globalOptions) *cobra.Command {
	var runPath string

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Re-query the current state of a placement run's classes, traits, providers, and allocations",
		RunE: func(cmd *cobra.Command, args []string) error {
			rec, err := run.Load(runPath)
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
			client := placement.New(gc, rec.RunID, metrics.NewCollector(), placement.Options{})

			return writeStatusTable(ctx, cmd, client, rec.Created)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&runPath, "run", "", "path to the run record (run-<id>.json) to re-query (required)")
	// MarkFlagRequired only fails for an unknown flag; "run" was just added.
	_ = cmd.MarkFlagRequired("run")

	return cmd
}
