package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/B42Labs/dizzy/internal/config"
	"github.com/B42Labs/dizzy/internal/placement"
)

// newPlacementCmd builds the "placement" command namespace and attaches its
// subcommands: generate, apply, chaos, monitor, status, report, and cleanup.
// report is the same service-agnostic builder the other namespaces use.
func newPlacementCmd(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "placement",
		Short: "Placement resource provider, candidate query and allocation load commands",
		Long: "Placement resource provider, candidate query and allocation load commands.\n\n" +
			"Placement needs the admin role, or service where the cloud's policy grants it, and its objects are\n" +
			"global to the cloud: they belong to no project. Every provider dizzy creates is synthetic and, by\n" +
			"default, offers only resource classes of its own, so no server is ever scheduled onto one.",
	}

	cmd.AddCommand(
		newPlacementGenerateCmd(opts),
		newPlacementApplyCmd(opts),
		newPlacementChaosCmd(opts),
		newPlacementMonitorCmd(opts),
		newPlacementStatusCmd(opts),
		newReportCmd(opts),
		newPlacementCleanupCmd(opts),
	)

	return cmd
}

// registerPlacementPrivilege wires --privilege onto a command's flag set.
func registerPlacementPrivilege(flags *pflag.FlagSet, privilege *string) {
	flags.StringVar(privilege, "privilege", "auto", "privilege pre-check: auto (stop when the token may not list providers) or admin (warn and go on)")
}

// checkPlacementPrivilege refuses an unknown --privilege value.
func checkPlacementPrivilege(privilege string) error {
	if privilege != "auto" && privilege != "admin" {
		return fmt.Errorf("invalid --privilege %q: want auto or admin", privilege)
	}
	return nil
}

// connectPlacement authenticates and runs every check that must pass before the
// first write: that the cloud supports the pinned microversion, that the token
// may list providers, and that it names the project and user every claim
// carries, which it returns as Options. With privilege admin a failed listing is
// only a warning, since the executor stops at the first denied write; an
// interrupt during it still ends the command. Placement has no quota API, so
// there is no quota to check.
func connectPlacement(ctx context.Context, opts *globalOptions, privilege string) (*gophercloud.ServiceClient, placement.Options, error) {
	gc, err := config.NewPlacementClient(ctx, opts.osCloud)
	if err != nil {
		return nil, placement.Options{}, fmt.Errorf("creating placement client: %w", err)
	}
	bounded := func(check func(context.Context, *gophercloud.ServiceClient) error) error {
		ctx, cancel := context.WithTimeout(ctx, opts.timeout)
		defer cancel()
		return check(ctx, gc)
	}
	if err := bounded(placement.CheckMicroversion); err != nil {
		return nil, placement.Options{}, err
	}
	if err := bounded(placement.CheckPrivilege); err != nil {
		if privilege != "admin" || ctx.Err() != nil {
			return nil, placement.Options{}, err
		}
		slog.Warn("privilege pre-check failed; proceeding with the --privilege override", "override", privilege, "error", err)
	}
	o, err := placementOptions(gc)
	return gc, o, err
}

// placementLateHint returns the command to run once more when err, which ended a
// run, is a timeout, and "" otherwise. Placement completes a request its client
// gave up on, so a create can land after the teardown listed the providers.
func placementLateHint(err error, runID string) string {
	if !errors.Is(err, context.DeadlineExceeded) {
		return ""
	}
	return "; the request that timed out may still land; clean up again with: placement cleanup --run-id " + runID
}

// placementOptions reads the project and user of gc's token, which every claim
// names.
func placementOptions(gc *gophercloud.ServiceClient) (placement.Options, error) {
	projectID, userID, err := placement.IdentityFromAuth(gc)
	return placement.Options{ProjectID: projectID, UserID: userID}, err
}
