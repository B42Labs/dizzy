package designate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/B42Labs/dizzy/internal/designate/dnstest"
	"github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/resource"
)

const nsPath = "/v2/zones/z1/nameservers"

// listing is the answer that names hosts as the nameservers of a zone.
func listing(hosts ...string) reply {
	var items []string
	for i, h := range hosts {
		items = append(items, fmt.Sprintf(`{"hostname":%q,"priority":%d}`, h, i+1))
	}
	return list("nameservers", items...)
}

// resolving makes each name of hosts resolve to its addresses until the test
// ends, an address to itself, and every other name fail. A test that calls it
// must not run in parallel, but its subtests may.
func resolving(t *testing.T, hosts map[string][]string) {
	t.Helper()
	prev := resolveNameserver
	t.Cleanup(func() { resolveNameserver = prev })
	resolveNameserver = func(_ context.Context, ns Nameserver) ([]netip.AddrPort, error) {
		if ip, err := netip.ParseAddr(ns.Host); err == nil {
			return []netip.AddrPort{netip.AddrPortFrom(ip, ns.Port)}, nil
		}
		if len(hosts[ns.Host]) > 0 && ns.Port != 53 {
			t.Errorf("a listed nameserver is asked on port %d, want 53", ns.Port)
		}
		var addrs []netip.AddrPort
		for _, a := range hosts[ns.Host] {
			addrs = append(addrs, netip.MustParseAddrPort(a))
		}
		if len(addrs) == 0 {
			return nil, &net.DNSError{Err: "no such host", Name: ns.Host, IsNotFound: true}
		}
		return addrs, nil
	}
}

// failTime is how long a lookup that is meant to fail gets, and shortQueries lets
// several queries without an answer time out within it. Both leave a loaded
// machine enough time for a query that is answered.
const failTime = 600 * time.Millisecond

// shortQueries shrinks the timeout of a query until the test ends, and the
// backoff as fastPolls does. A test that calls it must not run in parallel, but
// its subtests may.
func shortQueries(t *testing.T) context.Context {
	t.Helper()
	prev := exchangeTimeout
	exchangeTimeout = failTime / 4
	t.Cleanup(func() { exchangeTimeout = prev })
	return fastPolls(t)
}

// answers returns the DNS records of rs under the name of rs1.
func answers(t *testing.T, rs plan.Recordset) []dnsmessage.Resource {
	t.Helper()
	out, err := dnstest.Answers(recordsetName, rs)
	if err != nil {
		t.Fatalf("Answers: %v", err)
	}
	return out
}

// serving answers every query with the records of rs.
func serving(t *testing.T, rs plan.Recordset) dnstest.Handler {
	records := answers(t, rs)
	return func(q dnsmessage.Message, _ string) []dnsmessage.Message {
		return []dnsmessage.Message{dnstest.Reply(q, records...)}
	}
}

func silent(dnsmessage.Message, string) []dnsmessage.Message { return nil }

// closedPort returns an address of this host nobody listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	return conn.LocalAddr().String()
}

// lookup runs LookupRecordset for plannedRS as rs1 in the zone z1.
func lookup(ctx context.Context, c *Client, active time.Time) error {
	return c.LookupRecordset(ctx, rs1, "z1", plannedRS, active)
}

func TestParseNameservers(t *testing.T) {
	for value, want := range map[string]string{
		"ns1.example.org":    "ns1.example.org:53",
		"NS1.example.org.":   "ns1.example.org.:53",
		"ns1.example.org:54": "ns1.example.org:54",
		"192.0.2.1":          "192.0.2.1:53",
		"192.0.2.1:65535":    "192.0.2.1:65535",
		"2001:db8::1":        "[2001:db8::1]:53",
		"2001:DB8:0::1":      "[2001:db8::1]:53",
		"[2001:db8::1]:1":    "[2001:db8::1]:1",
		"[2001:db8::1]":      "[2001:db8::1]:53",
		"fe80::1%Eth0":       "[fe80::1%Eth0]:53",
		"[fe80::1%Eth0]:54":  "[fe80::1%Eth0]:54",
	} {
		got, err := ParseNameservers([]string{value})
		if err != nil || len(got) != 1 || got[0].String() != want {
			t.Errorf("ParseNameservers(%q) = %v, %v, want %s", value, got, err, want)
		}
	}
	for value, want := range map[string]string{
		"":                  "empty host",
		":53":               "empty host",
		"[]:53":             "empty host",
		"ns1:0":             `port "0"`,
		"ns1:65536":         `port "65536"`,
		"ns1:x":             `port "x"`,
		"ns1:-1":            `port "-1"`,
		"ns1:":              `port ""`,
		"[2001:db8::1]:0":   `port "0"`,
		"[2001:db8::1":      "want host",
		"2001:db8::1]:53":   "want host",
		"a:b:c":             "want host",
		"[2001:db8::1]:5:3": "want host",
	} {
		got, err := ParseNameservers([]string{"ns1", value})
		if err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("%q: ", value)) || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseNameservers(%q) = %v, %v, want an error that names the value and %q", value, got, err, want)
		}
	}

	got, err := ParseNameservers([]string{"ns2", "ns1:53", "NS2:53", "ns1", "ns1:54", "::1", "[0:0::1]:53"})
	if err != nil || fmt.Sprint(got) != "[ns2:53 ns1:53 ns1:54 [::1]:53]" {
		t.Errorf("ParseNameservers() with repeated servers = %v, %v, want each once, in order", got, err)
	}
	if got, err := ParseNameservers(nil); err != nil || got != nil {
		t.Errorf("ParseNameservers(nil) = %v, %v, want none", got, err)
	}
}

// TestLookupAsksEveryNameserver asserts every lookup asks every server of the
// zone a plain query, that concurrent lookups list the servers once, and that
// deleting the zone drops the list.
func TestLookupAsksEveryNameserver(t *testing.T) {
	ctx := fastPolls(t)
	plain := func(q dnsmessage.Message, network string) []dnsmessage.Message {
		if q.RecursionDesired || len(q.Additionals) != 0 || q.Response {
			t.Errorf("query %+v asks for recursion or carries EDNS", q)
		}
		return serving(t, plannedRS)(q, network)
	}
	ns1, ns2 := dnstest.New(t, plain), dnstest.New(t, plain)
	resolving(t, map[string][]string{"ns1.example.org.": {ns1.Addr()}, "ns2.example.org.": {ns2.Addr()}})
	f := newFakeAPI(t, map[string][]reply{
		"GET " + nsPath:      {listing("ns1.example.org.", "ns2.example.org.")},
		"DELETE " + zonePath: {{202, foundZone}},
	})
	c, m := f.client(t)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := lookup(ctx, c, time.Now()); err != nil {
				t.Errorf("LookupRecordset() = %v, want nil", err)
			}
		})
	}
	wg.Wait()
	f.wantRequests(t, "GET "+nsPath)
	want := slices.Repeat([]dnstest.Query{{Name: recordsetName, Type: dnsmessage.TypeA, Network: "udp"}}, 5)
	for i, ns := range []*dnstest.Server{ns1, ns2} {
		if got := ns.Queries(); !slices.Equal(got, want) {
			t.Errorf("nameserver %d got %v, want one query per lookup", i+1, got)
		}
	}
	if got, want := sampled(m), "nameserver 1/0 recordset_lookup 5/0"; got != want {
		t.Errorf("samples = %q, want %q", got, want)
	}

	if err := c.DeleteZone(ctx, zone); err != nil {
		t.Fatal(err)
	}
	if err := lookup(ctx, c, time.Now()); err != nil {
		t.Errorf("LookupRecordset() after the delete = %v, want nil", err)
	}
	f.wantRequests(t, "GET "+nsPath, "DELETE "+zonePath, "GET "+nsPath)
}

// TestLookupLateMatch asserts a server is asked until it serves the planned
// records, that the sample runs from ACTIVE to the last match, and that a server
// that matched is not asked again.
func TestLookupLateMatch(t *testing.T) {
	ctx := fastPolls(t)
	old := plannedRS
	old.TTL = 60
	var asked atomic.Int32
	var switched atomic.Int64
	late := dnstest.New(t, func(q dnsmessage.Message, network string) []dnsmessage.Message {
		if asked.Add(1) < 5 {
			return serving(t, old)(q, network)
		}
		switched.Store(time.Now().UnixNano())
		return serving(t, plannedRS)(q, network)
	})
	early := dnstest.New(t, serving(t, plannedRS))
	resolving(t, map[string][]string{"ns1.": {late.Addr()}, "ns2.": {early.Addr()}})
	c, m := newFakeAPI(t, map[string][]reply{"GET " + nsPath: {listing("ns1.", "ns2.")}}).client(t)

	active := time.Now().Add(-time.Minute)
	if err := lookup(ctx, c, active); err != nil {
		t.Fatalf("LookupRecordset() = %v, want nil", err)
	}
	most := time.Since(active)
	if n := len(early.Queries()); n != 1 {
		t.Errorf("the server that matched at once was asked %d times, want once", n)
	}
	for _, s := range m.Aggregate(time.Second).ByType {
		if s.Type != LabelLookup {
			continue
		}
		if least := time.Unix(0, switched.Load()).Sub(active); s.Latency.Max < least.Truncate(time.Microsecond) || s.Latency.Max > most {
			t.Errorf("lookup took %v, want between %v and %v", s.Latency.Max, least, most)
		}
	}
	if got, want := sampled(m), "nameserver 1/0 recordset_lookup 1/0"; got != want {
		t.Errorf("samples = %q, want %q", got, want)
	}
}

// TestLookupRecordsUnderItsOwnType asserts a lookup is told apart from the API
// calls in the collector by its type and in the live export by its operation.
func TestLookupRecordsUnderItsOwnType(t *testing.T) {
	ctx := fastPolls(t)
	ns := dnstest.New(t, serving(t, plannedRS))
	resolving(t, map[string][]string{"ns1.": {ns.Addr()}})
	c, m := newFakeAPI(t, map[string][]reply{"GET " + nsPath: {listing("ns1.")}}).client(t)
	reader := export(t, c)
	if err := lookup(ctx, c, time.Now()); err != nil {
		t.Fatalf("LookupRecordset() = %v, want nil", err)
	}
	if got, want := exportedOperations(t, reader), []string{"nameserver/list", "recordset/lookup"}; !slices.Equal(got, want) {
		t.Errorf("exported %q, want %q", got, want)
	}
	if got, want := sampled(m), "nameserver 1/0 recordset_lookup 1/0"; got != want {
		t.Errorf("samples = %q, want %q", got, want)
	}
}

// TestLookupMatch asserts records of every type match in any order, whatever the
// spelling of a host name and however a server splits a TXT value, and that
// records of another name or type do not count.
func TestLookupMatch(t *testing.T) {
	for _, tc := range []struct {
		typ     string
		records []string
		served  func([]dnsmessage.Resource) []dnsmessage.Resource // nil for as planned
	}{
		{"A", []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}, func(rs []dnsmessage.Resource) []dnsmessage.Resource {
			other := rs[0]
			other.Header.Name = dnsmessage.MustNewName("other.example.")
			alias := dnsmessage.Resource{Header: rs[0].Header, Body: &dnsmessage.CNAMEResource{CNAME: other.Header.Name}}
			rs[1].Header.Name = dnsmessage.MustNewName(strings.ToUpper(recordsetName))
			return []dnsmessage.Resource{alias, rs[2], other, rs[0], rs[1]}
		}},
		{"AAAA", []string{"2001:db8::1", "2001:DB8:0::2"}, nil},
		{"CNAME", []string{"target.example."}, func(rs []dnsmessage.Resource) []dnsmessage.Resource {
			rs[0].Body = &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName("Target.EXAMPLE.")}
			return rs
		}},
		{"MX", []string{"10 mx1.example.", "20 mx2.example."}, nil},
		{"SRV", []string{"1 2 3 srv.example."}, nil},
		{"TXT", []string{`"one string in two"`, `"another"`}, func(rs []dnsmessage.Resource) []dnsmessage.Resource {
			rs[0].Body = &dnsmessage.TXTResource{TXT: []string{"one string", " in two"}}
			return rs
		}},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			ctx := fastPolls(t)
			want := plan.Recordset{Name: rs1.Logical, Type: tc.typ, TTL: 300, Records: tc.records}
			records := answers(t, want)
			if tc.served != nil {
				records = tc.served(records)
			}
			ns := dnstest.New(t, func(q dnsmessage.Message, _ string) []dnsmessage.Message {
				return []dnsmessage.Message{dnstest.Reply(q, records...)}
			})
			servers, err := ParseNameservers([]string{ns.Addr()})
			if err != nil {
				t.Fatal(err)
			}
			c := New(newFakeAPI(t, nil).service(t, projectToken), testRun, metrics.NewCollector(), Options{Nameservers: servers})
			if err := c.LookupRecordset(ctx, rs1, "z1", want, time.Now()); err != nil {
				t.Errorf("LookupRecordset() = %v, want nil", err)
			}
			if n := len(ns.Queries()); n != 1 {
				t.Errorf("%d queries, want a match with the first", n)
			}
		})
	}
}

// TestLookupMismatch asserts a server that answers but never serves the planned
// data until the deadline is a mismatch, whatever a second one does, and that the
// error names each failing server with what it answered last.
func TestLookupMismatch(t *testing.T) {
	shortQueries(t)
	hosts := map[string][]string{"good.": {dnstest.New(t, serving(t, plannedRS)).Addr()}}
	resolving(t, hosts)
	planned := "A recordset " + recordsetName + ", planned 192.0.2.1 (TTL 300), 192.0.2.2 (TTL 300): "
	with := func(ttl int, records ...string) dnstest.Handler {
		return serving(t, plan.Recordset{Type: "A", TTL: ttl, Records: records})
	}
	header := func(change func(*dnsmessage.Message)) dnstest.Handler {
		return func(q dnsmessage.Message, _ string) []dnsmessage.Message {
			m := dnstest.Reply(q)
			change(&m)
			return []dnsmessage.Message{m}
		}
	}
	rcode := func(code dnsmessage.RCode) dnstest.Handler {
		return header(func(m *dnsmessage.Message) { m.RCode = code })
	}
	for name, tc := range map[string]struct {
		handler dnstest.Handler
		want    string
	}{
		"wrong record":     {with(300, "192.0.2.1", "192.0.2.9"), "192.0.2.1 (TTL 300), 192.0.2.9 (TTL 300)"},
		"wrong TTL":        {with(299, "192.0.2.1", "192.0.2.2"), "192.0.2.1 (TTL 299), 192.0.2.2 (TTL 299)"},
		"missing record":   {with(300, "192.0.2.2"), "192.0.2.2 (TTL 300)"},
		"one record twice": {with(300, "192.0.2.1", "192.0.2.1"), "192.0.2.1 (TTL 300), 192.0.2.1 (TTL 300)"},
		"extra record":     {with(300, "192.0.2.1", "192.0.2.2", "192.0.2.3"), "192.0.2.1 (TTL 300), 192.0.2.2 (TTL 300), 192.0.2.3 (TTL 300)"},
		"no record":        {with(300), "no such record"},
		"not authoritative": {header(func(m *dnsmessage.Message) { m.Authoritative = false }),
			"no such record, not authoritative"},
		"NXDOMAIN": {rcode(dnsmessage.RCodeNameError), "NXDOMAIN"},
		"SERVFAIL": {rcode(dnsmessage.RCodeServerFailure), "SERVFAIL"},
		"REFUSED": {header(func(m *dnsmessage.Message) {
			m.RCode, m.Authoritative = dnsmessage.RCodeRefused, false
		}), "REFUSED, not authoritative"},
		"REFUSED without the question": {header(func(m *dnsmessage.Message) {
			m.RCode, m.Questions = dnsmessage.RCodeRefused, nil
		}), "REFUSED"},
		"an unknown code": {rcode(9), "9"},
	} {
		t.Run(name, func(t *testing.T) {
			hosts[name] = []string{dnstest.New(t, tc.handler).Addr()}
			t.Parallel()
			c, m := newFakeAPI(t, map[string][]reply{"GET " + nsPath: {listing(name, "good.")}}).client(t)
			err := lookup(deadline(t, failTime), c, time.Now())
			want := ErrMismatch.Error() + ": " + planned + name + ":53 answered " + tc.want
			if !errors.Is(err, ErrMismatch) || err.Error() != want {
				t.Errorf("LookupRecordset() = %v, want %q", err, want)
			}
			if got, want := sampled(m), "nameserver 1/0 recordset_lookup 1/1 mismatch=1"; got != want {
				t.Errorf("samples = %q, want %q", got, want)
			}
		})
	}

	t.Run("beside a silent server", func(t *testing.T) {
		var asked atomic.Int32
		once := dnstest.New(t, func(q dnsmessage.Message, network string) []dnsmessage.Message {
			if asked.Add(1) > 1 {
				return nil
			}
			return with(299, "192.0.2.1")(q, network)
		})
		hosts["ns1."], hosts["ns2."] = []string{dnstest.New(t, silent).Addr()}, []string{once.Addr()}
		hosts["ns3."] = hosts["ns1."] // the mismatch counts before and after a silent server
		t.Parallel()
		c, m := newFakeAPI(t, map[string][]reply{"GET " + nsPath: {listing("ns1.", "ns2.", "ns3.")}}).client(t)
		err := lookup(deadline(t, failTime), c, time.Now())
		if !errors.Is(err, ErrMismatch) || errors.Is(err, ErrNoAnswer) || !strings.Contains(err.Error(), "ns1.:53 never answered (") ||
			!strings.Contains(err.Error(), "ns2.:53 answered 192.0.2.1 (TTL 299)") || strings.Contains(err.Error(), noAnswerHint) {
			t.Errorf("LookupRecordset() = %v, want a mismatch that names both servers", err)
		}
		if got, want := sampled(m), "nameserver 1/0 recordset_lookup 1/1 mismatch=1"; got != want {
			t.Errorf("samples = %q, want %q", got, want)
		}
	})
}

// TestLookupNoAnswer asserts a server that never answers is told apart from one
// that answers wrongly, with its last network error, and that the error names
// --nameserver only when the run did not pass it.
func TestLookupNoAnswer(t *testing.T) {
	shortQueries(t)
	hosts := map[string][]string{}
	resolving(t, hosts)
	malformed, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = malformed.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			_, from, err := malformed.ReadFrom(buf)
			if err != nil {
				return
			}
			// The query's own ID, marked as a response, and nothing that parses.
			_, _ = malformed.WriteTo(append(buf[:2:2], 0x84, 0, 0, 1, 0, 9, 0xff), from)
		}
	}()
	for name, tc := range map[string]struct {
		addrs []string // none for a name that does not resolve
		want  string
	}{
		"silent":             {[]string{dnstest.New(t, silent).Addr()}, "i/o timeout"},
		"refused port":       {[]string{closedPort(t)}, "connection refused"},
		"unresolvable name":  {nil, "no such host"},
		"malformed packets":  {[]string{malformed.LocalAddr().String()}, "i/o timeout"},
		"every address dead": {[]string{closedPort(t), closedPort(t)}, "connection refused"},
	} {
		hosts[name] = tc.addrs
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, m := newFakeAPI(t, map[string][]reply{"GET " + nsPath: {listing(name)}}).client(t)
			err := lookup(deadline(t, failTime), c, time.Now())
			if !errors.Is(err, ErrNoAnswer) || !strings.Contains(err.Error(), recordsetName) || !strings.Contains(err.Error(), name+":53 never answered (") ||
				!strings.Contains(err.Error(), tc.want) || !strings.HasSuffix(err.Error(), noAnswerHint) {
				t.Errorf("LookupRecordset() = %v, want no answer with %q and the hint", err, tc.want)
			}
			if got, want := sampled(m), "nameserver 1/0 recordset_lookup 1/1 no_answer=1"; got != want {
				t.Errorf("samples = %q, want %q", got, want)
			}
		})
	}
	t.Run("with --nameserver", func(t *testing.T) {
		t.Parallel()
		c, _ := newFakeAPI(t, nil).client(t)
		c.nameservers = []Nameserver{{Host: "nowhere.", Port: 54}}
		err := lookup(deadline(t, failTime), c, time.Now())
		if !errors.Is(err, ErrNoAnswer) || !strings.Contains(err.Error(), "nowhere.:54 never answered (") || strings.Contains(err.Error(), noAnswerHint) {
			t.Errorf("LookupRecordset() = %v, want no answer without the hint", err)
		}
	})
}

// TestLookupTruncatedUsesTCP asserts a truncated answer is asked for again over
// TCP, and that a server whose TCP side stays silent has not answered.
func TestLookupTruncatedUsesTCP(t *testing.T) {
	truncating := func(overTCP dnstest.Handler) dnstest.Handler {
		return func(q dnsmessage.Message, network string) []dnsmessage.Message {
			if network == "tcp" {
				return overTCP(q, network)
			}
			m := dnstest.Reply(q, answers(t, plannedRS)[:1]...)
			m.Truncated = true
			return []dnsmessage.Message{m}
		}
	}
	shortQueries(t)
	ns := dnstest.New(t, truncating(serving(t, plannedRS)))
	resolving(t, map[string][]string{"ns1.": {ns.Addr()}})
	c, _ := newFakeAPI(t, map[string][]reply{"GET " + nsPath: {listing("ns1.")}}).client(t)
	if err := lookup(deadline(t, 5*time.Second), c, time.Now()); err != nil {
		t.Errorf("LookupRecordset() = %v, want nil", err)
	}
	want := []dnstest.Query{{Name: recordsetName, Type: dnsmessage.TypeA, Network: "udp"}, {Name: recordsetName, Type: dnsmessage.TypeA, Network: "tcp"}}
	if got := ns.Queries(); !slices.Equal(got, want) {
		t.Errorf("queries = %v, want %v", got, want)
	}

	ns = dnstest.New(t, truncating(silent))
	resolving(t, map[string][]string{"ns1.": {ns.Addr()}})
	if err := lookup(deadline(t, failTime), c, time.Now()); !errors.Is(err, ErrNoAnswer) || !strings.Contains(err.Error(), "read tcp") {
		t.Errorf("LookupRecordset() with a silent TCP side = %v, want no answer with its network error", err)
	}
}

// TestLookupSkipsStrayPackets asserts a packet that does not answer the query is
// skipped, and the one after it is read.
func TestLookupSkipsStrayPackets(t *testing.T) {
	ctx := fastPolls(t)
	other := plannedRS
	other.Records = []string{"192.0.2.66"}
	strays := answers(t, other)
	ns := dnstest.New(t, func(q dnsmessage.Message, _ string) []dnsmessage.Message {
		var out []dnsmessage.Message
		for _, change := range []func(*dnsmessage.Message){
			func(m *dnsmessage.Message) { m.ID++ },
			func(m *dnsmessage.Message) { m.Response = false },
			func(m *dnsmessage.Message) {
				m.Questions = []dnsmessage.Question{{Name: dnsmessage.MustNewName("other.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}}
			},
			func(m *dnsmessage.Message) {
				m.Questions = []dnsmessage.Question{{Name: q.Questions[0].Name, Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET}}
			},
		} {
			m := dnstest.Reply(q, strays...)
			change(&m)
			out = append(out, m)
		}
		return append(out, dnstest.Reply(q, answers(t, plannedRS)...))
	})
	resolving(t, map[string][]string{"ns1.": {ns.Addr()}})
	c, _ := newFakeAPI(t, map[string][]reply{"GET " + nsPath: {listing("ns1.")}}).client(t)
	if err := lookup(ctx, c, time.Now()); err != nil {
		t.Errorf("LookupRecordset() = %v, want nil", err)
	}
	if n := len(ns.Queries()); n != 1 {
		t.Errorf("%d queries, want the first to find its answer behind the strays", n)
	}
}

// TestParseReply asserts which packets count as an answer, among them one cut
// off in the middle of a record, which only its header marks as truncated.
func TestParseReply(t *testing.T) {
	q, err := newQuery(recordsetName, plannedRS)
	if err != nil {
		t.Fatal(err)
	}
	pack := func(cut int, change func(*dnsmessage.Message)) []byte {
		m := dnstest.Reply(dnsmessage.Message{Header: dnsmessage.Header{ID: 7}, Questions: []dnsmessage.Question{q.question}}, answers(t, plannedRS)...)
		change(&m)
		packet, err := m.Pack()
		if err != nil {
			t.Fatal(err)
		}
		return packet[:len(packet)-cut]
	}
	for name, tc := range map[string]struct {
		packet  []byte
		want    bool
		records int
	}{
		"answer":                   {pack(0, func(*dnsmessage.Message) {}), true, 2},
		"cut off":                  {pack(3, func(*dnsmessage.Message) {}), false, 0},
		"cut off and marked so":    {pack(3, func(m *dnsmessage.Message) { m.Truncated = true }), true, 0},
		"error without a question": {pack(0, func(m *dnsmessage.Message) { m.Questions, m.Answers, m.RCode = nil, nil, dnsmessage.RCodeRefused }), true, 0},
		"no question":              {pack(0, func(m *dnsmessage.Message) { m.Questions = nil }), false, 0},
		"two questions":            {pack(0, func(m *dnsmessage.Message) { m.Questions = append(m.Questions, m.Questions...) }), false, 0},
		"another class":            {pack(0, func(m *dnsmessage.Message) { m.Questions[0].Class = dnsmessage.ClassCHAOS }), false, 0},
		"half a header":            {[]byte{0, 7, 0x84}, false, 0},
		"half a question":          {pack(0, func(m *dnsmessage.Message) { m.Answers = nil })[:20], false, 0},
	} {
		reply, ok := q.parse(7, tc.packet)
		if ok != tc.want || ok && len(q.records(reply)) != tc.records {
			t.Errorf("parse(%s) = %+v, %v, want %v with %d records", name, reply, ok, tc.want, tc.records)
		}
	}
}

// TestDescribe asserts an error renders the records of each type as Designate
// writes them.
func TestDescribe(t *testing.T) {
	for typ, value := range map[string]string{
		"A": "192.0.2.1", "AAAA": "2001:db8::1", "CNAME": "a.example.", "MX": "10 mx.example.", "SRV": "1 2 3 srv.example.", "TXT": `"some text"`,
	} {
		q, err := newQuery(recordsetName, plan.Recordset{Type: typ, TTL: 60, Records: []string{value}})
		if got, want := q.describe(q.want), value+" (TTL 60)"; err != nil || got != want {
			t.Errorf("describe(%s) = %q, %v, want %q", typ, got, err, want)
		}
	}
}

// TestLookupTriesEveryAddress asserts the addresses of one name are one server:
// they are asked in order until one answers, and that one comes first in the next
// round.
func TestLookupTriesEveryAddress(t *testing.T) {
	ctx := shortQueries(t)
	old := plannedRS
	old.TTL = 60
	var asked atomic.Int32
	second := dnstest.New(t, func(q dnsmessage.Message, network string) []dnsmessage.Message {
		if asked.Add(1) < 3 {
			return serving(t, old)(q, network)
		}
		return serving(t, plannedRS)(q, network)
	})
	first, third := dnstest.New(t, silent), dnstest.New(t, silent)
	resolving(t, map[string][]string{"ns1.": {first.Addr(), second.Addr(), third.Addr()}})
	c, _ := newFakeAPI(t, map[string][]reply{"GET " + nsPath: {listing("ns1.")}}).client(t)
	if err := lookup(ctx, c, time.Now()); err != nil {
		t.Errorf("LookupRecordset() = %v, want nil", err)
	}
	if a, b, c := len(first.Queries()), len(second.Queries()), len(third.Queries()); a != 1 || b != 3 || c != 0 {
		t.Errorf("the addresses got %d, %d, and %d queries, want 1, 3, and 0", a, b, c)
	}
}

// TestLookupResolvesOnce asserts a lookup resolves a name until that succeeds and
// keeps the addresses for its later rounds, so a resolver that fails in between
// does not pass for a nameserver that serves the wrong data.
func TestLookupResolvesOnce(t *testing.T) {
	ctx := fastPolls(t)
	old := plannedRS
	old.TTL = 60
	var asked atomic.Int32
	s := dnstest.New(t, func(q dnsmessage.Message, network string) []dnsmessage.Message {
		if asked.Add(1) < 3 {
			return serving(t, old)(q, network)
		}
		return serving(t, plannedRS)(q, network)
	})
	resolving(t, map[string][]string{"ns1.": {s.Addr()}})
	var resolved int
	succeed := resolveNameserver
	resolveNameserver = func(ctx context.Context, ns Nameserver) ([]netip.AddrPort, error) {
		if resolved++; resolved != 2 {
			return nil, &net.DNSError{Err: "server misbehaving", Name: ns.Host, IsTemporary: true}
		}
		return succeed(ctx, ns)
	}
	c, _ := newFakeAPI(t, map[string][]reply{"GET " + nsPath: {listing("ns1.")}}).client(t)
	if err := lookup(ctx, c, time.Now()); err != nil {
		t.Errorf("LookupRecordset() = %v, want nil", err)
	}
	if n := len(s.Queries()); resolved != 2 || n != 3 {
		t.Errorf("the name was resolved %d times and its server asked %d times, want 2 and 3", resolved, n)
	}
}

// TestLookupWithoutNameservers asserts an empty list fails at once, says so, and
// is asked for again by the next lookup.
func TestLookupWithoutNameservers(t *testing.T) {
	ctx := fastPolls(t)
	ns := dnstest.New(t, serving(t, plannedRS))
	resolving(t, map[string][]string{"ns1.": {ns.Addr()}})
	f := newFakeAPI(t, map[string][]reply{"GET " + nsPath: {listing(), {200, "null"}, listing("ns1.")}})
	c, m := f.client(t)
	for range 2 {
		err := lookup(ctx, c, time.Now())
		if !errors.Is(err, ErrNoAnswer) || !strings.Contains(err.Error(), "Designate lists no nameserver for zone z1") || !strings.HasSuffix(err.Error(), noAnswerHint) {
			t.Errorf("LookupRecordset() = %v, want no answer that says the zone has no nameserver", err)
		}
	}
	if ctx.Err() != nil {
		t.Error("the lookup waited for its deadline, want it to fail at once")
	}
	if err := lookup(ctx, c, time.Now()); err != nil {
		t.Errorf("LookupRecordset() once the zone has a nameserver = %v, want nil", err)
	}
	if got, want := sampled(m), "nameserver 3/0 recordset_lookup 3/2 no_answer=2"; got != want {
		t.Errorf("samples = %q, want %q", got, want)
	}
}

// TestLookupListingFailure asserts a failed nameserver listing is an ordinary API
// error, which the retry policy can act on, and not a lookup.
func TestLookupListingFailure(t *testing.T) {
	ctx := fastPolls(t)
	ns := dnstest.New(t, serving(t, plannedRS))
	resolving(t, map[string][]string{"ns1.": {ns.Addr()}})
	c, m := newFakeAPI(t, map[string][]reply{"GET " + nsPath: {unavailable, listing("ns1.")}}).client(t)
	if err := lookup(ctx, c, time.Now()); !IsRetryable(err) {
		t.Errorf("LookupRecordset() = %v, want the retryable 503", err)
	}
	if got, want := sampled(m), "nameserver 1/1 http_503=1"; got != want {
		t.Errorf("samples = %q, want %q", got, want)
	}
	if err := lookup(ctx, c, time.Now()); err != nil {
		t.Errorf("second LookupRecordset() = %v, want nil", err)
	}

	// A lookup whose context ended while another one held the zone asks nothing.
	done, cancel := context.WithCancel(t.Context())
	cancel()
	f := newFakeAPI(t, nil)
	c, m = f.client(t)
	if err := lookup(done, c, time.Now()); !errors.Is(err, context.Canceled) || sampled(m) != "" {
		t.Errorf("LookupRecordset() on a canceled context = %v with samples %q, want context.Canceled and none", err, sampled(m))
	}
	f.wantRequests(t)
}

// TestLookupCanceled asserts an interrupt ends a lookup at once, although its
// server is silent, and counts as neither kind of failure.
func TestLookupCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ns := dnstest.New(t, func(dnsmessage.Message, string) []dnsmessage.Message { cancel(); return nil })
	resolving(t, map[string][]string{"ns1.": {ns.Addr()}})
	c, m := newFakeAPI(t, map[string][]reply{"GET " + nsPath: {listing("ns1.")}}).client(t)
	start := time.Now()
	if err := lookup(ctx, c, start); err != context.Canceled {
		t.Errorf("LookupRecordset() = %v, want context.Canceled", err)
	}
	if took := time.Since(start); took >= exchangeTimeout {
		t.Errorf("LookupRecordset() returned after %v, want it not to wait for the query", took)
	}
	if got, want := sampled(m), "nameserver 1/0 recordset_lookup 1/1 canceled=1"; got != want {
		t.Errorf("samples = %q, want %q", got, want)
	}
}

// TestLookupInvalidName asserts a name that is no DNS name is an error, although
// a valid plan never holds one.
func TestLookupInvalidName(t *testing.T) {
	c, _ := newFakeAPI(t, nil).client(t)
	c.nameservers = []Nameserver{{Host: "127.0.0.1", Port: 53}}
	long := resource.Resource{Kind: KindRecordset, Name: strings.Repeat("a", 256)}
	if err := c.LookupRecordset(t.Context(), long, "z1", plannedRS, time.Now()); err == nil || errKind(err) != "other" {
		t.Errorf("LookupRecordset() = %v, want an error that is neither a mismatch nor no answer", err)
	}
	broken := plannedRS
	broken.Records = []string{"x"}
	if err := c.LookupRecordset(t.Context(), rs1, "z1", broken, time.Now()); err == nil || errKind(err) != "other" {
		t.Errorf("LookupRecordset() = %v, want an error that is neither a mismatch nor no answer", err)
	}
}

// TestResolveNameserver asserts an address needs no resolver and keeps its port
// and its zone, without which a link-local address cannot be dialed.
func TestResolveNameserver(t *testing.T) {
	for host, want := range map[string]string{
		"127.0.0.1": "127.0.0.1:5353", "::1": "[::1]:5353", "fe80::1%Eth0": "[fe80::1%Eth0]:5353",
	} {
		got, err := resolveNameserver(t.Context(), Nameserver{Host: host, Port: 5353})
		if err != nil || len(got) != 1 || got[0].String() != want {
			t.Errorf("resolveNameserver(%s) = %v, %v, want %s", host, got, err, want)
		}
	}
}
