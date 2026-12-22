package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/B42Labs/dizzy/internal/barbican"
	barbicanexec "github.com/B42Labs/dizzy/internal/barbican/executor"
	barbicanplan "github.com/B42Labs/dizzy/internal/barbican/plan"
	"github.com/B42Labs/dizzy/internal/config"
	"github.com/B42Labs/dizzy/internal/mix"
	"github.com/B42Labs/dizzy/internal/resource"
)

// bindMixBarbican binds Barbican to the Gardener persona's lane l under cloud,
// the lane's effective cloud. It authenticates the key-manager client and
// creates a Barbican client under the lane identity that records into the
// persona's collector and exports through its telemetry. It wraps the lane's
// handles with extendBarbicanLane, every call bounded by --timeout. A
// cleanup-only lane needs no more.
//
// For a persona's lane it then refuses a persona without a TLS listener, runs
// the Barbican quota pre-check of the project against one secret per
// certificate, and leaves the client in in.certificates, where the Octavia
// binding finds the store for the certificates of its listeners. Barbican adds
// no node of its own. The engine's classifier gains Barbican's quota label, and
// one info line says how many certificates the lane stores and whether they get
// a read grant.
func bindMixBarbican(ctx context.Context, opts *globalOptions, in *mixLaneInput, cloud string, l *mix.Lane) error {
	kv, err := config.NewKeyManagerClient(ctx, cloud)
	if err != nil {
		return fmt.Errorf("creating key-manager client: %w", err)
	}
	client := newBarbicanClient(kv, in.runID, l.Collector, opts.timeout)
	client.SetTelemetry(l.Telemetry)
	extendBarbicanLane(l, barbicanTimeoutCleaner{client, opts.timeout}, client.Observe, in.runID, opts.concurrency)
	if in.persona == nil {
		return nil
	}

	f := in.persona.Octavia
	if f == nil || len(f.Certificates()) == 0 {
		return errors.New("the persona's plan has no TLS listener")
	}
	certificates := len(f.Certificates())
	if err := barbican.PrecheckQuota(ctx, kv, &barbicanplan.Plan{Secrets: make([]barbicanplan.Secret, certificates)}); err != nil {
		return err
	}
	in.certificates = client
	l.Config.Classify = mixBarbicanClassify(l.Config.Classify)

	slog.Info("opt-in service bound", "service", "barbican", "persona", l.Name, "run", l.RunID,
		"certificates", certificates, "grant", f.ServiceUser != "")
	return nil
}

// extendBarbicanLane wraps the cleanup, leak-check and observe handles of the
// lane l with the secrets of the run runID that c discovers and deletes and
// observe re-queries.
//
// Cleanup deletes the run's secrets, discovered and recorded, through
// barbicanexec.Cleanup, up to concurrency at once, and then runs the previous
// Cleanup whatever the first stage returned; the count is the sum of both
// stages and both errors show, joined. The Octavia binding wraps these handles
// in turn, so the load balancers are gone before a certificate they read is
// deleted.
//
// Leaked adds the secrets still carrying the run's identity to the previous
// count. A failing listing returns its error without the previous leak check;
// otherwise the previous Leaked's error comes back unchanged. Observe sends
// secrets to observe and every other kind to the previous Observe.
func extendBarbicanLane(l *mix.Lane, c barbicanexec.Cleaner, observe func(ctx context.Context, r resource.Resource) (string, bool, error), runID string, concurrency int) {
	cleanup, leaked, prevObserve := l.Cleanup, l.Leaked, l.Observe
	l.Cleanup = func(ctx context.Context, recorded []resource.Resource) (int, error) {
		secrets, secretErr := barbicanexec.Cleanup(ctx, c, runID, recorded, concurrency)
		rest, err := cleanup(ctx, recorded)
		return secrets + rest, errors.Join(secretErr, err)
	}
	l.Leaked = func(ctx context.Context) (int, error) {
		found, err := barbicanLeakCheck(ctx, c, runID)
		if err != nil {
			return found, err
		}
		n, err := leaked(ctx)
		return found + n, err
	}
	l.Observe = func(ctx context.Context, r resource.Resource) (string, bool, error) {
		if r.Kind == barbican.KindSecret {
			return observe(ctx, r)
		}
		return prevObserve(ctx, r)
	}
}

// mixBarbicanClassify returns a classifier for a lane that stores certificates:
// it labels a Barbican quota rejection quota and leaves every other error to
// next, the lane's classifier so far.
func mixBarbicanClassify(next func(error) string) func(error) string {
	return func(err error) string {
		if errors.Is(err, barbican.ErrQuota) {
			return "quota"
		}
		return next(err)
	}
}
