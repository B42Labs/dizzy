package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/B42Labs/dizzy/internal/config"
	"github.com/B42Labs/dizzy/internal/designate"
	"github.com/B42Labs/dizzy/internal/designate/dnstest"
	designatescenario "github.com/B42Labs/dizzy/internal/designate/scenario"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/run"
)

// designateChaosArgs are the arguments of a churn that acts every few
// milliseconds.
func designateChaosArgs(t *testing.T, more ...string) []string {
	t.Helper()
	return append([]string{"chaos", "--scenario", writeScenario(t, sampleDesignateScenarioYAML), "--min-interval", "1ms", "--max-interval", "5ms"}, more...)
}

// designateTestClient is a client of runID on the tenant-ci cloud, as the
// commands build it.
func designateTestClient(t *testing.T, runID string) *designate.Client {
	t.Helper()
	gc, err := config.NewDNSClient(context.Background(), "tenant-ci")
	if err != nil {
		t.Fatalf("creating a dns client: %v", err)
	}
	return designate.New(gc, runID, metrics.NewCollector(), designate.Options{})
}

// TestDesignateChaosShippedProfilesReachCloud confirms each profile's chaos block
// is enough to start a churn, and that --duration 0 overrides its duration: both
// get as far as looking for the cloud.
func TestDesignateChaosShippedProfilesReachCloud(t *testing.T) {
	t.Setenv("OS_CLOUD", "")
	t.Setenv("OS_CLIENT_CONFIG_FILE", "/nonexistent/clouds.yaml")
	for _, name := range []string{"small", "medium", "large"} {
		path := shippedDesignateProfile(t, name)
		for _, args := range [][]string{nil, {"--duration", "0"}} {
			_, err := execRoot(t, append([]string{"designate", "chaos", "--scenario", path}, args...)...)
			wantError(t, err, "creating dns client")
		}
	}
}

// TestDesignateChaosMergeUpdateRatio proves the pointer-valued ratio merges
// correctly: an explicit 0 in the chaos block switches the updates off, an
// omitted key falls back to the default, and the flag overrides either.
func TestDesignateChaosMergeUpdateRatio(t *testing.T) {
	for _, tc := range []struct {
		name, block, flag string
		want              float64
	}{
		{"omitted", "", "", defaultChaosUpdateRatio},
		{"explicit zero", "  update_ratio: 0\n", "", 0},
		{"block", "  update_ratio: 0.9\n", "", 0.9},
		{"flag over block", "  update_ratio: 0\n", "0.7", 0.7},
		{"zero flag over block", "  update_ratio: 0.9\n", "0", 0},
		{"zero flag over default", "", "0", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := designatescenario.Parse([]byte(sampleDesignateScenarioYAML + "chaos:\n  duration: 1m\n" + tc.block))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			opts := &globalOptions{concurrency: 8}
			cmd := newDesignateChaosCmd(opts)
			if tc.flag != "" {
				if err := cmd.Flags().Set("update-ratio", tc.flag); err != nil {
					t.Fatalf("setting --update-ratio %s: %v", tc.flag, err)
				}
			}
			ratio, _ := cmd.Flags().GetFloat64("update-ratio")
			if got := mergeDesignateChaosConfig(cmd, opts, s, chaosFlags{}, ratio).ResizeRatio; got != tc.want {
				t.Errorf("merged update ratio = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDesignateChaosMergeDurationAndBucketWidth(t *testing.T) {
	for _, tc := range chaosModeCases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := designatescenario.Parse([]byte(sampleDesignateScenarioYAML + tc.block))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			opts := &globalOptions{concurrency: 8}
			cmd := newDesignateChaosCmd(opts)
			cfg := mergeDesignateChaosConfig(cmd, opts, s, setChaosFlags(t, cmd, tc.flags), 0)
			checkChaosMode(t, cfg, tc.wantUnbounded, tc.wantDuration, tc.wantWidth)
		})
	}
}

// TestDesignateChaosRun churns with lookups until the duration is over or a
// signal ends it, with and without teardown.
func TestDesignateChaosRun(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		interrupt bool
		want      string
	}{
		{"complete", []string{"--duration", "300ms"}, false, "leak check: no run-named resources remain"},
		{"interrupted", []string{"--duration", "0"}, true, "leak check: no run-named resources remain"},
		{"complete, kept", []string{"--duration", "300ms", "--no-cleanup"}, false, "churn complete; resources left in place; reclaim with: designate cleanup --run run-"},
		{"interrupted, kept", []string{"--duration", "1m", "--no-cleanup"}, true, "churn interrupted; resources left in place; reclaim with: designate cleanup --run run-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeDesignateCloud(t)
			dns := dnstest.New(t, f.answerDNS)
			t.Chdir(t.TempDir())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.interrupt {
				var (
					mu      sync.Mutex
					updates int
				)
				f.fault = func(r *http.Request) (int, string) {
					mu.Lock()
					defer mu.Unlock()
					if r.Method == http.MethodPut {
						if updates++; updates == 2 {
							cancel()
						}
					}
					return 0, ""
				}
			}

			out, err := execDesignate(ctx, t, designateChaosArgs(t, append(tc.args, "--set", "distribution.lookup_ratio=1", "--nameserver", dns.Addr())...)...)
			if err != nil {
				t.Fatalf("designate chaos: %v", err)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, out)
			}
			_, rec := onlyRecord(t)
			if rec.Service != "designate" || rec.Error != "" || rec.Incomplete || rec.Chaos == nil || rec.Chaos.Creates == 0 {
				t.Errorf("record: service %q, error %q, incomplete %t, chaos %+v; want a finished designate churn with creates", rec.Service, rec.Error, rec.Incomplete, rec.Chaos)
			}
			// A signal cuts the calls of a bounded run short, and only those.
			if n := rec.Metrics.Overall.Failed; n != 0 && tc.name != "interrupted, kept" {
				t.Errorf("%d operations failed, want none: %+v", n, rec.Metrics.Errors)
			}
			if len(dns.Queries()) == 0 || len(f.log("PUT ")) == 0 {
				t.Errorf("the churn sent %d queries and %d updates, want some of both", len(dns.Queries()), len(f.log("PUT ")))
			}
			if zones, _ := f.live(); slices.Contains(tc.args, "--no-cleanup") != (zones > 0) {
				t.Errorf("the cloud holds %d zones after %q", zones, tc.args)
			}
		})
	}
}

// TestDesignateChaosQuotaWritesNoRecord confirms a churn whose envelope does not
// fit the quota never starts.
func TestDesignateChaosQuotaWritesNoRecord(t *testing.T) {
	f := newFakeDesignateCloud(t)
	f.zoneQuota = 1
	t.Chdir(t.TempDir())
	_, err := execDesignate(context.Background(), t, designateChaosArgs(t, "--duration", "1m")...)
	wantError(t, err, "zones need 2, available 1 (limit 1, used 0)")
	if got := f.writes(); len(got) != 0 {
		t.Errorf("writes = %q, want none", got)
	}
	wantNoRecord(t)
}

// TestDesignateChaosCheckpoint confirms the record of a running churn is written
// before its end, that a failed lookup sets its error there and in the final
// record, and that the command then exits non-zero after its teardown.
func TestDesignateChaosCheckpoint(t *testing.T) {
	interval := chaosCheckpointInterval
	chaosCheckpointInterval = 5 * time.Millisecond
	t.Cleanup(func() { chaosCheckpointInterval = interval })
	f := newFakeDesignateCloud(t)
	dns := dnstest.New(t, func(q dnsmessage.Message, _ string) []dnsmessage.Message {
		return []dnsmessage.Message{dnstest.Reply(q)} // the zone is served without the record
	})
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		mu         sync.Mutex
		checkpoint *run.Record
	)
	f.fault = func(*http.Request) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		if paths, _ := filepath.Glob("run-*.json"); checkpoint == nil && len(paths) == 1 {
			if rec, err := run.Load(paths[0]); err == nil && rec.Error != "" {
				checkpoint = rec
				cancel()
			}
		}
		return 0, ""
	}
	_, err := execDesignate(ctx, t, designateChaosArgs(t, "--duration", "20s", "--timeout", "100ms",
		"--set", "distribution.lookup_ratio=1", "--nameserver", dns.Addr())...)

	mu.Lock()
	defer mu.Unlock()
	_, rec := onlyRecord(t)
	want := "nameserver lookups failed (run " + rec.RunID + "): "
	wantError(t, err, want, " mismatch, 0 no answer")
	if checkpoint == nil || !checkpoint.Incomplete || !strings.HasPrefix(checkpoint.Error, want) {
		t.Errorf("checkpoint = %+v, want an incomplete record with an error starting %q", checkpoint, want)
	}
	if rec.Incomplete || !strings.HasPrefix(rec.Error, want) {
		t.Errorf("record: incomplete %t, error %q; want a final one with an error starting %q", rec.Incomplete, rec.Error, want)
	}
	f.wantLive(0, 0)
}

// TestDesignateChaosBrokenOutput confirms a stdout that cannot be written costs
// neither the run record nor the teardown, and is reported beside a teardown
// that fails.
func TestDesignateChaosBrokenOutput(t *testing.T) {
	f := newFakeDesignateCloud(t)
	t.Chdir(t.TempDir())
	err := runDesignate(context.Background(), brokenOutput{}, designateChaosArgs(t, "--duration", "50ms")...)
	path, rec := onlyRecord(t)
	wantError(t, err, "writing output (run "+rec.RunID+")", errBrokenOutput.Error())
	f.wantLive(0, 0)

	t.Chdir(t.TempDir())
	f.fault = func(r *http.Request) (int, string) {
		if r.Method == http.MethodDelete && strings.Count(r.URL.Path, "/") == 2 {
			return http.StatusForbidden, `{}`
		}
		return 0, ""
	}
	err = runDesignate(context.Background(), brokenOutput{}, designateChaosArgs(t, "--duration", "200ms", "--churn-ratio", "1")...)
	wantError(t, err, "tearing down run ", "writing output (run ")
	if again, _ := onlyRecord(t); again == path {
		t.Errorf("both runs wrote %s", path)
	}
}

// TestDesignateLookupError confirms that only failed lookups fail a churn, and
// that the error counts both kinds.
func TestDesignateLookupError(t *testing.T) {
	count := func(kind string, n int) metrics.ErrorCount { return metrics.ErrorCount{Kind: kind, Count: n} }
	for _, tc := range []struct {
		name   string
		errors []metrics.ErrorCount
		want   string // empty for no error
	}{
		{"no errors", nil, ""},
		{"other errors", []metrics.ErrorCount{count(designate.ErrKindPropagation, 3), count("http_503", 2), count("canceled", 1)}, ""},
		{"mismatch", []metrics.ErrorCount{count(designate.ErrKindMismatch, 2), count("timeout", 1)}, "nameserver lookups failed (run a1b2c3d4): 2 mismatch, 0 no answer"},
		{"no answer", []metrics.ErrorCount{count(designate.ErrKindNoAnswer, 1)}, "nameserver lookups failed (run a1b2c3d4): 0 mismatch, 1 no answer"},
		{"both", []metrics.ErrorCount{count(designate.ErrKindNoAnswer, 4), count(designate.ErrKindMismatch, 3)}, "nameserver lookups failed (run a1b2c3d4): 3 mismatch, 4 no answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			if err := designateLookupError("a1b2c3d4", metrics.Aggregate{Errors: tc.errors}); err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Errorf("error = %q, want %q", got, tc.want)
			}
		})
	}
}

// finishTestDesignateChurn runs finishDesignateChurn for the run a1b2c3d4, which
// left one zone, on a context a signal has cancelled, and returns what it
// printed.
func finishTestDesignateChurn(t *testing.T, f *fakeDesignateCloud, recordPath string, noCleanup bool, lookupErr error) (string, error) {
	t.Helper()
	f.addRunZone("a1b2c3d4", "dizzy.test.")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	err := finishDesignateChurn(ctx, cmd, designateTestClient(t, "a1b2c3d4"), "a1b2c3d4", recordPath, nil, true, noCleanup, lookupErr, 2, time.Second)
	return out.String(), err
}

func TestFinishDesignateChurnTearsDown(t *testing.T) {
	f := newFakeDesignateCloud(t)
	out, err := finishTestDesignateChurn(t, f, "", false, nil)
	if want := "deleted 1 resource(s) for run a1b2c3d4\nleak check: no run-named resources remain\n"; err != nil || out != want {
		t.Errorf("finish (%v) printed %q, want %q", err, out, want)
	}
	f.wantLive(0, 0)
}

// TestFinishDesignateChurnReportsLeak confirms the leak check counts what the
// teardown missed: here a zone whose create lands behind it.
func TestFinishDesignateChurnReportsLeak(t *testing.T) {
	f := newFakeDesignateCloud(t)
	var once sync.Once
	f.fault = func(r *http.Request) (int, string) {
		if r.Method == http.MethodDelete {
			once.Do(func() {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.addZone("dizzy-a1b2c3d4-zone-0002.dizzy.test.", "dizzy:run=a1b2c3d4 dizzy:type=zone")
			})
		}
		return 0, ""
	}
	out, err := finishTestDesignateChurn(t, f, "", false, nil)
	if want := "deleted 1 resource(s) for run a1b2c3d4\nleak check: 1 run-named resource(s) still present after teardown\n"; err != nil || out != want {
		t.Errorf("finish (%v) printed %q, want %q", err, out, want)
	}
}

func TestFinishDesignateChurnTeardownError(t *testing.T) {
	f := newFakeDesignateCloud(t)
	f.fault = func(r *http.Request) (int, string) {
		if r.Method == http.MethodDelete {
			return http.StatusForbidden, `{}`
		}
		return 0, ""
	}
	lookupErr := errors.New("lookups broke")
	out, err := finishTestDesignateChurn(t, f, "", false, lookupErr)
	wantError(t, err, "tearing down run a1b2c3d4", "403")
	if !errors.Is(err, lookupErr) {
		t.Errorf("error = %v, want the lookup error joined", err)
	}
	if want := "deleted 0 resource(s) for run a1b2c3d4\n"; out != want {
		t.Errorf("printed %q, want %q", out, want)
	}
}

func TestFinishDesignateChurnNoCleanup(t *testing.T) {
	for recordPath, hint := range map[string]string{"run-a1b2c3d4.json": "--run run-a1b2c3d4.json", "": "--run-id a1b2c3d4"} {
		f := newFakeDesignateCloud(t)
		lookupErr := errors.New("lookups broke")
		out, err := finishTestDesignateChurn(t, f, recordPath, true, lookupErr)
		if want := "churn interrupted; resources left in place; reclaim with: designate cleanup " + hint + "\n"; out != want {
			t.Errorf("printed %q, want %q", out, want)
		}
		if !errors.Is(err, lookupErr) {
			t.Errorf("error = %v, want the lookup error", err)
		}
		f.wantLive(1, 0)
	}
}

// TestFinishDesignateChurnReturnsLookupError confirms a failed lookup ends the
// command with its error only after the teardown and the leak check.
func TestFinishDesignateChurnReturnsLookupError(t *testing.T) {
	f := newFakeDesignateCloud(t)
	lookupErr := errors.New("lookups broke")
	out, err := finishTestDesignateChurn(t, f, "", false, lookupErr)
	if !errors.Is(err, lookupErr) {
		t.Errorf("error = %v, want the lookup error", err)
	}
	if want := "deleted 1 resource(s) for run a1b2c3d4\nleak check: no run-named resources remain\n"; out != want {
		t.Errorf("printed %q, want %q", out, want)
	}
	f.wantLive(0, 0)
}

// TestDesignateLeakCheckIsBounded confirms a listing that never answers ends the
// leak check after the operation timeout, although its context has no deadline.
func TestDesignateLeakCheckIsBounded(t *testing.T) {
	f := newFakeDesignateCloud(t)
	f.fault = func(r *http.Request) (int, string) {
		<-r.Context().Done()
		return http.StatusServiceUnavailable, `{}`
	}
	client := designateTestClient(t, "a1b2c3d4")
	done := make(chan error, 1)
	go func() {
		_, err := designateLeakCheck(context.Background(), client, "a1b2c3d4", 50*time.Millisecond)
		done <- err
	}()
	select {
	case err := <-done:
		wantError(t, err, "leak check listing zones")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error = %v, want one that wraps context.DeadlineExceeded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the leak check did not end")
	}
}
