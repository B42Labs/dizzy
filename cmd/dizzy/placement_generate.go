package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/spf13/cobra"

	placementplan "github.com/B42Labs/dizzy/internal/placement/plan"
	placementscenario "github.com/B42Labs/dizzy/internal/placement/scenario"
)

// newPlacementGenerateCmd builds "placement generate", which expands a Placement
// scenario into a plan and writes it as JSON to a file or stdout. It never
// touches the API.
func newPlacementGenerateCmd(opts *globalOptions) *cobra.Command {
	var (
		scenarioPath string
		outPath      string
		sets         []string
	)

	cmd := &cobra.Command{
		Use:   "generate",
		Short: "Expand a Placement scenario into a plan and dump it (never touches the API)",
		RunE: func(cmd *cobra.Command, args []string) error {
			_, p, err := buildPlacementPlanFromFlags(cmd, opts, scenarioPath, sets)
			if err != nil {
				return err
			}

			data, err := json.MarshalIndent(p, "", "  ")
			if err != nil {
				return fmt.Errorf("encoding plan: %w", err)
			}
			data = append(data, '\n')

			dest, err := writePlanOutput(cmd, outPath, data)
			if err != nil {
				return err
			}

			slog.Info("generated plan", append(placementPlanAttrs(p), "seed", p.Seed, "destination", dest)...)
			return nil
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&scenarioPath, "scenario", "", "path to the scenario YAML file (required)")
	flags.StringVar(&outPath, "out", "", "write the plan to this file instead of stdout")
	flags.StringArrayVar(&sets, "set", nil, "override a scenario value, e.g. --set resources.providers=20 (repeatable)")
	// MarkFlagRequired only fails for an unknown flag; "scenario" was just added.
	_ = cmd.MarkFlagRequired("scenario")

	return cmd
}

// placementPlanAttrs are the log attributes that say what a plan holds.
func placementPlanAttrs(p *placementplan.Plan) []any {
	return []any{
		"scenario", p.Scenario, "classes", len(p.ResourceClasses), "traits", len(p.Traits),
		"providers", len(p.Providers), "queries", len(p.Queries), "allocations", len(p.Allocations),
	}
}

// buildPlacementPlanFromFlags loads the Placement scenario file, applies the
// --set overrides and the global --seed override, and expands it into a plan. It
// returns the scenario too, whose chaos block the chaos command merges into the
// churn config. It makes no API calls.
func buildPlacementPlanFromFlags(cmd *cobra.Command, opts *globalOptions, scenarioPath string, sets []string) (placementscenario.Scenario, *placementplan.Plan, error) {
	data, err := os.ReadFile(scenarioPath)
	if err != nil {
		return placementscenario.Scenario{}, nil, fmt.Errorf("reading scenario: %w", err)
	}

	s, err := placementscenario.Parse(data)
	if err != nil {
		return placementscenario.Scenario{}, nil, err
	}

	for _, set := range sets {
		key, value, ok := strings.Cut(set, "=")
		if !ok {
			return placementscenario.Scenario{}, nil, fmt.Errorf("invalid --set %q: want key=value", set)
		}
		if err := s.Set(key, value); err != nil {
			return placementscenario.Scenario{}, nil, err
		}
	}

	// The global --seed flag, when explicitly set, overrides the scenario seed.
	if cmd.Flags().Changed("seed") {
		s.Seed = opts.seed
	}

	p, err := s.Generate()
	if err != nil {
		return placementscenario.Scenario{}, nil, err
	}
	return s, p, nil
}
