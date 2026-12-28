package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/B42Labs/dizzy/internal/designate"
	"github.com/B42Labs/dizzy/internal/designate/dnstest"
	designateplan "github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/run"
	"github.com/B42Labs/dizzy/scenarios"
)

// sampleDesignateScenarioYAML is a small but complete Designate scenario used by
// the designate command tests: one recordset of every type, spread over two
// zones, and each of them updated.
const sampleDesignateScenarioYAML = `
name: cli
seed: 5
zone_suffix: dizzy.test.
resources:
  zones:      2
  recordsets: 6
distribution:
  records_per_recordset: { min: 1, max: 2 }
  ttl:                   { min: 300, max: 600 }
  update_ratio:          1
  lookup_ratio:          0
`

// What an apply of sampleDesignateScenarioYAML creates.
const (
	sampleDesignateZones      = 2
	sampleDesignateRecordsets = 6
)

// designateZone is a zone of a fakeDesignateCloud.
type designateZone struct {
	name, description, project string
	recordsets                 map[string]*designateRecordset // by ID
}

// designateRecordset is a recordset of a fakeDesignateCloud.
type designateRecordset struct {
	name, typ, description string
	ttl                    int
	records                []string
}

// fakeDesignateCloud is a Keystone and a Designate that keeps its zones and
// recordsets in memory. Every change is ACTIVE at once, a second zone of one name
// is a 409, and one over the zone quota a 413. It logs every request below v2 as
// "<method> <path>", with the query appended when there is one. fault, when set,
// sees each of them first; a status other than 0 is the answer, with its body.
type fakeDesignateCloud struct {
	t     *testing.T
	token string // the token body without its catalog

	mu        sync.Mutex
	fault     func(r *http.Request) (status int, body string)
	tokens    int
	requests  []string
	zoneQuota int
	zones     map[string]*designateZone // by ID
	lastID    int
}

// newFakeDesignateCloud starts a fakeDesignateCloud with Designate's default
// quotas and makes it the tenant-ci cloud of the test.
func newFakeDesignateCloud(t *testing.T) *fakeDesignateCloud {
	t.Helper()
	f := &fakeDesignateCloud{t: t, token: `"project":{"id":"pid"}`, zoneQuota: 10, zones: map[string]*designateZone{}}
	mux := http.NewServeMux()
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	mux.HandleFunc("POST /v3/auth/tokens", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		f.tokens++
		f.mu.Unlock()
		w.Header().Set("X-Subject-Token", "tok")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"token":{"expires_at":"2030-01-01T00:00:00Z",%s,"catalog":[{"type":"dns","endpoints":[{"interface":"public","region":"RegionOne","url":%q}]}]}}`,
			f.token, ts.URL+"/dns")
	})
	// Designate's catalog URL carries no version, so the client reads this once.
	mux.HandleFunc("GET /dns/{$}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"versions":[{"id":"v2","status":"SUPPORTED"},{"id":"v2.1","status":"CURRENT"}]}`)
	})
	mux.Handle("/dns/v2/", http.StripPrefix("/dns/v2", http.HandlerFunc(f.serve)))
	tenantClouds(t, ts.URL+"/v3")
	return f
}

// serve logs a request, gives the fault its chance, and answers.
func (f *fakeDesignateCloud) serve(w http.ResponseWriter, r *http.Request) {
	line := r.Method + " " + r.URL.Path
	if r.URL.RawQuery != "" {
		line += "?" + r.URL.RawQuery
	}
	f.mu.Lock()
	f.requests = append(f.requests, line)
	fault := f.fault
	f.mu.Unlock()

	// The server notices that the client hung up only once the body is read, which
	// a fault that waits for that depends on.
	data, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("reading the body of %s: %v", line, err)
	}
	r.Body = io.NopCloser(bytes.NewReader(data))

	// The fault runs without the lock, since it may block or scrape the command.
	w.Header().Set("Content-Type", "application/json")
	if fault != nil {
		if status, body := fault(r); status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}
	}
	f.mu.Lock()
	status, body := f.answer(r)
	f.mu.Unlock()
	if data, err = json.Marshal(body); err != nil {
		f.t.Errorf("encoding the answer to %s: %v", line, err)
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// answer is Designate without its faults. f.mu is held.
func (f *fakeDesignateCloud) answer(r *http.Request) (status int, body any) {
	refuse := func(status int, typ string) (int, any) { return status, map[string]any{"code": status, "type": typ} }
	path := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // zones/<id>/recordsets/<id>
	switch {
	case path[0] == "quotas" && len(path) == 2:
		return http.StatusOK, map[string]int{"zones": f.zoneQuota, "zone_recordsets": 500, "zone_records": 500, "recordset_records": 20}
	case path[0] != "zones":
		return refuse(http.StatusNotFound, "not_found")
	case len(path) == 1 && r.Method == http.MethodGet:
		found := []any{}
		for _, id := range slices.Sorted(maps.Keys(f.zones)) {
			if matchesName(r, f.zones[id].name) {
				found = append(found, f.zoneBody(id))
			}
		}
		return http.StatusOK, map[string]any{"zones": found}
	case len(path) == 1:
		var in struct{ Name, Description string }
		f.decode(r, &in)
		for _, z := range f.zones {
			if z.name == in.Name {
				return refuse(http.StatusConflict, "duplicate_zone")
			}
		}
		if len(f.zones) >= f.zoneQuota {
			return refuse(http.StatusRequestEntityTooLarge, "over_quota")
		}
		return http.StatusAccepted, f.zoneBody(f.addZone(in.Name, in.Description))
	}

	id := path[1]
	z := f.zones[id]
	switch {
	case z == nil:
		return refuse(http.StatusNotFound, "zone_not_found")
	case len(path) == 2 && r.Method == http.MethodDelete:
		body := f.zoneBody(id)
		delete(f.zones, id)
		return http.StatusAccepted, body
	case len(path) == 2:
		return http.StatusOK, f.zoneBody(id)
	case path[2] == "nameservers":
		return http.StatusOK, map[string]any{"nameservers": []any{map[string]any{"hostname": "ns1.invalid.", "priority": 10}}}
	case len(path) == 3 && r.Method == http.MethodGet:
		found := []any{}
		for _, id := range slices.Sorted(maps.Keys(z.recordsets)) {
			if matchesName(r, z.recordsets[id].name) {
				found = append(found, z.recordsets[id].body(id))
			}
		}
		return http.StatusOK, map[string]any{"recordsets": found}
	case len(path) == 3:
		var in struct {
			Name, Type, Description string
			TTL                     int
			Records                 []string
		}
		f.decode(r, &in)
		f.lastID++
		id := fmt.Sprintf("r%03d", f.lastID)
		z.recordsets[id] = &designateRecordset{in.Name, in.Type, in.Description, in.TTL, in.Records}
		return http.StatusAccepted, z.recordsets[id].body(id)
	}

	id = path[3]
	rs := z.recordsets[id]
	switch {
	case rs == nil:
		return refuse(http.StatusNotFound, "recordset_not_found")
	case r.Method == http.MethodDelete:
		delete(z.recordsets, id)
		return http.StatusAccepted, rs.body(id)
	case r.Method == http.MethodPut:
		var in struct {
			TTL     int
			Records []string
		}
		f.decode(r, &in)
		rs.ttl, rs.records = in.TTL, in.Records
		return http.StatusAccepted, rs.body(id)
	default:
		return http.StatusOK, rs.body(id)
	}
}

// decode reads the JSON body of r into v.
func (f *fakeDesignateCloud) decode(r *http.Request, v any) {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		f.t.Errorf("decoding %s %s: %v", r.Method, r.URL.Path, err)
	}
}

// matchesName reports whether name passes the name filter of r, which may end in
// a wildcard.
func matchesName(r *http.Request, name string) bool {
	want := r.URL.Query().Get("name")
	if prefix, ok := strings.CutSuffix(want, "*"); ok {
		return strings.HasPrefix(name, prefix)
	}
	return want == "" || want == name
}

// addZone adds a zone of the token's project and returns its ID. f.mu is held,
// or no command runs yet.
func (f *fakeDesignateCloud) addZone(name, description string) string {
	f.lastID++
	id := fmt.Sprintf("z%03d", f.lastID)
	f.zones[id] = &designateZone{name: name, description: description, project: "pid", recordsets: map[string]*designateRecordset{}}
	return id
}

// addRunZone adds the first zone of the run runID below suffix, as a run that
// never cleaned up leaves it, and returns its ID.
func (f *fakeDesignateCloud) addRunZone(runID, suffix string) string {
	return f.addZone(designateplan.ZoneDNSName(runID, "zone-0001", suffix), "dizzy:run="+runID+" dizzy:type=zone")
}

func (f *fakeDesignateCloud) zoneBody(id string) map[string]any {
	z := f.zones[id]
	return map[string]any{"id": id, "name": z.name, "description": z.description, "project_id": z.project, "status": "ACTIVE", "action": "NONE"}
}

func (rs *designateRecordset) body(id string) map[string]any {
	return map[string]any{"id": id, "name": rs.name, "type": rs.typ, "ttl": rs.ttl, "records": rs.records, "description": rs.description, "status": "ACTIVE", "action": "NONE"}
}

// answerDNS answers a query with what the cloud holds, as its nameservers would:
// the handler of a dnstest.Server.
func (f *fakeDesignateCloud) answerDNS(q dnsmessage.Message, _ string) []dnsmessage.Message {
	name := q.Questions[0].Name.String()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, z := range f.zones {
		for _, rs := range z.recordsets {
			if rs.name != name {
				continue
			}
			answers, err := dnstest.Answers(name, designateplan.Recordset{Type: rs.typ, TTL: rs.ttl, Records: rs.records})
			if err != nil {
				f.t.Errorf("answering for %s: %v", name, err)
			}
			return []dnsmessage.Message{dnstest.Reply(q, answers...)}
		}
	}
	reply := dnstest.Reply(q)
	reply.RCode = dnsmessage.RCodeNameError
	return []dnsmessage.Message{reply}
}

// log returns the requests so far whose line starts with one of prefixes, all of
// them without any.
func (f *fakeDesignateCloud) log(prefixes ...string) []string {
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
func (f *fakeDesignateCloud) writes() []string { return f.log("POST ", "PUT ", "DELETE ") }

// logins returns how many tokens the cloud issued.
func (f *fakeDesignateCloud) logins() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokens
}

// live returns how many zones and recordsets the cloud holds.
func (f *fakeDesignateCloud) live() (zones, recordsets int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, z := range f.zones {
		recordsets += len(z.recordsets)
	}
	return len(f.zones), recordsets
}

// wantLive fails the test unless the cloud holds that many zones and recordsets.
func (f *fakeDesignateCloud) wantLive(zones, recordsets int) {
	f.t.Helper()
	if z, rs := f.live(); z != zones || rs != recordsets {
		f.t.Errorf("the cloud holds %d zones with %d recordsets, want %d with %d", z, rs, zones, recordsets)
	}
}

// denyDesignate returns a fault that answers 403 to the requests of method whose
// path ends in suffix. Designate's client does not retry a 403.
func denyDesignate(method, suffix string) func(*http.Request) (int, string) {
	return func(r *http.Request) (int, string) {
		if r.Method == method && strings.HasSuffix(r.URL.Path, suffix) {
			return http.StatusForbidden, `{"code":403,"type":"forbidden"}`
		}
		return 0, ""
	}
}

// execDesignate runs "designate args..." against the tenant-ci cloud. A cancelled
// ctx acts on the command like a first Ctrl-C.
func execDesignate(ctx context.Context, t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runDesignate(ctx, &out, args...)
	return out.String(), err
}

// runDesignate is execDesignate with the command's stdout going to out.
func runDesignate(ctx context.Context, out io.Writer, args ...string) error {
	root := newRootCmd()
	root.SetOut(out)
	root.SetErr(io.Discard)
	root.SetArgs(append([]string{"designate", "--os-cloud", "tenant-ci"}, args...))
	return root.ExecuteContext(ctx)
}

// shippedDesignateProfile copies the shipped scenarios/designate/<name>.yaml
// profile into a temporary file and returns its path.
func shippedDesignateProfile(t *testing.T, name string) string {
	t.Helper()
	data, err := scenarios.Files.ReadFile("designate/" + name + ".yaml")
	if err != nil {
		t.Fatalf("reading shipped profile: %v", err)
	}
	return writeScenario(t, string(data))
}

// opCount returns how many operations agg counts under typ, and how many of them
// failed.
func opCount(agg metrics.Aggregate, typ string) (attempted, failed int) {
	for _, s := range agg.ByType {
		if s.Type == typ {
			return s.Attempted, s.Failed
		}
	}
	return 0, 0
}

// TestDesignateCommandFlags confirms the namespace offers its verbs, each with
// exactly its flags, and that a command without its required ones is refused.
func TestDesignateCommandFlags(t *testing.T) {
	root := newRootCmd()
	if !strings.Contains(strings.Join(strings.Fields(root.Long), " "), "Designate DNS zones") {
		t.Errorf("the root help does not name Designate:\n%s", root.Long)
	}
	cmd := findSubcommand(root, "designate")
	if cmd == nil {
		t.Fatal("designate command not registered on root")
	}
	verbs := map[string][]string{
		"generate": {"out", "scenario", "set"},
		"apply":    {"dry-run", "keep-on-abort", "nameserver", "scenario", "set"},
		"chaos": {"bucket-width", "churn-ratio", "duration", "max-interval", "max-parallel", "min-interval", "nameserver",
			"no-cleanup", "scenario", "set", "target-fill", "update-ratio"},
		"monitor": {"error-wait", "interval", "iterations", "keep-run-records", "nameserver", "scenario", "set"},
		"status":  {"run"},
		"report":  {"allow-mismatch", "compare", "format", "run"}, // the shared builder's
		"cleanup": {"run", "run-id"},
	}
	for _, sub := range cmd.Commands() {
		if _, ok := verbs[sub.Name()]; !ok {
			t.Errorf("designate has an unexpected subcommand %s", sub.Name())
		}
	}
	for name, want := range verbs {
		sub := findSubcommand(cmd, name)
		if sub == nil {
			t.Errorf("designate %s not registered", name)
			continue
		}
		var got []string
		sub.Flags().VisitAll(func(flag *pflag.Flag) {
			if flag.Name != "help" {
				got = append(got, flag.Name)
			}
		})
		if !slices.Equal(got, want) {
			t.Errorf("designate %s has the flags %q, want %q", name, got, want)
		}
		if flag := sub.Flags().Lookup("nameserver"); flag != nil && flag.Value.Type() != "stringArray" {
			t.Errorf("designate %s --nameserver is a %s, want one that repeats", name, flag.Value.Type())
		}
	}

	t.Setenv("OS_CLOUD", "")
	t.Setenv("OS_CLIENT_CONFIG_FILE", "/nonexistent/clouds.yaml")
	sample := writeScenario(t, sampleDesignateScenarioYAML)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"generate"}, `required flag(s) "scenario" not set`},
		{[]string{"apply"}, `required flag(s) "scenario" not set`},
		{[]string{"chaos"}, `required flag(s) "scenario" not set`},
		{[]string{"monitor"}, `required flag(s) "scenario" not set`},
		{[]string{"status"}, `required flag(s) "run" not set`},
		{[]string{"report"}, `required flag(s) "run" not set`},
		{[]string{"cleanup"}, "exactly one of --run or --run-id is required"},
		{[]string{"cleanup", "--run", "run-a1b2c3d4.json", "--run-id", "a1b2c3d4"}, "exactly one of --run or --run-id is required"},
		{[]string{"generate", "--scenario", "/nonexistent.yaml"}, "reading scenario"},
		{[]string{"generate", "--scenario", writeScenario(t, sampleDesignateScenarioYAML+"bogus: 1\n")}, "bogus"},
		{[]string{"generate", "--scenario", sample, "--set", "nokey"}, `invalid --set "nokey": want key=value`},
		{[]string{"generate", "--scenario", sample, "--set", "resources.volumes=1"}, "unknown override key"},
		{[]string{"generate", "--scenario", sample, "--set", "resources.zones=0"}, "recordsets"},
		{[]string{"chaos", "--scenario", sample}, "duration"},
		{[]string{"chaos", "--scenario", sample, "--duration", "1m", "--update-ratio", "2"}, "resize-ratio"},
		{[]string{"monitor", "--scenario", sample, "--interval", "-1s"}, "--interval must not be negative"},
		// With every flag in order, the cloud is what is missing.
		{[]string{"apply", "--scenario", sample}, "creating dns client"},
		{[]string{"chaos", "--scenario", sample, "--duration", "1m"}, "creating dns client"},
		{[]string{"monitor", "--scenario", sample, "--iterations", "1"}, "creating dns client"},
		{[]string{"cleanup", "--run-id", "a1b2c3d4"}, "creating dns client"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			_, err := execRoot(t, append([]string{"designate"}, tc.args...)...)
			wantError(t, err, tc.want)
		})
	}
}

// TestDesignateGenerateSmallProfileMatchesGolden confirms two runs of generate
// print the golden plan, --out writes the same bytes, and the overrides reach the
// plan.
func TestDesignateGenerateSmallProfileMatchesGolden(t *testing.T) {
	golden, err := os.ReadFile("../../internal/designate/scenario/testdata/golden/small.plan.json")
	if err != nil {
		t.Fatalf("reading golden plan: %v", err)
	}
	generate := func(args ...string) string {
		t.Helper()
		out, err := execRoot(t, append([]string{"designate", "generate", "--scenario", "../../scenarios/designate/small.yaml"}, args...)...)
		if err != nil {
			t.Fatalf("designate generate %q: %v", args, err)
		}
		return out
	}
	for range 2 {
		if got := generate(); got != string(golden) {
			t.Errorf("generated plan differs from the golden plan:\n%s", got)
		}
	}
	dest := t.TempDir() + "/plan.json"
	if out := generate("--out", dest); out != "" {
		t.Errorf("--out also printed %q", out)
	}
	if data, err := os.ReadFile(dest); err != nil || !bytes.Equal(data, golden) {
		t.Errorf("--out wrote another plan than the golden one (%v)", err)
	}

	var p designateplan.Plan
	if err := json.Unmarshal([]byte(generate("--set", "resources.zones=7", "--set", "zone_suffix=dizzy.example.org.", "--seed", "6")), &p); err != nil {
		t.Fatalf("decoding the plan: %v", err)
	}
	if p.Seed != 6 || len(p.Zones) != 7 || p.ZoneSuffix != "dizzy.example.org." {
		t.Errorf("overrides gave seed %d, %d zones below %s; want 6, 7, dizzy.example.org.", p.Seed, len(p.Zones), p.ZoneSuffix)
	}
}

// TestDesignateApplyDryRunPrintsExactSummaryWithoutRequest confirms a dry run
// needs no cloud, and sends nothing to one that is there.
func TestDesignateApplyDryRunPrintsExactSummaryWithoutRequest(t *testing.T) {
	const want = `Plan for scenario "small" (seed 42)
  zone suffix:  dizzy.test.
  zones:        5
  recordsets:   25 (A 5, AAAA 4, CNAME 4, TXT 4, MX 4, SRV 4)
  updates:      7
  lookups:      32
`
	args := []string{"apply", "--dry-run", "--keep-on-abort", "--scenario", shippedDesignateProfile(t, "small"), "--set", "distribution.lookup_ratio=1", "--nameserver", "192.0.2.53"}
	check := func(t *testing.T) {
		t.Helper()
		t.Chdir(t.TempDir())
		out, err := execDesignate(context.Background(), t, args...)
		if err != nil || out != want {
			t.Errorf("dry run: error %v, output:\n%s\nwant exactly:\n%s", err, out, want)
		}
		wantNoRecord(t)
	}
	t.Run("no cloud", func(t *testing.T) {
		t.Setenv("OS_CLIENT_CONFIG_FILE", "/nonexistent/clouds.yaml")
		check(t)
	})
	t.Run("cloud", func(t *testing.T) {
		f := newFakeDesignateCloud(t)
		check(t)
		if n, got := f.logins(), f.log(); n != 0 || len(got) != 0 {
			t.Errorf("the dry run logged in %d times and sent %q, want nothing", n, got)
		}
	})
}

// TestDesignateLifecycle walks one run with lookups through apply, status and
// both runs of cleanup.
func TestDesignateLifecycle(t *testing.T) {
	f := newFakeDesignateCloud(t)
	dns := dnstest.New(t, f.answerDNS)
	t.Chdir(t.TempDir())
	ctx := context.Background()

	out, err := execDesignate(ctx, t, "apply", "--scenario", writeScenario(t, sampleDesignateScenarioYAML),
		"--set", "distribution.lookup_ratio=1", "--nameserver", dns.Addr())
	if err != nil {
		t.Fatalf("designate apply: %v", err)
	}
	const created = sampleDesignateZones + sampleDesignateRecordsets
	path, rec := onlyRecord(t)
	if rec.Service != "designate" || rec.Scenario != "cli" || rec.Seed != 5 || rec.Error != "" || len(rec.Created) != created {
		t.Errorf("record: service %q, scenario %q, seed %d, error %q, %d created", rec.Service, rec.Scenario, rec.Seed, rec.Error, len(rec.Created))
	}
	if want := "dizzy-" + rec.RunID + "-zone-0001.dizzy.test."; len(rec.Created) == 0 || rec.Created[0].Name != want {
		t.Errorf("first created = %+v, want the zone %s", rec.Created, want)
	}
	f.wantLive(sampleDesignateZones, sampleDesignateRecordsets)

	// A recordset is created and updated once each, and looked up after both.
	for typ, want := range map[string]int{"zone": sampleDesignateZones, "recordset": 2 * sampleDesignateRecordsets, "recordset_lookup": 2 * sampleDesignateRecordsets} {
		if n, failed := opCount(rec.Metrics, typ); n != want || failed != 0 {
			t.Errorf("%d %s operations, %d failed; want %d, none", n, typ, failed, want)
		}
	}
	ready := map[string]int{}
	for _, r := range rec.Metrics.Readiness {
		ready[r.Type] = r.Count
	}
	if want := map[string]int{"zone": sampleDesignateZones, "recordset": 2 * sampleDesignateRecordsets}; !maps.Equal(ready, want) {
		t.Errorf("time-to-ready samples = %v, want %v", ready, want)
	}
	for _, want := range []string{"Time to ready", "recordset_lookup", "run record written to " + path} {
		if !strings.Contains(out, want) {
			t.Errorf("apply did not print %q:\n%s", want, out)
		}
	}

	states := func() map[string]int {
		t.Helper()
		out, err := execDesignate(ctx, t, "status", "--run", path)
		if err != nil {
			t.Fatalf("designate status: %v", err)
		}
		got := map[string]int{}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n")[1:] {
			fields := strings.Fields(line)
			got[fields[1]+" "+fields[3]]++
		}
		return got
	}
	if got, want := states(), map[string]int{"zone ACTIVE": sampleDesignateZones, "recordset ACTIVE": sampleDesignateRecordsets}; !maps.Equal(got, want) {
		t.Errorf("states after the apply = %v, want %v", got, want)
	}
	for _, want := range []int{sampleDesignateZones, 0} {
		out, err := execDesignate(ctx, t, "cleanup", "--run", path)
		if err != nil || out != fmt.Sprintf("deleted %d resource(s) for run %s\n", want, rec.RunID) {
			t.Errorf("designate cleanup printed %q (%v), want %d deleted", out, err, want)
		}
	}
	f.wantLive(0, 0)
	if got, want := states(), map[string]int{"zone gone": sampleDesignateZones, "recordset gone": sampleDesignateRecordsets}; !maps.Equal(got, want) {
		t.Errorf("states after the cleanup = %v, want %v", got, want)
	}
}

// TestDesignateApplyBundledProfileSendsNoQuery confirms a bundled profile, whose
// lookup_ratio is 0, neither asks a nameserver nor lists any, and that
// --nameserver then only logs a warning.
func TestDesignateApplyBundledProfileSendsNoQuery(t *testing.T) {
	const warning = "--nameserver has no effect: the plan marks no recordset for a lookup"
	for _, tc := range []struct {
		name  string
		extra []string
		warns int
	}{
		{"plain", nil, 0},
		{"with --nameserver", []string{"--nameserver"}, 1},
		{"dry run with --nameserver", []string{"--dry-run", "--nameserver"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeDesignateCloud(t)
			dns := dnstest.New(t, f.answerDNS)
			logs := captureCommandLogs(t)
			t.Chdir(t.TempDir())
			args := []string{"apply", "--scenario", shippedDesignateProfile(t, "small")}
			if tc.extra != nil {
				args = append(append(args, tc.extra...), dns.Addr())
			}
			if _, err := execDesignate(context.Background(), t, args...); err != nil {
				t.Fatalf("designate apply: %v", err)
			}
			if got := dns.Queries(); len(got) != 0 {
				t.Errorf("queries = %v, want none", got)
			}
			for _, line := range f.log() {
				if strings.Contains(line, "/nameservers") {
					t.Errorf("sent %q, want no nameserver listing", line)
				}
			}
			if got := strings.Count(logs(), warning); got != tc.warns {
				t.Errorf("the warning was logged %d times, want %d:\n%s", got, tc.warns, logs())
			}
		})
	}
}

// TestDesignateApplyNameserverReplacesList confirms every lookup goes to all of
// the servers --nameserver names, and none to the zone's own.
func TestDesignateApplyNameserverReplacesList(t *testing.T) {
	f := newFakeDesignateCloud(t)
	servers := []*dnstest.Server{dnstest.New(t, f.answerDNS), dnstest.New(t, f.answerDNS)}
	t.Chdir(t.TempDir())
	_, err := execDesignate(context.Background(), t, "apply", "--scenario", writeScenario(t, sampleDesignateScenarioYAML),
		"--set", "distribution.lookup_ratio=1", "--nameserver", servers[0].Addr(), "--nameserver", servers[1].Addr())
	if err != nil {
		t.Fatalf("designate apply: %v", err)
	}
	for i, s := range servers {
		if got := len(s.Queries()); got != 2*sampleDesignateRecordsets {
			t.Errorf("nameserver %d got %d queries, want %d", i+1, got, 2*sampleDesignateRecordsets)
		}
	}
	for _, line := range f.log() {
		if strings.Contains(line, "/nameservers") {
			t.Errorf("sent %q, want the zone's own list never read", line)
		}
	}
}

// TestDesignateRejectsBadNameserver confirms a --nameserver that is no address
// ends each command that takes one before any request.
func TestDesignateRejectsBadNameserver(t *testing.T) {
	f := newFakeDesignateCloud(t)
	t.Chdir(t.TempDir())
	scenario := writeScenario(t, sampleDesignateScenarioYAML)
	for _, args := range [][]string{{"apply"}, {"apply", "--dry-run"}, {"chaos", "--duration", "1m"}, {"monitor", "--iterations", "1"}} {
		for value, want := range map[string]string{
			":53": "empty host", "ns1.example.com:0": "is not a number from 1 to 65535",
			"ns1.example.com:65536": "is not a number from 1 to 65535", "ns1.example.com:x": "is not a number from 1 to 65535",
		} {
			// A good value in front does not hide the bad one.
			_, err := execDesignate(context.Background(), t, append(args, "--scenario", scenario, "--nameserver", "192.0.2.53", "--nameserver", value)...)
			wantError(t, err, "--nameserver: ", value, want)
		}
	}
	if n, got := f.logins(), f.log(); n != 0 || len(got) != 0 {
		t.Errorf("logged in %d times and sent %q, want nothing", n, got)
	}
	wantNoRecord(t)
}

// TestDesignateApplyQuotaAbortsBeforeAnyWrite confirms an oversized plan, and a
// quota that cannot be read, end apply with nothing created and no record.
func TestDesignateApplyQuotaAbortsBeforeAnyWrite(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeDesignateCloud)
		want  string
	}{
		{"no zone left", func(f *fakeDesignateCloud) {
			f.zoneQuota = 2
			f.addZone("example.com.", "")
		}, "zones need 2, available 1 (limit 2, used 1)"},
		{"unreadable", func(f *fakeDesignateCloud) {
			f.fault = func(r *http.Request) (int, string) {
				if strings.HasPrefix(r.URL.Path, "/quotas/") {
					return http.StatusServiceUnavailable, `{}`
				}
				return 0, ""
			}
		}, "reading Designate quotas for pre-check"},
		{"no answer", func(f *fakeDesignateCloud) {
			f.fault = func(r *http.Request) (int, string) {
				<-r.Context().Done()
				return http.StatusOK, `{}`
			}
		}, "context deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeDesignateCloud(t)
			tc.setup(f)
			t.Chdir(t.TempDir())
			_, err := execDesignate(context.Background(), t, "apply", "--scenario", writeScenario(t, sampleDesignateScenarioYAML), "--timeout", "300ms")
			wantError(t, err, tc.want)
			if got := f.writes(); len(got) != 0 {
				t.Errorf("writes = %q, want none", got)
			}
			wantNoRecord(t)
		})
	}
}

// TestDesignateApplyEmptyPlan confirms a scenario without any zone writes a
// record and sends Designate nothing.
func TestDesignateApplyEmptyPlan(t *testing.T) {
	f := newFakeDesignateCloud(t)
	t.Chdir(t.TempDir())
	_, err := execDesignate(context.Background(), t, "apply", "--scenario", writeScenario(t, sampleDesignateScenarioYAML),
		"--set", "resources.zones=0", "--set", "resources.recordsets=0")
	if err != nil {
		t.Fatalf("designate apply of an empty plan: %v", err)
	}
	if _, rec := onlyRecord(t); rec.Service != "designate" || len(rec.Created) != 0 || rec.Error != "" {
		t.Errorf("record: service %q, created %v, error %q; want designate, none, none", rec.Service, rec.Created, rec.Error)
	}
	if got := f.log(); len(got) != 0 {
		t.Errorf("requests = %q, want none", got)
	}
}

// TestDesignateApplyFailureKeepsZones confirms an apply that fails without a
// signal leaves its zones for inspection, and its record names them.
func TestDesignateApplyFailureKeepsZones(t *testing.T) {
	f := newFakeDesignateCloud(t)
	f.fault = denyDesignate(http.MethodPost, "/recordsets")
	t.Chdir(t.TempDir())
	out, err := execDesignate(context.Background(), t, "apply", "--scenario", writeScenario(t, sampleDesignateScenarioYAML))
	path, rec := onlyRecord(t)
	wantError(t, err, "applying plan (run "+rec.RunID+")", "creating recordset", "403")
	if len(rec.Created) != sampleDesignateZones || rec.Error == "" {
		t.Errorf("record: %d created, error %q; want the %d zones and an error", len(rec.Created), rec.Error, sampleDesignateZones)
	}
	if !strings.Contains(out, "run record written to "+path) {
		t.Errorf("output does not name the record:\n%s", out)
	}
	f.wantLive(sampleDesignateZones, 0)
	if got := f.log("DELETE "); len(got) != 0 {
		t.Errorf("deletes = %q, want none", got)
	}
}

// interruptedDesignateApply runs an apply that a signal stops at its first
// recordset, with the zones created, and returns the path of its record, the record, and its error.
func interruptedDesignateApply(t *testing.T, f *fakeDesignateCloud, out io.Writer, args ...string) (string, *run.Record, error) {
	t.Helper()
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rest := f.fault
	f.fault = func(r *http.Request) (int, string) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/recordsets") {
			cancel()
			<-r.Context().Done()
			return http.StatusServiceUnavailable, "" // nobody reads it; the create did not land
		}
		if rest != nil {
			return rest(r)
		}
		return 0, ""
	}
	err := runDesignate(ctx, out, append([]string{"apply", "--scenario", writeScenario(t, sampleDesignateScenarioYAML), "--concurrency", "1"}, args...)...)
	path, rec := onlyRecord(t)
	if rec.Error == "" || len(rec.Created) != sampleDesignateZones {
		t.Errorf("record: error %q, %d created; want an error and the %d zones", rec.Error, len(rec.Created), sampleDesignateZones)
	}
	return path, rec, err
}

// TestFinishAbortedDesignateApplyTearsDown confirms an interrupted apply writes
// its record and then deletes its zones, on a context the signal did not cancel.
func TestFinishAbortedDesignateApplyTearsDown(t *testing.T) {
	f := newFakeDesignateCloud(t)
	var out bytes.Buffer
	_, rec, err := interruptedDesignateApply(t, f, &out)
	wantError(t, err, "applying plan (run "+rec.RunID+")", "context canceled", "(interrupted; 2 created resource(s) torn down)")
	if want := "deleted 2 resource(s) for run " + rec.RunID; !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
	f.wantLive(0, 0)
}

// TestFinishAbortedDesignateApplyKeepOnAbort confirms --keep-on-abort leaves the
// zones of an interrupted apply and prints the command that removes them.
func TestFinishAbortedDesignateApplyKeepOnAbort(t *testing.T) {
	f := newFakeDesignateCloud(t)
	var out bytes.Buffer
	path, rec, err := interruptedDesignateApply(t, f, &out, "--keep-on-abort")
	wantError(t, err, "applying plan (run "+rec.RunID+")", "context canceled")
	if want := "apply interrupted; resources left in place; reclaim with: designate cleanup --run " + path + "\n"; !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
	f.wantLive(sampleDesignateZones, 0)
	if got := f.log("DELETE "); len(got) != 0 {
		t.Errorf("deletes = %q, want none", got)
	}
}

// TestFinishAbortedDesignateApplyIncompleteTeardown confirms a teardown that
// fails names both errors and the command that finishes it, by run id when there
// is no record.
func TestFinishAbortedDesignateApplyIncompleteTeardown(t *testing.T) {
	f := newFakeDesignateCloud(t)
	f.fault = func(r *http.Request) (int, string) {
		if r.Method == http.MethodDelete {
			return http.StatusForbidden, `{}`
		}
		return 0, ""
	}
	path, rec, err := interruptedDesignateApply(t, f, io.Discard)
	wantError(t, err, "applying plan (run "+rec.RunID+")", "context canceled", "teardown incomplete after deleting 0 resource(s)", "403",
		"reclaim the rest with: designate cleanup --run "+path)
	f.wantLive(sampleDesignateZones, 0)

	err = finishAbortedDesignateApply(context.Background(), io.Discard, designateTestClient(t, rec.RunID), rec.RunID, "", nil, false, context.Canceled, 1, time.Second)
	wantError(t, err, "reclaim the rest with: designate cleanup --run-id "+rec.RunID)
}

// breakingOutput is a stdout whose reader leaves after the first write.
type breakingOutput struct{ written bool }

func (o *breakingOutput) Write(p []byte) (int, error) {
	if o.written {
		return 0, errBrokenOutput
	}
	o.written = true
	return len(p), nil
}

// TestDesignateApplyBrokenOutput confirms a stdout that cannot be written costs
// neither the run record nor the teardown, and is still reported.
func TestDesignateApplyBrokenOutput(t *testing.T) {
	for name, out := range map[string]io.Writer{"complete": brokenOutput{}, "complete, broken after the metrics": &breakingOutput{}} {
		t.Run(name, func(t *testing.T) {
			f := newFakeDesignateCloud(t)
			t.Chdir(t.TempDir())
			err := runDesignate(context.Background(), out, "apply", "--scenario", writeScenario(t, sampleDesignateScenarioYAML))
			_, rec := onlyRecord(t)
			wantError(t, err, "writing output (run "+rec.RunID+")", errBrokenOutput.Error())
			f.wantLive(sampleDesignateZones, sampleDesignateRecordsets)
		})
	}
	t.Run("interrupted", func(t *testing.T) {
		f := newFakeDesignateCloud(t)
		_, _, err := interruptedDesignateApply(t, f, brokenOutput{})
		wantError(t, err, "(interrupted; 2 created resource(s) torn down)")
		f.wantLive(0, 0)
	})
}

// TestDesignateCleanupByRunID confirms a run id alone finds the run's zones below
// any suffix, deletes nothing else, and leaves the recordsets to Designate.
func TestDesignateCleanupByRunID(t *testing.T) {
	f := newFakeDesignateCloud(t)
	first := f.addRunZone("a1b2c3d4", "dizzy.test.")
	second := f.addRunZone("a1b2c3d4", "dizzy.example.org.")
	f.zones[first].recordsets["r1"] = &designateRecordset{name: "rs-0001.zone", typ: "A"}
	f.addRunZone("0badcafe", "dizzy.test.")
	f.addZone("dizzy-a1b2c3d4-zone-0009.dizzy.test.", "somebody else's")

	out, err := execDesignate(context.Background(), t, "cleanup", "--run-id", "a1b2c3d4", "--concurrency", "1")
	if err != nil || out != "deleted 2 resource(s) for run a1b2c3d4\n" {
		t.Errorf("designate cleanup printed %q (%v), want 2 deleted", out, err)
	}
	if got, want := f.writes(), []string{"DELETE /zones/" + first, "DELETE /zones/" + second}; !slices.Equal(got, want) {
		t.Errorf("writes = %q, want %q", got, want)
	}
	f.wantLive(2, 0)

	before := len(f.log())
	for _, id := range []string{"A1B2C3D4", "xyz"} {
		_, err := execDesignate(context.Background(), t, "cleanup", "--run-id", id)
		wantError(t, err, fmt.Sprintf("invalid run id %q: want 8 lowercase hex characters", id))
	}
	if got := f.log()[before:]; len(got) != 0 {
		t.Errorf("cleanup with an invalid run id sent %q, want nothing", got)
	}
}

// TestDesignateStatus confirms status reads a zone by its id and a recordset
// below its recorded zone, shows a 404 as gone, and shows as error a failed
// request and a recordset whose zone the record lacks, which it sends none for.
// An empty record prints the header alone.
func TestDesignateStatus(t *testing.T) {
	f := newFakeDesignateCloud(t)
	id := f.addRunZone("a1b2c3d4", "dizzy.test.")
	f.zones[id].recordsets["rs1"] = &designateRecordset{name: "rs-0001", typ: "A"}
	f.fault = func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/recordsets/rs1") {
			return http.StatusOK, `{"id":"rs1","status":"PENDING"}`
		}
		if strings.Contains(r.URL.Path, "/denied") {
			return http.StatusForbidden, "{}"
		}
		return 0, ""
	}
	path, err := run.Write(t.TempDir(), &run.Record{RunID: "a1b2c3d4", Service: "designate", Created: []resource.Resource{
		{Kind: designate.KindZone, Logical: "zone-0001", ID: id},
		{Kind: designate.KindZone, Logical: "zone-0002", ID: "gone1"},
		{Kind: designate.KindRecordset, Logical: "zone-0001-rs-0001", ID: "rs1"},
		{Kind: designate.KindRecordset, Logical: "zone-0001-rs-0002", ID: "gone2"},
		{Kind: designate.KindRecordset, Logical: "zone-0003-rs-0001", ID: "lost1"},
		{Kind: designate.KindRecordset, Logical: "rs-0001", ID: "lost2"},
		{Kind: designate.KindZone, Logical: "zone-0004", ID: "denied1"},
		{Kind: designate.KindRecordset, Logical: "zone-0001-rs-0003", ID: "denied2"},
	}})
	if err != nil {
		t.Fatalf("seeding a record: %v", err)
	}

	logs := captureCommandLogs(t)
	out, err := execDesignate(context.Background(), t, "status", "--run", path)
	wantError(t, err, "re-querying 4 of 8 resources failed")
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n")[1:] {
		fields := strings.Fields(line)
		got[fields[2]] = fields[3]
	}
	want := map[string]string{
		id: "ACTIVE", "gone1": "gone", "rs1": "PENDING", "gone2": "gone",
		"lost1": "error", "lost2": "error", "denied1": "error", "denied2": "error",
	}
	if !maps.Equal(got, want) {
		t.Errorf("states = %v, want %v", got, want)
	}
	for _, want := range []string{`its zone \"zone-0003\" is not in the run record`, "its logical name names no zone"} {
		if !strings.Contains(logs(), want) {
			t.Errorf("the log lacks %q:\n%s", want, logs())
		}
	}
	for _, line := range f.log() {
		if strings.Contains(line, "lost") {
			t.Errorf("sent %q for a recordset whose zone the record lacks", line)
		}
	}

	path, err = run.Write(t.TempDir(), &run.Record{RunID: "a1b2c3d4", Service: "designate", Created: []resource.Resource{}})
	if err != nil {
		t.Fatalf("seeding an empty record: %v", err)
	}
	out, err = execDesignate(context.Background(), t, "status", "--run", path)
	if got := strings.Join(strings.Fields(out), " "); err != nil || got != "LOGICAL KIND ID STATE" {
		t.Errorf("status of an empty record = %q, %v, want the header alone", out, err)
	}
}

// TestDesignateReportRendersRecordInEveryFormat confirms report renders the
// record of a run with lookups, which have a row of their own.
func TestDesignateReportRendersRecordInEveryFormat(t *testing.T) {
	c := metrics.NewCollector()
	kinds := []string{"zone", "recordset", "recordset_lookup"}
	for _, kind := range kinds {
		c.Record(metrics.Sample{Type: kind, Duration: 30 * time.Millisecond, Success: true})
	}
	c.Record(metrics.Sample{Type: "recordset_lookup", Duration: time.Second, ErrKind: designate.ErrKindMismatch})
	for _, kind := range kinds[:2] {
		c.RecordReadiness(metrics.Readiness{Type: kind, Duration: 3 * time.Second, OK: true})
	}
	path, err := run.Write(t.TempDir(), &run.Record{RunID: "a1b2c3d4", Service: "designate", Scenario: "small", Metrics: c.Aggregate(2 * time.Second)})
	if err != nil {
		t.Fatalf("seeding a record: %v", err)
	}
	report := func(format string) string {
		t.Helper()
		out, err := execRoot(t, "designate", "report", "--run", path, "--format", format)
		if err != nil {
			t.Fatalf("designate report --format %s: %v", format, err)
		}
		return out
	}

	rows := map[string]int{}
	table := report("table")
	for line := range strings.Lines(table) {
		if fields := strings.Fields(line); len(fields) > 0 {
			rows[fields[0]]++
		}
	}
	// zone and recordset also have a row under time to ready.
	for name, want := range map[string]int{"overall": 1, "zone": 2, "recordset": 2, "recordset_lookup": 1, "mismatch": 1} {
		if rows[name] != want {
			t.Errorf("the table has %d rows for %q, want %d:\n%s", rows[name], name, want, table)
		}
	}

	var agg metrics.Aggregate
	if err := json.Unmarshal([]byte(report("json")), &agg); err != nil {
		t.Fatalf("the JSON report does not parse: %v", err)
	}
	if n, failed := opCount(agg, "recordset_lookup"); n != 2 || failed != 1 {
		t.Errorf("JSON counts %d lookups, %d failed; want 2, 1", n, failed)
	}

	records, err := csv.NewReader(strings.NewReader(report("csv"))).ReadAll()
	if err != nil {
		t.Fatalf("the CSV report does not parse: %v", err)
	}
	html := report("html")
	if !strings.Contains(strings.ToLower(html), "<html") {
		t.Errorf("the HTML report is no page:\n%s", html)
	}
	for _, kind := range kinds {
		if !slices.ContainsFunc(records, func(r []string) bool { return r[0] == kind }) {
			t.Errorf("the CSV report has no row for %q: %v", kind, records)
		}
		if !strings.Contains(html, kind) {
			t.Errorf("the HTML report does not name %q", kind)
		}
	}
}

func TestDesignateRejectsForeignRecord(t *testing.T) {
	path, err := run.Write(t.TempDir(), &run.Record{RunID: "bar00001", Service: "barbican"})
	if err != nil {
		t.Fatalf("seeding a barbican record: %v", err)
	}
	for _, verb := range []string{"status", "cleanup"} {
		_, err := execRoot(t, "designate", verb, "--run", path)
		wantError(t, err, `run record is for service "barbican", not "designate"`)
	}
}

// TestDesignateExport scrapes each command that records while it runs: its
// operations are exported with their kind and under service=designate.
func TestDesignateExport(t *testing.T) {
	for name, build := range map[string]func(*globalOptions) *cobra.Command{
		"apply": newDesignateApplyCmd, "chaos": newDesignateChaosCmd, "monitor": newDesignateMonitorCmd,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeDesignateCloud(t)
			t.Chdir(t.TempDir())
			opts := &globalOptions{osCloud: "tenant-ci", concurrency: 1, timeout: time.Second, listenAddress: "127.0.0.1:0", healthStallTimeout: time.Minute}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var (
				mu      sync.Mutex
				creates int
				scraped string
			)
			f.fault = func(r *http.Request) (int, string) {
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/recordsets") {
					return 0, ""
				}
				mu.Lock()
				defer mu.Unlock()
				if creates++; creates != 2 {
					return 0, ""
				}
				defer cancel()
				resp, err := http.Get("http://" + opts.server.Addr() + "/metrics")
				if err != nil {
					t.Errorf("scraping: %v", err)
					return 0, ""
				}
				defer func() { _ = resp.Body.Close() }()
				body, _ := io.ReadAll(resp.Body)
				scraped = string(body)
				return 0, ""
			}
			cmd := build(opts)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			args := []string{"--scenario", writeScenario(t, sampleDesignateScenarioYAML)}
			if name == "chaos" {
				args = append(args, "--duration", "1m", "--min-interval", "1ms", "--max-interval", "5ms")
			}
			cmd.SetArgs(args)
			_ = cmd.ExecuteContext(ctx) // the interrupted apply fails, the others end well

			mu.Lock()
			defer mu.Unlock()
			for _, kind := range []string{"zone", "recordset"} {
				var found bool
				for line := range strings.Lines(scraped) {
					found = found || (strings.HasPrefix(line, "dizzy_operation_duration_seconds_count{") &&
						strings.Contains(line, `kind="`+kind+`"`) && strings.Contains(line, `operation="create"`) && strings.Contains(line, `service="designate"`))
				}
				if !found {
					t.Errorf("no %s create series with service=designate in %d bytes of metrics", kind, len(scraped))
				}
			}
		})
	}
}
