package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/B42Labs/dizzy/internal/config"
	"github.com/B42Labs/dizzy/internal/designate"
	designateplan "github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/run"
)

// newDesignateStatusCmd builds "designate status", which loads a designate run
// record, authenticates against the cloud, and re-queries the live state of every
// zone and recordset the run created, printing a table of logical name, kind, id,
// and current state. A resource that no longer exists shows as "gone". A
// recordset is read below its zone, whose id the record's zone entries supply.
func newDesignateStatusCmd(opts *globalOptions) *cobra.Command {
	var runPath string

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Re-query the current state of a designate run's zones and recordsets",
		RunE: func(cmd *cobra.Command, args []string) error {
			rec, err := run.Load(runPath)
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
			client := designate.New(gc, rec.RunID, metrics.NewCollector(), designate.Options{})

			return writeStatusTable(ctx, cmd, designateObserver{c: client, zoneIDs: recordedZoneIDs(rec.Created)}, rec.Created)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&runPath, "run", "", "path to the run record (run-<id>.json) to re-query (required)")
	// MarkFlagRequired only fails for an unknown flag; "run" was just added.
	_ = cmd.MarkFlagRequired("run")

	return cmd
}

// designateObserver is the observer the designate status table drives. Designate
// reads a recordset below its zone, and the run record does not store a
// recordset's zone, so the observer recovers it from the recordset's logical name
// (<zone>-rs-<nnnn>, designateplan.RecordsetZone) and looks its id up in zoneIDs,
// the record's zone entries by logical name.
type designateObserver struct {
	c       *designate.Client
	zoneIDs map[string]string
}

// Observe reports r's live state. A recordset whose zone the record lacks returns
// an error without a request, which the status table renders as state "error".
func (o designateObserver) Observe(ctx context.Context, r resource.Resource) (string, bool, error) {
	if r.Kind != designate.KindRecordset {
		return o.c.Observe(ctx, r)
	}
	zone, ok := designateplan.RecordsetZone(r.Logical)
	if !ok {
		return "", false, fmt.Errorf("recordset %q: its logical name names no zone", r.Logical)
	}
	zoneID, ok := o.zoneIDs[zone]
	if !ok {
		return "", false, fmt.Errorf("recordset %q: its zone %q is not in the run record", r.Logical, zone)
	}
	return o.c.ObserveRecordset(ctx, r, zoneID)
}

// recordedZoneIDs maps the logical name of every zone in created to its cloud id,
// the lookup designateObserver resolves a recordset's zone through.
func recordedZoneIDs(created []resource.Resource) map[string]string {
	ids := make(map[string]string)
	for _, r := range created {
		if r.Kind == designate.KindZone {
			ids[r.Logical] = r.ID
		}
	}
	return ids
}
