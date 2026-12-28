package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/B42Labs/dizzy/internal/designate"
	designateplan "github.com/B42Labs/dizzy/internal/designate/plan"
)

// newDesignateCmd builds the "designate" command namespace and attaches its
// subcommands: generate, apply, chaos, monitor, status, report, and cleanup.
// report is the same service-agnostic builder the other namespaces use.
func newDesignateCmd(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "designate",
		Short: "Designate (DNS) zone and recordset propagation load and consistency commands",
	}

	cmd.AddCommand(
		newDesignateGenerateCmd(opts),
		newDesignateApplyCmd(opts),
		newDesignateChaosCmd(opts),
		newDesignateMonitorCmd(opts),
		newDesignateStatusCmd(opts),
		newReportCmd(opts),
		newDesignateCleanupCmd(opts),
	)

	return cmd
}

// registerDesignateNameserver wires --nameserver onto a command's flag set.
func registerDesignateNameserver(flags *pflag.FlagSet, nameservers *[]string) {
	flags.StringArrayVar(nameservers, "nameserver", nil, "ask this authoritative nameserver, host[:port], in the lookups instead of the ones Designate lists for a zone (repeatable; default port 53)")
}

// designateOptions turns the values of --nameserver into the options of the
// client. It logs a warning when p marks no recordset for a lookup, since the
// flag then has no effect.
func designateOptions(values []string, p *designateplan.Plan) (designate.Options, error) {
	nameservers, err := designate.ParseNameservers(values)
	if err != nil {
		return designate.Options{}, fmt.Errorf("--nameserver: %w", err)
	}
	if len(nameservers) > 0 && p.Lookups() == 0 {
		slog.Warn("--nameserver has no effect: the plan marks no recordset for a lookup")
	}
	return designate.Options{Nameservers: nameservers}, nil
}

// designatePrecheck runs check, PrecheckQuota or PrecheckLimits, for p with
// --timeout as its deadline, so a Designate that never answers cannot hold a
// command up before its first write.
func designatePrecheck(ctx context.Context, gc *gophercloud.ServiceClient, p *designateplan.Plan, timeout time.Duration, check func(context.Context, *gophercloud.ServiceClient, *designateplan.Plan) error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return check(ctx, gc, p)
}
