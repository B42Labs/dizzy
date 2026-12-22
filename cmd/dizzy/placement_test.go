package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/placement"
	placementplan "github.com/B42Labs/dizzy/internal/placement/plan"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/run"
	"github.com/B42Labs/dizzy/scenarios"
)

// samplePlacementScenarioYAML is a small but complete Placement scenario used by
// the placement command tests: every provider sits in a two-level tree and has
// both classes, so there are always parents, updates and claims to exercise.
const samplePlacementScenarioYAML = `
name: cli
seed: 5
resources:
  resource_classes: 2
  traits:           2
  providers:        4
  allocations:      3
  queries:          2
distribution:
  children_per_provider:    { min: 1, max: 1 }
  tree_depth:               { min: 2, max: 2 }
  inventories_per_provider: { min: 2, max: 2 }
  inventory_total:          { min: 32, max: 64 }
  traits_per_provider:      { min: 1, max: 1 }
  resources_per_query:      { min: 1, max: 2 }
  claims_per_allocation:    { min: 1, max: 2 }
  amount_per_claim:         { min: 1, max: 4 }
  required_trait_ratio:     1
  inventory_update_ratio:   1
`

// samplePlacementObjects is what an apply of samplePlacementScenarioYAML
// records: its classes, traits, providers and allocations.
const samplePlacementObjects = 2 + 2 + 4 + 3

// placementObject is one row of a fakePlacementCloud: a provider when parent,
// generation and aggregate matter, or a consumer with its type and the providers
// it claims.
type placementObject struct {
	name, parent string
	generation   int
	aggregates   []string
	consumerType string
	providers    []string
}

// fakePlacementCloud is a Keystone and a Placement that keeps what it is told in
// memory and refuses what Placement refuses: a delete of a provider with
// children or allocations, and a claim without its project and user. It logs every request to Placement as
// "<method> <path>", with the query appended when there is one. fault, when set,
// sees each of them first; a status other than 0 is the answer.
type fakePlacementCloud struct {
	t          *testing.T
	maxVersion string
	token      string // the token body without its catalog

	mu        sync.Mutex
	fault     func(r *http.Request) int
	requests  []string
	providers map[string]*placementObject
	consumers map[string]*placementObject
	names     map[string]bool // paths of the custom classes and traits
}

// newFakePlacementCloud starts a fakePlacementCloud of microversion 1.39 and
// makes it the tenant-ci cloud of the test.
func newFakePlacementCloud(t *testing.T) *fakePlacementCloud {
	t.Helper()
	f := &fakePlacementCloud{
		t: t, maxVersion: "1.39", token: `"project":{"id":"pid"},"user":{"id":"uid","name":"u"}`,
		providers: map[string]*placementObject{}, consumers: map[string]*placementObject{}, names: map[string]bool{},
	}
	mux := http.NewServeMux()
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	mux.HandleFunc("POST /v3/auth/tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Subject-Token", "tok")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"token":{"expires_at":"2030-01-01T00:00:00Z",%s,"catalog":[{"type":"placement","endpoints":[{"interface":"public","region":"RegionOne","url":%q}]}]}}`,
			f.token, ts.URL+"/placement/")
	})
	mux.Handle("/placement/", http.StripPrefix("/placement", http.HandlerFunc(f.serve)))
	tenantClouds(t, ts.URL+"/v3")
	return f
}

// serve logs one request and answers it, from fault or from the state.
func (f *fakePlacementCloud) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := r.Method + " " + r.URL.Path
	if r.URL.RawQuery != "" {
		line += "?" + r.URL.RawQuery
	}
	f.requests = append(f.requests, line)
	w.Header().Set("Content-Type", "application/json")
	if f.fault != nil {
		if status := f.fault(r); status != 0 {
			w.WriteHeader(status)
			return
		}
	}
	status, body := f.answer(r)
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

// answer applies one request to the state. The caller holds f.mu.
func (f *fakePlacementCloud) answer(r *http.Request) (status int, body any) {
	type obj = map[string]any
	var in struct {
		Name         string
		UUID         string
		Parent       string `json:"parent_provider_uuid"`
		Aggregates   []string
		ConsumerType string `json:"consumer_type"`
		ProjectID    string `json:"project_id"`
		UserID       string `json:"user_id"`
		Allocations  map[string]any
	}
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		if data, _ := io.ReadAll(r.Body); len(data) > 0 {
			if err := json.Unmarshal(data, &in); err != nil {
				f.t.Errorf("%s %s sent no JSON: %v", r.Method, r.URL.Path, err)
			}
		}
	}
	show := func(id string) obj {
		p := f.providers[id]
		o := obj{"uuid": id, "name": p.name, "generation": p.generation}
		if p.parent != "" {
			o["parent_provider_uuid"] = p.parent
		}
		return o
	}

	path := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case path[0] == "":
		return 200, obj{"versions": []obj{{"id": "v1.0", "status": "CURRENT", "min_version": "1.0", "max_version": f.maxVersion}}}

	case path[0] == "allocation_candidates":
		return 200, obj{"allocation_requests": []obj{}, "provider_summaries": obj{}}

	case (path[0] == "traits" || path[0] == "resource_classes") && len(path) == 1:
		if path[0] == "traits" {
			names := []string{"HW_CPU_X86_VMX"}
			for name := range f.names {
				if trait, ok := strings.CutPrefix(name, "/traits/"); ok {
					names = append(names, trait)
				}
			}
			return 200, obj{"traits": names}
		}
		classes := []obj{{"name": "VCPU"}}
		for name := range f.names {
			if class, ok := strings.CutPrefix(name, "/resource_classes/"); ok {
				classes = append(classes, obj{"name": class})
			}
		}
		return 200, obj{"resource_classes": classes}

	case path[0] == "traits" || path[0] == "resource_classes":
		switch {
		case r.Method == http.MethodPut:
			f.names[r.URL.Path] = true
			return 201, nil
		case !f.names[r.URL.Path]:
			return 404, nil
		case r.Method == http.MethodDelete:
			delete(f.names, r.URL.Path)
			return 204, nil
		case path[0] == "traits":
			return 204, nil
		}
		return 200, obj{"name": path[1]}

	case path[0] == "allocations":
		c := f.consumers[path[1]]
		switch {
		case r.Method == http.MethodPut && (in.ProjectID != "pid" || in.UserID != "uid"):
			return 400, nil
		case r.Method == http.MethodPut:
			f.consumers[path[1]] = &placementObject{consumerType: in.ConsumerType, providers: slices.Collect(maps.Keys(in.Allocations))}
			return 204, nil
		case r.Method == http.MethodDelete && c == nil:
			return 404, nil
		case r.Method == http.MethodDelete:
			delete(f.consumers, path[1])
			return 204, nil
		case c == nil:
			return 200, obj{"allocations": obj{}}
		}
		held := obj{}
		for _, id := range c.providers {
			held[id] = obj{"generation": 1, "resources": obj{"VCPU": 1}}
		}
		return 200, obj{"allocations": held, "consumer_generation": 1, "consumer_type": c.consumerType, "project_id": "pid", "user_id": "uid"}

	case len(path) == 1 && r.Method == http.MethodPost:
		f.providers[in.UUID] = &placementObject{name: in.Name, parent: in.Parent}
		return 200, show(in.UUID)

	case len(path) == 1:
		list := []obj{}
		for id, p := range f.providers {
			q := r.URL.Query()
			if (q.Has("name") && q.Get("name") != p.name) || (q.Has("member_of") && !slices.Contains(p.aggregates, q.Get("member_of"))) {
				continue
			}
			list = append(list, show(id))
		}
		return 200, obj{"resource_providers": list}
	}

	id := path[1]
	p := f.providers[id]
	if p == nil {
		return 404, nil
	}
	holders := obj{}
	for consumer, c := range f.consumers {
		if slices.Contains(c.providers, id) {
			holders[consumer] = obj{"resources": obj{"VCPU": 1}}
		}
	}
	switch {
	case r.Method == http.MethodGet && len(path) == 2:
		return 200, show(id)
	case r.Method == http.MethodGet:
		return 200, obj{"allocations": holders, "resource_provider_generation": p.generation}
	case r.Method == http.MethodDelete:
		for _, other := range f.providers {
			if other.parent == id || len(holders) > 0 {
				return 409, nil
			}
		}
		delete(f.providers, id)
		return 204, nil
	}
	p.generation++
	if path[2] == "aggregates" {
		p.aggregates = in.Aggregates
	}
	return 200, obj{"resource_provider_generation": p.generation, "inventories": obj{}, "traits": []string{}, "aggregates": in.Aggregates}
}

// setFault replaces the fault hook.
func (f *fakePlacementCloud) setFault(fault func(r *http.Request) int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fault = fault
}

// log returns the requests so far whose line starts with one of prefixes, all of
// them without any.
func (f *fakePlacementCloud) log(prefixes ...string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var got []string
	for _, line := range f.requests {
		if len(prefixes) == 0 || slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(line, p) }) {
			got = append(got, line)
		}
	}
	return got
}

// writes returns the requests so far that change something.
func (f *fakePlacementCloud) writes() []string { return f.log("POST ", "PUT ", "DELETE ") }

// live returns how many objects of any kind the cloud holds.
func (f *fakePlacementCloud) live() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.providers) + len(f.consumers) + len(f.names)
}

// seedRun leaves behind what an unfinished run with the given id would: a class,
// a trait, a provider with a child, and a consumer on the child.
func (f *fakePlacementCloud) seedRun(runID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	custom := "CUSTOM_DIZZY_" + strings.ToUpper(runID)
	f.names["/resource_classes/"+custom+"_RC_0001"] = true
	f.names["/traits/"+custom+"_TR_0001"] = true
	root, child := placement.ProviderID(runID, "rp-0001"), placement.ProviderID(runID, "rp-0002")
	f.providers[root] = &placementObject{name: "dizzy-" + runID + "-rp-0001"}
	f.providers[child] = &placementObject{name: "dizzy-" + runID + "-rp-0002", parent: root}
	f.consumers[placement.ConsumerID(runID, "alloc-0001")] = &placementObject{consumerType: placement.ConsumerType, providers: []string{child}}
}

// seededObjects is how many objects seedRun leaves.
const seededObjects = 5

// deny returns a fault that answers 403 to the requests of method whose path
// starts with prefix. Placement's client does not retry a 403.
func deny(method, prefix string) func(*http.Request) int {
	return func(r *http.Request) int {
		if r.Method == method && strings.HasPrefix(r.URL.Path, prefix) {
			return http.StatusForbidden
		}
		return 0
	}
}

// execPlacement runs "placement args..." against the tenant-ci cloud. A
// cancelled ctx acts on the command like a first Ctrl-C.
func execPlacement(ctx context.Context, t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(io.Discard)
	root.SetArgs(append([]string{"placement", "--os-cloud", "tenant-ci"}, args...))
	err := root.ExecuteContext(ctx)
	return out.String(), err
}

// captureCommandLogs collects what the commands log until the test ends, and
// returns a function that reads it. The root command points the default logger
// at os.Stderr for every command, so captureLogs does not see it.
func captureCommandLogs(t *testing.T) func() string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatalf("creating the log file: %v", err)
	}
	stderr, logger := os.Stderr, slog.Default()
	os.Stderr = file
	t.Cleanup(func() {
		os.Stderr = stderr
		slog.SetDefault(logger)
		_ = file.Close()
	})
	return func() string {
		data, err := os.ReadFile(file.Name())
		if err != nil {
			t.Errorf("reading the log file: %v", err)
		}
		return string(data)
	}
}

// placementTestClient is a client of runID on the tenant-ci cloud, as the
// commands build it.
func placementTestClient(t *testing.T, runID string) *placement.Client {
	t.Helper()
	gc, o, err := connectPlacement(context.Background(), &globalOptions{osCloud: "tenant-ci", timeout: time.Second}, "auto")
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	return placement.New(gc, runID, metrics.NewCollector(), o)
}

// onlyRecord returns the path and content of the single run record in the
// working directory.
func onlyRecord(t *testing.T) (string, *run.Record) {
	t.Helper()
	paths, err := filepath.Glob("run-*.json")
	if err != nil || len(paths) != 1 {
		t.Fatalf("run records = %v (%v), want one", paths, err)
	}
	rec, err := run.Load(paths[0])
	if err != nil {
		t.Fatalf("loading the run record: %v", err)
	}
	return paths[0], rec
}

// wantNoRecord fails the test when a run record was written.
func wantNoRecord(t *testing.T) {
	t.Helper()
	if paths, err := filepath.Glob("run-*"); err != nil || len(paths) != 0 {
		t.Errorf("run records = %v (%v), want none", paths, err)
	}
}

// wantError fails the test unless err contains every one of parts.
func wantError(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Errorf("error = nil, want one naming %q", parts)
		return
	}
	for _, part := range parts {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error = %q, want it to contain %q", err, part)
		}
	}
}

// shippedPlacementProfile copies the shipped scenarios/placement/<name>.yaml
// profile into a temporary file and returns its path.
func shippedPlacementProfile(t *testing.T, name string) string {
	t.Helper()
	data, err := scenarios.Files.ReadFile("placement/" + name + ".yaml")
	if err != nil {
		t.Fatalf("reading shipped profile: %v", err)
	}
	return writeScenario(t, string(data))
}

func TestPlacementSubcommandsRegistered(t *testing.T) {
	root := newRootCmd()
	if !strings.Contains(root.Long, "Placement") {
		t.Error("the root help does not name Placement")
	}
	cmd := findSubcommand(root, "placement")
	if cmd == nil {
		t.Fatal("placement command not registered on root")
	}
	for _, name := range []string{"generate", "apply", "chaos", "monitor", "status", "report", "cleanup"} {
		if findSubcommand(cmd, name) == nil {
			t.Errorf("placement %s not registered", name)
		}
	}
}

func TestPlacementGenerate(t *testing.T) {
	path := writeScenario(t, samplePlacementScenarioYAML)
	generate := func(args ...string) (string, placementplan.Plan) {
		t.Helper()
		out, err := execRoot(t, append([]string{"placement", "generate", "--scenario", path}, args...)...)
		if err != nil {
			t.Fatalf("placement generate %q: %v", args, err)
		}
		var p placementplan.Plan
		if err := json.Unmarshal([]byte(cmp.Or(out, "{}")), &p); err != nil {
			t.Fatalf("placement generate %q printed no plan: %v", args, err)
		}
		return out, p
	}

	first, p := generate()
	if again, _ := generate(); first != again {
		t.Error("two runs printed different plans")
	}
	if p.Seed != 5 || len(p.Providers) != 4 {
		t.Errorf("seed %d with %d providers, want 5 with 4", p.Seed, len(p.Providers))
	}
	if _, p := generate("--set", "resources.providers=6"); len(p.Providers) != 6 {
		t.Errorf("--set resources.providers=6 gave %d providers", len(p.Providers))
	}
	if out, p := generate("--seed", "6"); p.Seed != 6 || out == first {
		t.Errorf("--seed 6 gave seed %d, and a different plan: %t", p.Seed, out != first)
	}
	dest := filepath.Join(t.TempDir(), "plan.json")
	if out, _ := generate("--out", dest); out != "" {
		t.Errorf("--out also printed %q", out)
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != first {
		t.Errorf("--out wrote another plan than stdout got (%v)", err)
	}
}

func TestPlacementGenerateErrors(t *testing.T) {
	path := writeScenario(t, samplePlacementScenarioYAML)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no scenario", nil, `required flag(s) "scenario" not set`},
		{"missing file", []string{"--scenario", "/nonexistent.yaml"}, "reading scenario"},
		{"unknown key", []string{"--scenario", writeScenario(t, samplePlacementScenarioYAML+"bogus: 1\n")}, "bogus"},
		{"malformed set", []string{"--scenario", path, "--set", "nokey"}, `invalid --set "nokey": want key=value`},
		{"unknown set key", []string{"--scenario", path, "--set", "resources.volumes=1"}, "unknown override key"},
		{"no capacity", []string{"--scenario", path, "--set", "resources.allocations=5000"}, "unit(s) left"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := execRoot(t, append([]string{"placement", "generate"}, tc.args...)...)
			wantError(t, err, tc.want)
		})
	}
}

// TestPlacementApplyDryRun also proves the dry run needs no cloud: there is none
// to reach.
func TestPlacementApplyDryRun(t *testing.T) {
	t.Setenv("OS_CLOUD", "")
	t.Setenv("OS_CLIENT_CONFIG_FILE", "/nonexistent/clouds.yaml")
	t.Chdir(t.TempDir())

	out, err := execRoot(t, "placement", "apply", "--scenario", shippedPlacementProfile(t, "small"), "--dry-run", "--keep-on-abort")
	if err != nil {
		t.Fatalf("placement apply --dry-run: %v", err)
	}
	for _, want := range []string{`Plan for scenario "small" (seed 42)`, "resource classes:", "providers:", "allocations:"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary lacks %q:\n%s", want, out)
		}
	}
	wantNoRecord(t)
}

// TestPlacementFlagErrors confirms a bad flag fails before the cloud is looked
// up, whose clouds.yaml does not exist.
func TestPlacementFlagErrors(t *testing.T) {
	t.Setenv("OS_CLOUD", "")
	t.Setenv("OS_CLIENT_CONFIG_FILE", "/nonexistent/clouds.yaml")
	sample, large := writeScenario(t, samplePlacementScenarioYAML), shippedPlacementProfile(t, "large")
	const privilege = `invalid --privilege "domain": want auto or admin`

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"apply", "--scenario", sample, "--privilege", "domain"}, privilege},
		{[]string{"chaos", "--scenario", sample, "--duration", "1m", "--privilege", "domain"}, privilege},
		{[]string{"monitor", "--scenario", sample, "--privilege", "domain"}, privilege},
		{[]string{"monitor", "--scenario", sample, "--interval", "-1s"}, "--interval must not be negative"},
		{[]string{"apply", "--scenario", sample, "--resource-classes", "nova"}, `invalid --resource-classes "nova": want custom or standard`},
		{[]string{"apply", "--scenario", large, "--resource-classes", "standard"}, "--resource-classes standard maps at most 3 resource classes, the plan has 4; use --set resources.resource_classes=3"},
		{[]string{"status"}, `required flag(s) "run" not set`},
		{[]string{"cleanup"}, "exactly one of --run or --run-id is required"},
		// With every flag in order, the cloud is what is missing.
		{[]string{"apply", "--scenario", sample}, "creating placement client"},
		{[]string{"chaos", "--scenario", sample, "--duration", "1m"}, "creating placement client"},
		{[]string{"monitor", "--scenario", sample, "--iterations", "1"}, "creating placement client"},
		{[]string{"cleanup", "--run-id", "a1b2c3d4"}, "creating placement client"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			_, err := execRoot(t, append([]string{"placement"}, tc.args...)...)
			wantError(t, err, tc.want)
		})
	}
}

// TestPlacementLifecycle walks one run through apply, status, report and both
// forms of cleanup.
func TestPlacementLifecycle(t *testing.T) {
	f := newFakePlacementCloud(t)
	t.Chdir(t.TempDir())
	ctx := context.Background()
	scenario := writeScenario(t, samplePlacementScenarioYAML)

	out, err := execPlacement(ctx, t, "apply", "--scenario", scenario)
	if err != nil {
		t.Fatalf("placement apply: %v", err)
	}
	path, rec := onlyRecord(t)
	if rec.Service != "placement" || rec.Error != "" || len(rec.Created) != samplePlacementObjects {
		t.Errorf("record: service %q, error %q, %d created; want placement, none, %d", rec.Service, rec.Error, len(rec.Created), samplePlacementObjects)
	}
	if rec.Metrics.Overall.Attempted == 0 || !strings.Contains(out, "candidate_query") || !strings.Contains(out, "run record written to "+path) {
		t.Errorf("apply printed no metrics or no record path:\n%s", out)
	}
	if n := f.live(); n != samplePlacementObjects {
		t.Errorf("the cloud holds %d objects, want %d", n, samplePlacementObjects)
	}

	states := func() map[string]int {
		t.Helper()
		out, err := execPlacement(ctx, t, "status", "--run", path)
		if err != nil {
			t.Fatalf("placement status: %v", err)
		}
		got := map[string]int{}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n")[1:] {
			fields := strings.Fields(line)
			got[fields[1]+" "+strings.Join(fields[3:], " ")]++
		}
		return got
	}
	// A provider's writes: inventories, traits, aggregate, one update per class.
	if got, want := states(), map[string]int{"resource_class present": 2, "trait present": 2, "resource_provider generation 5": 4, "allocation present": 3}; !maps.Equal(got, want) {
		t.Errorf("states after the apply = %v, want %v", got, want)
	}

	for format, want := range map[string]string{"table": "resource_provider", "json": `"resource_provider"`, "csv": "resource_provider,", "html": "<html"} {
		if out, err := execPlacement(ctx, t, "report", "--run", path, "--format", format); err != nil || !strings.Contains(out, want) {
			t.Errorf("report --format %s: error %v, lacks %q:\n%s", format, err, want, out)
		}
	}

	for _, want := range []int{samplePlacementObjects, 0} {
		out, err := execPlacement(ctx, t, "cleanup", "--run", path)
		if err != nil || out != fmt.Sprintf("deleted %d resource(s) for run %s\n", want, rec.RunID) {
			t.Errorf("placement cleanup printed %q (%v), want %d deleted", out, err, want)
		}
	}
	if n := f.live(); n != 0 {
		t.Errorf("the cloud still holds %d objects", n)
	}
	if got, want := states(), map[string]int{"resource_class gone": 2, "trait gone": 2, "resource_provider gone": 4, "allocation gone": 3}; !maps.Equal(got, want) {
		t.Errorf("states after the cleanup = %v, want %v", got, want)
	}
}

// TestPlacementCleanupByRunID confirms a run id alone finds everything of the
// run, in the order Placement demands, and nothing else.
func TestPlacementCleanupByRunID(t *testing.T) {
	f := newFakePlacementCloud(t)
	f.seedRun("a1b2c3d4")
	f.seedRun("0badcafe")
	f.providers["11111111-2222-3333-4444-555555555555"] = &placementObject{name: "dizzy-a1b2c3d4-rp-0009"} // not the derived UUID

	out, err := execPlacement(context.Background(), t, "cleanup", "--run-id", "a1b2c3d4")
	if err != nil || out != "deleted 5 resource(s) for run a1b2c3d4\n" {
		t.Errorf("placement cleanup printed %q (%v), want 5 deleted", out, err)
	}
	if n := f.live(); n != seededObjects+1 {
		t.Errorf("the cloud holds %d objects, want the other run's %d and the foreign provider", n, seededObjects)
	}
	want := []string{
		"DELETE /allocations/" + placement.ConsumerID("a1b2c3d4", "alloc-0001"),
		"DELETE /resource_providers/" + placement.ProviderID("a1b2c3d4", "rp-0002"),
		"DELETE /resource_providers/" + placement.ProviderID("a1b2c3d4", "rp-0001"),
		"DELETE /traits/CUSTOM_DIZZY_A1B2C3D4_TR_0001",
		"DELETE /resource_classes/CUSTOM_DIZZY_A1B2C3D4_RC_0001",
	}
	if got := f.writes(); !slices.Equal(got, want) {
		t.Errorf("writes = %q, want %q", got, want)
	}

	f.requests = nil
	for _, id := range []string{"A1B2C3D4", "xyz"} {
		_, err := execPlacement(context.Background(), t, "cleanup", "--run-id", id)
		wantError(t, err, fmt.Sprintf("invalid run id %q: want 8 lowercase hex characters", id))
	}
	// Building a client reads the version document; nothing comes after it.
	if got, want := f.log(), []string{"GET /", "GET /"}; !slices.Equal(got, want) {
		t.Errorf("cleanup with an invalid run id sent %q, want %q", got, want)
	}
}

func TestPlacementRejectsForeignRecord(t *testing.T) {
	path, err := run.Write(t.TempDir(), &run.Record{RunID: "bar00001", Service: "barbican"})
	if err != nil {
		t.Fatalf("seeding a barbican record: %v", err)
	}
	for _, verb := range []string{"status", "cleanup"} {
		_, err := execRoot(t, "placement", verb, "--run", path)
		wantError(t, err, `run record is for service "barbican", not "placement"`)
	}
}

// TestPlacementPrechecks confirms each refusal comes before the first write and
// leaves no record.
func TestPlacementPrechecks(t *testing.T) {
	scenario := writeScenario(t, samplePlacementScenarioYAML)
	const old = "placement supports microversions 1.0 to 1.37, dizzy placement needs 1.38 (Xena or newer)"
	for _, tc := range []struct {
		name      string
		privilege string
		setup     func(*fakePlacementCloud)
		want      string
	}{
		{"old cloud", "auto", func(f *fakePlacementCloud) { f.maxVersion = "1.37" }, old},
		{"old cloud, overridden", "admin", func(f *fakePlacementCloud) { f.maxVersion = "1.37" }, old},
		{"denied", "auto", func(f *fakePlacementCloud) { f.fault = deny("GET", "/resource_providers") }, "needs the 'admin' role, or 'service'"},
		{"no project", "auto", func(f *fakePlacementCloud) { f.token = `"user":{"id":"uid"}` }, "placement claims need the project and user id of the token"},
		{"no user", "admin", func(f *fakePlacementCloud) { f.token = `"project":{"id":"pid"}` }, "placement claims need the project and user id of the token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakePlacementCloud(t)
			tc.setup(f)
			t.Chdir(t.TempDir())
			for _, args := range [][]string{{"apply"}, {"chaos", "--duration", "1s"}, {"monitor", "--iterations", "1"}} {
				_, err := execPlacement(context.Background(), t, append(args, "--scenario", scenario, "--privilege", tc.privilege)...)
				wantError(t, err, tc.want)
			}
			if got := f.writes(); len(got) != 0 {
				t.Errorf("writes = %q, want none", got)
			}
			wantNoRecord(t)
		})
	}
}

// TestPlacementPrivilegeOverride confirms --privilege admin turns a denied
// listing into a warning and goes on.
func TestPlacementPrivilegeOverride(t *testing.T) {
	f := newFakePlacementCloud(t)
	f.fault = func(r *http.Request) int {
		if r.URL.Query().Get("name") == "dizzy-precheck" {
			return http.StatusForbidden
		}
		return 0
	}
	logs := captureCommandLogs(t)
	t.Chdir(t.TempDir())
	if _, err := execPlacement(context.Background(), t, "apply", "--scenario", writeScenario(t, samplePlacementScenarioYAML), "--privilege", "admin"); err != nil {
		t.Fatalf("placement apply --privilege admin: %v", err)
	}
	if got := logs(); !strings.Contains(got, "privilege pre-check failed; proceeding with the --privilege override") {
		t.Errorf("no warning about the override:\n%s", got)
	}
	if n := f.live(); n != samplePlacementObjects {
		t.Errorf("the cloud holds %d objects, want %d", n, samplePlacementObjects)
	}
}

// TestPlacementApplyEmptyPlan confirms a scenario without any object writes a
// record and nothing else.
func TestPlacementApplyEmptyPlan(t *testing.T) {
	f := newFakePlacementCloud(t)
	t.Chdir(t.TempDir())
	args := []string{"apply", "--scenario", writeScenario(t, samplePlacementScenarioYAML)}
	for _, key := range []string{"resource_classes", "traits", "providers", "allocations", "queries"} {
		args = append(args, "--set", "resources."+key+"=0")
	}
	if _, err := execPlacement(context.Background(), t, args...); err != nil {
		t.Fatalf("placement apply of an empty plan: %v", err)
	}
	if _, rec := onlyRecord(t); len(rec.Created) != 0 {
		t.Errorf("created = %v, want none", rec.Created)
	}
	if got := f.writes(); len(got) != 0 {
		t.Errorf("writes = %q, want none", got)
	}
}

// TestPlacementApplyTearsDown covers an apply that fails at its first claim and
// one that a signal stops there: each writes its record first and then removes
// what it created, unless --keep-on-abort says otherwise.
func TestPlacementApplyTearsDown(t *testing.T) {
	for _, tc := range []struct {
		name      string
		interrupt bool
		keep      bool
		created   int // the claim under way when the signal lands still counts
		want      []string
	}{
		{"failed", false, false, 8, []string{"placement: forbidden", "(failed; 8 created resource(s) torn down)"}},
		{"failed, kept", false, true, 8, []string{"placement: forbidden"}},
		{"interrupted", true, false, 9, []string{"context canceled", "(interrupted; 9 created resource(s) torn down)"}},
		{"interrupted, kept", true, true, 9, []string{"context canceled"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakePlacementCloud(t)
			t.Chdir(t.TempDir())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.fault = func(r *http.Request) int {
				status := deny("PUT", "/allocations/")(r)
				if status != 0 && tc.interrupt {
					cancel()
					return 0
				}
				return status
			}

			args := []string{"apply", "--scenario", writeScenario(t, samplePlacementScenarioYAML), "--concurrency", "1"}
			if tc.keep {
				args = append(args, "--keep-on-abort")
			}
			out, err := execPlacement(ctx, t, args...)
			path, rec := onlyRecord(t)
			wantError(t, err, append(tc.want, "applying plan (run "+rec.RunID+")")...)
			if rec.Error == "" || len(rec.Created) != tc.created {
				t.Errorf("record: error %q, %d created; want an error and %d", rec.Error, len(rec.Created), tc.created)
			}
			live, wantOut := 0, fmt.Sprintf("deleted %d resource(s) for run %s", tc.created, rec.RunID)
			if tc.keep {
				live, wantOut = tc.created, "resources left in place; reclaim with: placement cleanup --run "+path
			}
			if n := f.live(); n != live {
				t.Errorf("the cloud holds %d objects, want %d", n, live)
			}
			if !strings.Contains(out, wantOut) {
				t.Errorf("output lacks %q:\n%s", wantOut, out)
			}
			if tc.keep {
				if got := f.log("DELETE "); len(got) != 0 {
					t.Errorf("deletes = %q, want none", got)
				}
			}
		})
	}
}

// brokenOutput is a stdout whose reader is gone.
type brokenOutput struct{}

func (brokenOutput) Write([]byte) (int, error) { return 0, errBrokenOutput }

var errBrokenOutput = errors.New("broken pipe")

// TestPlacementApplyBrokenOutput confirms a stdout that cannot be written costs
// neither the run record nor the teardown, and is still reported.
func TestPlacementApplyBrokenOutput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault func(*http.Request) int
		live  int
		want  string
	}{
		{"complete", nil, 11, "writing metrics (run "},
		{"failed", deny("PUT", "/allocations/"), 0, "torn down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakePlacementCloud(t)
			f.fault = tc.fault
			t.Chdir(t.TempDir())
			root := newRootCmd()
			root.SetOut(brokenOutput{})
			root.SetErr(io.Discard)
			root.SetArgs([]string{"placement", "apply", "--os-cloud", "tenant-ci", "--scenario", writeScenario(t, samplePlacementScenarioYAML)})
			wantError(t, root.ExecuteContext(context.Background()), tc.want)
			onlyRecord(t)
			if n := f.live(); n != tc.live {
				t.Errorf("the cloud holds %d objects, want %d", n, tc.live)
			}
		})
	}
}

// TestPlacementInterruptedPrecheck confirms --privilege admin does not take a
// signal during the probe for a failed check it may override.
func TestPlacementInterruptedPrecheck(t *testing.T) {
	f := newFakePlacementCloud(t)
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.fault = func(r *http.Request) int {
		if r.URL.Query().Has("name") {
			cancel()
			<-r.Context().Done()
		}
		return 0
	}
	_, err := execPlacement(ctx, t, "apply", "--scenario", writeScenario(t, samplePlacementScenarioYAML), "--privilege", "admin", "--timeout", "2s")
	wantError(t, err, "checking placement privileges", "context canceled")
	wantNoRecord(t)
	if got := f.log("GET /resource_providers"); len(got) != 1 {
		t.Errorf("listings = %q, want the interrupted probe alone", got)
	}
}

// TestPlacementLateHint confirms a run that ended on a timeout names the command
// that finds what may still land, and that any other error does not.
func TestPlacementLateHint(t *testing.T) {
	newFakePlacementCloud(t)
	client := placementTestClient(t, "a1b2c3d4")
	for _, tc := range []struct {
		err  error
		want bool
	}{{fmt.Errorf("creating: %w", context.DeadlineExceeded), true}, {errors.New("apply broke"), false}} {
		err := finishFailedPlacementApply(context.Background(), io.Discard, client, "a1b2c3d4", "", nil, false, tc.err, 1, time.Second)
		if got := strings.Contains(err.Error(), "may still land; clean up again with: placement cleanup --run-id a1b2c3d4"); got != tc.want {
			t.Errorf("after %v the error is %q, want a hint: %t", tc.err, err, tc.want)
		}
	}
}

// failingPlacementCleaner fails the provider listings of a Cleanup.
type failingPlacementCleaner struct{ *placement.Client }

var errListing = errors.New("listing broke")

func (failingPlacementCleaner) ListProvidersByRun(context.Context, string) ([]placement.Provider, error) {
	return nil, errListing
}

func (failingPlacementCleaner) ListProvidersByAggregate(context.Context, string) ([]placement.Provider, error) {
	return nil, errListing
}

// TestFinishFailedPlacementApplyIncompleteTeardown confirms a teardown that
// fails names both errors and the command that finishes it.
func TestFinishFailedPlacementApplyIncompleteTeardown(t *testing.T) {
	applyErr := errors.New("apply broke")
	err := finishFailedPlacementApply(context.Background(), io.Discard, failingPlacementCleaner{}, "a1b2c3d4", "", nil, false, applyErr, 1, time.Second)
	wantError(t, err, "teardown incomplete", "reclaim the rest with: placement cleanup --run-id a1b2c3d4")
	if !errors.Is(err, applyErr) || !errors.Is(err, errListing) {
		t.Errorf("error = %v, want both the apply's and the teardown's in its chain", err)
	}
}

// TestPlacementApplyStandardClasses confirms --resource-classes standard warns
// before the first write, creates and records no class, and keeps the queries
// inside the run.
func TestPlacementApplyStandardClasses(t *testing.T) {
	f := newFakePlacementCloud(t)
	logs := captureCommandLogs(t)
	var firstWrite sync.Once
	f.fault = func(r *http.Request) int {
		if r.Method != http.MethodGet {
			firstWrite.Do(func() {
				const want = "standard resource classes: Nova can schedule real servers onto this run's providers until cleanup; use only on a lab cloud"
				if got := logs(); !strings.Contains(got, want) {
					t.Errorf("%s %s came before the warning:\n%s", r.Method, r.URL.Path, got)
				}
			})
		}
		return 0
	}
	t.Chdir(t.TempDir())
	if _, err := execPlacement(context.Background(), t, "apply", "--scenario", writeScenario(t, samplePlacementScenarioYAML), "--resource-classes", "standard"); err != nil {
		t.Fatalf("placement apply --resource-classes standard: %v", err)
	}
	path, rec := onlyRecord(t)
	if slices.ContainsFunc(rec.Created, func(r resource.Resource) bool { return r.Kind == placement.KindResourceClass }) {
		t.Errorf("the record lists a resource class: %v", rec.Created)
	}
	queries := f.log("GET /allocation_candidates")
	for _, q := range queries {
		if !strings.Contains(q, "member_of="+placement.AggregateID(rec.RunID)) || strings.Contains(q, "CUSTOM_DIZZY_"+strings.ToUpper(rec.RunID)+"_RC") {
			t.Errorf("query %q, want standard classes and the run's aggregate", q)
		}
	}
	if len(queries) != 2 {
		t.Errorf("%d queries, want 2", len(queries))
	}
	if _, err := execPlacement(context.Background(), t, "cleanup", "--run", path); err != nil {
		t.Fatalf("placement cleanup: %v", err)
	}
	if got := f.log("PUT /resource_classes", "DELETE /resource_classes"); len(got) != 0 {
		t.Errorf("class writes = %q, want none", got)
	}
}

func TestPlacementClasses(t *testing.T) {
	p := &placementplan.Plan{ResourceClasses: []placementplan.ResourceClass{{Name: "rc-0001"}, {Name: "rc-0002"}, {Name: "rc-0003"}}}
	if got, err := placementClasses("custom", p); err != nil || got != nil {
		t.Errorf("custom = %v, %v; want no mapping", got, err)
	}
	want := map[string]string{"rc-0001": "VCPU", "rc-0002": "MEMORY_MB", "rc-0003": "DISK_GB"}
	if got, err := placementClasses("standard", p); err != nil || !maps.Equal(got, want) {
		t.Errorf("standard = %v, %v; want %v", got, err, want)
	}
}
