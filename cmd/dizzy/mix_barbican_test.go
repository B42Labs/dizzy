package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2"

	"github.com/B42Labs/dizzy/internal/barbican"
	"github.com/B42Labs/dizzy/internal/chaos"
	"github.com/B42Labs/dizzy/internal/chaos/novagraph"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/mix"
	mixplan "github.com/B42Labs/dizzy/internal/mix/plan"
	"github.com/B42Labs/dizzy/internal/nova"
	"github.com/B42Labs/dizzy/internal/octavia"
	"github.com/B42Labs/dizzy/internal/resource"
	"github.com/B42Labs/dizzy/internal/run"
	"github.com/B42Labs/dizzy/scenarios"
)

// TestMixRejectsBarbicanAlone confirms the commands that read a scenario refuse
// barbican without octavia before they send a request.
func TestMixRejectsBarbicanAlone(t *testing.T) {
	url, requests := fakeKeystoneLog(t, "p1", nil)
	tenantClouds(t, url)
	data, err := scenarios.Files.ReadFile("mix/small.yaml")
	if err != nil {
		t.Fatalf("reading shipped profile: %v", err)
	}
	path := writeScenario(t, string(data))
	want := `opt-in service "barbican" gives the gardener persona's load balancers TLS listeners and needs opt-in service "octavia", which services does not list`
	for _, args := range [][]string{
		{"mix", "generate"},
		{"mix", "chaos", "--os-cloud", "tenant-ci"},
		{"mix", "cleanup", "--os-cloud", "tenant-ci", "--run-id", "x"},
	} {
		_, err := execRoot(t, append(args, "--scenario", path, "--set", "services=barbican")...)
		if err == nil || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("%s = %v, want an error ending in %q", strings.Join(args, " "), err, want)
		}
	}
	if got := requests(); len(got) != 0 {
		t.Errorf("requests = %q, want none", got)
	}
}

// tlsCloud starts a cloud whose catalog has every service a gardener lane with
// octavia and barbican uses, and points clouds.yaml discovery at it under the
// name tenant-ci. kv answers the requests below /key-manager, and every other
// request is answered with the JSON body bodies holds for its "<method> <path>",
// or else with 404.
func tlsCloud(t *testing.T, kv http.Handler, bodies map[string]string) {
	t.Helper()
	mux := http.NewServeMux()
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	mux.HandleFunc("POST /v3/auth/tokens", func(w http.ResponseWriter, _ *http.Request) {
		var catalog []string
		for service, path := range map[string]string{
			"compute": "/compute/v2.1/", "network": "/network/v2.0/", "block-storage": "/block-storage/v3/", "image": "/image/v2/",
			"load-balancer": "/load-balancer/", "key-manager": "/key-manager/",
		} {
			catalog = append(catalog, fmt.Sprintf(`{"type":%q,"endpoints":[{"interface":"public","region":"RegionOne","url":%q}]}`, service, ts.URL+path))
		}
		w.Header().Set("X-Subject-Token", "tok")
		writeKeyManagerJSON(w, http.StatusCreated, fmt.Sprintf(`{"token":{"expires_at":"2030-01-01T00:00:00Z","project":{"id":"p1"},"catalog":[%s]}}`, strings.Join(catalog, ",")))
	})
	mux.HandleFunc("GET /key-manager/{$}", func(w http.ResponseWriter, _ *http.Request) {
		writeKeyManagerJSON(w, http.StatusMultipleChoices, `{"versions":{"values":[{"id":"v1","status":"stable"}]}}`)
	})
	mux.HandleFunc("GET /load-balancer/{$}", func(w http.ResponseWriter, _ *http.Request) {
		writeKeyManagerJSON(w, http.StatusOK, `{"versions":[{"id":"v2.0","status":"SUPPORTED"},{"id":"v2.27","status":"CURRENT"}]}`)
	})
	mux.Handle("/key-manager/v1/", http.StripPrefix("/key-manager", kv))
	for pattern, body := range bodies {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) { writeKeyManagerJSON(w, http.StatusOK, body) })
	}
	tenantClouds(t, ts.URL+"/v3")
}

// barbicanLane returns the gardener lane the compute binding left, its previous
// handles logging into log.
func barbicanLane(log *octaviaCallLog) *mix.Lane {
	l := (&previousHandles{log: log}).lane()
	l.Config, l.Collector = chaos.Config{Classify: novagraph.Classify}, metrics.NewCollector()
	return l
}

// tlsPersona is the gardener persona of the shipped small profile with its
// port-443 listener naming a certificate and the given service user.
func tlsPersona(t *testing.T, serviceUser string) *mixplan.Persona {
	t.Helper()
	ps, _ := gardenerOctaviaPersona(t)
	ps.Octavia.Listeners[1].Certificate, ps.Octavia.ServiceUser = "crt-0001", serviceUser
	return ps
}

// TestBuildMixLaneBindsBarbican confirms the binding fails on a catalog without
// a key-manager endpoint and names the persona and the service, that a
// cleanup-only gardener lane binds with an authentication and the version
// lookup alone, and that the CI and the Legacy lane bind nothing.
func TestBuildMixLaneBindsBarbican(t *testing.T) {
	opts := &globalOptions{timeout: time.Second, concurrency: 2}

	t.Run("no key-manager endpoint", func(t *testing.T) {
		newFakeOctaviaCloud(t, nil)
		in := mixLaneInput{name: "gardener", runID: "mix00001-gardener", services: []string{"octavia", "barbican"}}
		err := bindMixServices(context.Background(), opts, in, "oct", barbicanLane(&octaviaCallLog{}), mixServices)
		if want := `persona "gardener": opt-in service "barbican": creating key-manager client: `; err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("bindMixServices = %v, want an error starting with %q", err, want)
		}
	})

	compute := []string{"POST /v3/auth/tokens"}
	for _, tc := range []struct {
		name     string
		services []string
		want     []string
	}{
		{"gardener", []string{"barbican"}, append(slices.Clone(compute), "POST /v3/auth/tokens", "GET /key-manager/")},
		{"ci", []string{"barbican", "octavia"}, compute},
		{"legacy", []string{"barbican", "octavia"}, compute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, requests := fakeKeystoneLog(t, "p1", nil)
			tenantClouds(t, url)
			in := mixLaneInput{name: tc.name, cloud: "tenant-ci", runID: "mix00001-" + tc.name, overall: metrics.NewCollector(), services: tc.services}
			if _, err := buildMixLane(context.Background(), opts, in); err != nil {
				t.Fatalf("buildMixLane: %v", err)
			}
			if got := requests(); !slices.Equal(got, tc.want) {
				t.Errorf("requests = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestBindMixBarbicanWithoutCertificates confirms a persona whose plan has no
// frontend, or none with a certificate, is refused before the quota read.
func TestBindMixBarbicanWithoutCertificates(t *testing.T) {
	plain, _ := gardenerOctaviaPersona(t)
	for name, ps := range map[string]*mixplan.Persona{
		"no frontend":        {Name: "gardener", Nova: plain.Nova},
		"only TCP listeners": plain,
	} {
		t.Run(name, func(t *testing.T) {
			kv := &fakeKeyManager{t: t}
			tlsCloud(t, kv, nil)
			in := mixLaneInput{name: "gardener", runID: "run1234-gardener", persona: ps}
			err := bindMixBarbican(context.Background(), &globalOptions{timeout: time.Second}, &in, "tenant-ci", barbicanLane(&octaviaCallLog{}))
			if want := "the persona's plan has no TLS listener"; err == nil || err.Error() != want {
				t.Errorf("bindMixBarbican = %v, want %q", err, want)
			}
			if in.certificates != nil || len(kv.log()) != 0 {
				t.Errorf("store %v after the requests %q, want none of either", in.certificates, kv.log())
			}
		})
	}
}

// TestBindMixBarbicanQuota confirms the binding refuses a project whose quota
// cannot hold a secret per certificate, and that a project with room and one
// whose quota read is denied bind: the lane gets the certificate store and the
// quota label, and one line names what was bound. Nothing is written.
func TestBindMixBarbicanQuota(t *testing.T) {
	quotaErr := fmt.Errorf("creating secret %q: %w", "crt-0001", barbican.ErrQuota)
	for _, tc := range []struct {
		name, user string
		status     int
		body       string
		wantErr    string
		wantLogs   []string
	}{
		{"no room", "", http.StatusOK, `{"quotas":{"secrets":0}}`,
			"plan exceeds project quota; raise these quotas before applying: secrets need 1, quota 0", nil},
		{"room", "u-octavia", http.StatusOK, `{"quotas":{"secrets":1}}`, "", []string{
			`msg="opt-in service bound" service=barbican persona=gardener run=run1234-gardener certificates=1 grant=true`,
		}},
		{"read denied", "", http.StatusForbidden, `{"code":403}`, "", []string{
			`level=WARN msg="quota pre-check skipped: quota read denied"`,
			`msg="opt-in service bound" service=barbican persona=gardener run=run1234-gardener certificates=1 grant=false`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			kv := &fakeKeyManager{t: t, quotaStatus: tc.status, quotaBody: tc.body}
			tlsCloud(t, kv, nil)
			l := barbicanLane(&octaviaCallLog{})
			in := mixLaneInput{name: "gardener", runID: "run1234-gardener", persona: tlsPersona(t, tc.user)}
			err := bindMixBarbican(context.Background(), &globalOptions{timeout: time.Second}, &in, "tenant-ci", l)
			if got := kv.log(); !slices.Equal(got, []string{"GET /v1/quotas"}) {
				t.Errorf("requests = %q, want the quota read alone", got)
			}
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Errorf("bindMixBarbican = %v, want %q", err, tc.wantErr)
				}
				if in.certificates != nil {
					t.Error("the refused binding left a certificate store")
				}
				return
			}
			if err != nil {
				t.Fatalf("bindMixBarbican: %v", err)
			}
			if in.certificates == nil {
				t.Error("the binding left no certificate store")
			}
			if got := l.Config.Classify(quotaErr); got != "quota" {
				t.Errorf("classifier labels a Barbican quota error %q, want quota", got)
			}
			for _, want := range tc.wantLogs {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("logs = %q, want a line containing %q", logs.String(), want)
				}
			}
		})
	}
}

// TestBindMixServicesTLSFrontend confirms the two binders work together: listed
// Octavia first, the persona's lane still gets a certificate node, and the TLS
// listener waits for it.
func TestBindMixServicesTLSFrontend(t *testing.T) {
	ps := tlsPersona(t, "")
	_, rolling := gardenerOctaviaPersona(t)
	store := &barbican.Client{}
	kinds := map[string]mixService{
		"octavia": mixServices["octavia"],
		"barbican": {persona: "gardener", rank: mixServices["barbican"].rank, bind: func(_ context.Context, _ *globalOptions, in *mixLaneInput, _ string, _ *mix.Lane) error {
			in.certificates = store
			return nil
		}},
	}
	newFakeOctaviaCloud(t, map[string]octaviaReply{"GET " + octaviaQuotaPath: {http.StatusOK, octaviaTightQuota}})
	l := barbicanLane(&octaviaCallLog{})
	l.Nodes = rolling
	in := mixLaneInput{name: "gardener", runID: "run1234-gardener", persona: ps, services: []string{"octavia", "barbican"}}
	if err := bindMixServices(context.Background(), &globalOptions{timeout: time.Second}, in, "oct", l, kinds); err != nil {
		t.Fatalf("bindMixServices: %v", err)
	}
	parents := map[string][]string{}
	for _, n := range l.Nodes {
		parents[n.Key] = n.Parents
	}
	if got := parents["crt-0001"]; !slices.Equal(got, []string{"lb-0001"}) {
		t.Errorf("certificate node has the parents %q, want [lb-0001]", got)
	}
	if got := parents["lsn-0002"]; !slices.Equal(got, []string{"lb-0001", "crt-0001"}) {
		t.Errorf("TLS listener node has the parents %q, want [lb-0001 crt-0001]", got)
	}
}

func TestMixBarbicanClassify(t *testing.T) {
	classify := mixOctaviaClassify(mixBarbicanClassify(novagraph.Classify))
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"barbican quota", fmt.Errorf("creating secret %q: %w", "crt-0001", barbican.ErrQuota), "quota"},
		{"octavia provisioning", fmt.Errorf("waiting for load balancer lb1: %w", octavia.ErrProvisioning), "provisioning_error"},
		{"deadline", context.DeadlineExceeded, novagraph.Classify(context.DeadlineExceeded)},
		{"nil", nil, novagraph.Classify(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classify(tc.err); got != tc.want {
				t.Errorf("classify(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

// loggingBarbicanCleaner is a fake barbicanexec.Cleaner that logs every call
// into log as "<op> <kind> <id or run>". Its secret listing returns secrets, or
// fails with listErr when it is set, and every delete fails with deleteErr when
// that is set. The run has no container and no order.
type loggingBarbicanCleaner struct {
	log                *octaviaCallLog
	secrets            []resource.Resource
	listErr, deleteErr error
}

func (c *loggingBarbicanCleaner) ListContainersByRun(_ context.Context, runID string) ([]resource.Resource, error) {
	c.log.add("list container " + runID)
	return nil, nil
}

func (c *loggingBarbicanCleaner) ListOrdersByRun(_ context.Context, runID string) (orders, secrets []resource.Resource, err error) {
	c.log.add("list order " + runID)
	return nil, nil, nil
}

func (c *loggingBarbicanCleaner) ListSecretsByRun(_ context.Context, runID string) ([]resource.Resource, error) {
	c.log.add("list secret " + runID)
	return c.secrets, c.listErr
}

func (c *loggingBarbicanCleaner) Delete(_ context.Context, r resource.Resource) error {
	c.log.add("delete " + string(r.Kind) + " " + r.ID)
	return c.deleteErr
}

// barbicanObserveLogger returns an observe function that logs each call into
// log as "barbican observe <kind>" and reports ACTIVE.
func barbicanObserveLogger(log *octaviaCallLog) func(context.Context, resource.Resource) (string, bool, error) {
	return func(_ context.Context, r resource.Resource) (string, bool, error) {
		log.add("barbican observe " + string(r.Kind))
		return "ACTIVE", true, nil
	}
}

// TestTeardownOrderWithBothServices confirms that, in whichever order services
// lists the two, the wrapped Cleanup deletes the load balancers and waits until
// they are gone, then deletes the secrets, and runs the compute teardown last,
// counting all three.
func TestTeardownOrderWithBothServices(t *testing.T) {
	const runID = "run1234-gardener"
	recorded := []resource.Resource{
		{Kind: octavia.KindLoadBalancer, Logical: "lb-0001", ID: "lb1"},
		{Kind: barbican.KindSecret, Logical: "crt-0001", ID: "sec1"},
		{Kind: nova.KindServer, Logical: "srv-0001", ID: "s1"},
	}
	for _, services := range [][]string{{"barbican", "octavia"}, {"octavia", "barbican"}} {
		t.Run(strings.Join(services, ","), func(t *testing.T) {
			log := &octaviaCallLog{}
			l := (&previousHandles{log: log, cleaned: 3}).lane()
			kinds := map[string]mixService{
				"barbican": {persona: "gardener", rank: mixServices["barbican"].rank, bind: func(_ context.Context, _ *globalOptions, _ *mixLaneInput, _ string, l *mix.Lane) error {
					extendBarbicanLane(l, &loggingBarbicanCleaner{log: log}, barbicanObserveLogger(log), runID, 2)
					return nil
				}},
				"octavia": {persona: "gardener", rank: mixServices["octavia"].rank, bind: func(_ context.Context, _ *globalOptions, _ *mixLaneInput, _ string, l *mix.Lane) error {
					extendOctaviaLane(l, &loggingOctaviaCleaner{log: log}, octaviaObserveLogger(log), runID, 2, time.Second)
					return nil
				}},
			}
			in := mixLaneInput{name: "gardener", runID: runID, services: services}
			if err := bindMixServices(context.Background(), &globalOptions{}, in, "tenant", l, kinds); err != nil {
				t.Fatalf("bindMixServices: %v", err)
			}

			n, err := l.Cleanup(context.Background(), recorded)
			if n != 5 || err != nil {
				t.Errorf("Cleanup = %d, %v, want 5 (a load balancer, a secret and 3 of the previous cleanup), nil", n, err)
			}
			want := []string{
				"list loadbalancer " + runID, "delete loadbalancer lb1", "wait loadbalancer lb1",
				"list container " + runID, "list order " + runID, "list secret " + runID, "delete secret sec1",
				"previous cleanup lb1,sec1,s1",
			}
			if !slices.Equal(log.list(), want) {
				t.Errorf("calls = %q, want %q", log.list(), want)
			}
		})
	}
}

// TestExtendBarbicanLaneCleanup confirms the wrapped Cleanup deletes the
// discovered and the recorded secrets and then runs the previous Cleanup, also
// when the secret stage finds nothing, finds its secrets gone, or fails; that a
// secret already gone is neither an error nor counted; and that both stages'
// errors come back joined.
func TestExtendBarbicanLaneCleanup(t *testing.T) {
	const runID = "run1234-gardener"
	secret := func(id string) resource.Resource { return resource.Resource{Kind: barbican.KindSecret, ID: id} }
	list := []string{"list container " + runID, "list order " + runID, "list secret " + runID}
	kvBoom, novaBoom := errors.New("kv boom"), errors.New("nova boom")
	gone := fmt.Errorf("deleting secret: %w", gophercloud.ErrUnexpectedResponseCode{Actual: http.StatusNotFound})

	for _, tc := range []struct {
		name         string
		cleaner      loggingBarbicanCleaner
		previousErr  error
		recorded     []resource.Resource
		wantN        int
		wantErrs     []error
		wantCalls    []string
		wantPrevious string
	}{
		{"nothing stored", loggingBarbicanCleaner{}, nil, nil, 3, nil, list, "previous cleanup "},
		{"discovered and recorded", loggingBarbicanCleaner{secrets: []resource.Resource{secret("sec1")}}, nil, []resource.Resource{secret("sec1"), secret("sec2")},
			5, nil, append(slices.Clone(list), "delete secret sec1", "delete secret sec2"), "previous cleanup sec1,sec2"},
		{"already gone", loggingBarbicanCleaner{deleteErr: gone}, nil, []resource.Resource{secret("sec1")},
			3, nil, append(slices.Clone(list), "delete secret sec1"), "previous cleanup sec1"},
		{"secret stage fails", loggingBarbicanCleaner{listErr: kvBoom}, nil, []resource.Resource{secret("sec1")},
			3, []error{kvBoom}, list, "previous cleanup sec1"},
		{"both fail", loggingBarbicanCleaner{listErr: kvBoom}, novaBoom, nil,
			3, []error{kvBoom, novaBoom}, list, "previous cleanup "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &octaviaCallLog{}
			l := (&previousHandles{log: log, cleaned: 3, cleanupErr: tc.previousErr}).lane()
			tc.cleaner.log = log
			extendBarbicanLane(l, &tc.cleaner, barbicanObserveLogger(log), runID, 2)

			n, err := l.Cleanup(context.Background(), tc.recorded)
			if n != tc.wantN || (err != nil) != (len(tc.wantErrs) > 0) {
				t.Errorf("Cleanup = %d, %v, want %d and the errors %v", n, err, tc.wantN, tc.wantErrs)
			}
			for _, want := range tc.wantErrs {
				if !errors.Is(err, want) {
					t.Errorf("Cleanup = %v, want it to carry %q", err, want)
				}
			}
			calls := log.list()
			last := len(calls) - 1
			if calls[last] != tc.wantPrevious {
				t.Errorf("last call = %q, want %q", calls[last], tc.wantPrevious)
			}
			before := slices.Sorted(slices.Values(calls[:last]))
			if want := slices.Sorted(slices.Values(tc.wantCalls)); !slices.Equal(before, want) {
				t.Errorf("calls before the previous cleanup = %q, want %q in any order", before, want)
			}
		})
	}
}

// TestExtendBarbicanLaneLeaked confirms the wrapped Leaked adds the secrets
// still listed to the previous count and returns the previous error unchanged,
// and that a failing listing returns its error without the previous check.
func TestExtendBarbicanLaneLeaked(t *testing.T) {
	left := []resource.Resource{{Kind: barbican.KindSecret, ID: "sec1"}, {Kind: barbican.KindSecret, ID: "sec2"}}

	t.Run("secrets left", func(t *testing.T) {
		log := &octaviaCallLog{}
		prevErr := errors.New("leak check listing server groups: boom")
		l := (&previousHandles{log: log, leaked: 1, leakErr: prevErr}).lane()
		extendBarbicanLane(l, &loggingBarbicanCleaner{log: log, secrets: left}, barbicanObserveLogger(log), "run1234-gardener", 2)
		if n, err := l.Leaked(context.Background()); n != 3 || err != prevErr {
			t.Errorf("Leaked = %d, %v, want 3 and the previous error unchanged", n, err)
		}
	})

	t.Run("listing fails", func(t *testing.T) {
		log := &octaviaCallLog{}
		boom := errors.New("boom")
		l := (&previousHandles{log: log, leaked: 1}).lane()
		extendBarbicanLane(l, &loggingBarbicanCleaner{log: log, listErr: boom}, barbicanObserveLogger(log), "run1234-gardener", 2)
		n, err := l.Leaked(context.Background())
		if want := "leak check listing secrets: boom"; n != 0 || !errors.Is(err, boom) || err.Error() != want {
			t.Errorf("Leaked = %d, %v, want 0 and %q", n, err, want)
		}
		if slices.Contains(log.list(), "previous leaked") {
			t.Errorf("calls = %q, want no previous leak check", log.list())
		}
	})
}

// TestMixStatusShowsCertificateSecret drives mix status over a record of a
// gardener persona with both services and two certificates: it reads the secrets
// from Barbican, the TLS listener from Octavia and the server from Nova, and
// shows the deleted secret as gone.
func TestMixStatusShowsCertificateSecret(t *testing.T) {
	tlsCloud(t, http.NotFoundHandler(), map[string]string{
		"GET /key-manager/v1/secrets/sec1":              `{"status":"ACTIVE","name":"dizzy-mix00001-gardener-crt-0001"}`,
		"GET /load-balancer/v2.0/lbaas/listeners/lsn-2": `{"listener":{"id":"lsn-2","provisioning_status":"PENDING_UPDATE"}}`,
		"GET /compute/v2.1/servers/s1":                  `{"server":{"id":"s1","status":"SHUTOFF"}}`,
	})
	path, err := run.Write(t.TempDir(), &run.Record{
		RunID: "mix00001", Service: "mix", Services: []string{"octavia", "barbican"}, Created: []resource.Resource{
			{Kind: barbican.KindSecret, Logical: "crt-0001", ID: "sec1", Persona: "gardener"},
			{Kind: barbican.KindSecret, Logical: "crt-0002", ID: "sec2", Persona: "gardener"},
			{Kind: octavia.KindListener, Logical: "lsn-0002", ID: "lsn-2", Persona: "gardener"},
			{Kind: nova.KindServer, Logical: "srv-0001", ID: "s1", Persona: "gardener"},
		},
		Personas: []run.PersonaStats{{Name: "gardener", Cloud: "tenant-ci", RunID: "mix00001-gardener"}},
	})
	if err != nil {
		t.Fatalf("writing mix record: %v", err)
	}
	out, err := execRoot(t, "mix", "status", "--run", path)
	if err != nil {
		t.Fatalf("mix status: %v", err)
	}
	for logical, state := range map[string]string{"crt-0001": "ACTIVE", "crt-0002": "gone", "lsn-0002": "PENDING_UPDATE", "srv-0001": "SHUTOFF"} {
		line := ""
		for l := range strings.Lines(out) {
			if strings.HasPrefix(l, logical+" ") {
				line = l
			}
		}
		if !strings.Contains(line, state) {
			t.Errorf("status line of %s = %q, want state %s in\n%s", logical, line, state, out)
		}
	}
}
