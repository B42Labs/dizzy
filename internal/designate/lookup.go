package designate

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/B42Labs/dizzy/internal/designate/plan"
	"github.com/B42Labs/dizzy/internal/metrics"
	"github.com/B42Labs/dizzy/internal/resource"
)

// KindNameserver is the kind the listing of a zone's nameservers is recorded
// under. dizzy creates none.
const KindNameserver resource.Kind = "nameserver"

// LabelLookup is the metrics "type" label of a lookup. The collector has no
// operation, so under KindRecordset delays of seconds would mix with API
// latencies of milliseconds in the run record and in report. The live export
// tells them apart by its operation and keeps KindRecordset.
const LabelLookup = "recordset_lookup"

// The error kinds of a failed lookup. The classifier and the chaos command,
// which fails a run on them, name these values.
const (
	ErrKindMismatch = "mismatch"
	ErrKindNoAnswer = "no_answer"
)

// ErrMismatch is the sentinel a lookup wraps when a nameserver answered but did
// not serve the planned records and TTL before the deadline.
var ErrMismatch = errors.New("designate: nameserver does not serve the planned records")

// ErrNoAnswer is the sentinel a lookup wraps when a nameserver never answered
// before the deadline, or the zone has none.
var ErrNoAnswer = errors.New("designate: no answer from a nameserver")

// noAnswerHint ends the error of a lookup without an answer when the run takes
// the nameservers from Designate, which may name hosts only the cloud can reach.
const noAnswerHint = "pass --nameserver when this host cannot resolve or reach the zone's nameservers"

// defaultPort is the port of a nameserver that names none.
const defaultPort = 53

// Nameserver is a DNS server a lookup asks.
type Nameserver struct {
	Host string // a host name or an IP address
	Port uint16
}

// String returns the nameserver as host:port, an IPv6 address in brackets.
func (ns Nameserver) String() string {
	return net.JoinHostPort(ns.Host, strconv.Itoa(int(ns.Port)))
}

// Options configures the lookups of a Client.
type Options struct {
	// Nameservers are the servers every lookup asks instead of the zone's own.
	// They must be authoritative, because a caching resolver counts the TTL down.
	// Empty asks the nameservers Designate lists for the zone.
	Nameservers []Nameserver
}

// ParseNameservers parses the values of --nameserver: a host name or an IPv4
// address with or without a port, a bare IPv6 address, or [IPv6]:port. The
// default port is 53. A server given twice is kept once. An empty host and a port
// outside 1 to 65535 are refused.
func ParseNameservers(values []string) ([]Nameserver, error) {
	var out []Nameserver
	for _, value := range values {
		ns, err := parseNameserver(value)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", value, err)
		}
		if !slices.Contains(out, ns) {
			out = append(out, ns)
		}
	}
	return out, nil
}

// parseNameserver parses one value of ParseNameservers. It lower-cases a host
// name and shortens an IPv6 address, so two spellings of one server are equal.
func parseNameserver(value string) (Nameserver, error) {
	if addr, err := netip.ParseAddr(value); err == nil {
		return Nameserver{Host: addr.String(), Port: defaultPort}, nil
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil { // the port may just be missing
		host, port, err = net.SplitHostPort(value + ":" + strconv.Itoa(defaultPort))
	}
	if err != nil {
		return Nameserver{}, errors.New("want host, host:port, or [IPv6]:port")
	}
	if host == "" {
		return Nameserver{}, errors.New("empty host")
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return Nameserver{}, fmt.Errorf("port %q is not a number from 1 to 65535", port)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return Nameserver{Host: addr.String(), Port: uint16(n)}, nil // the zone of an address keeps its case
	}
	return Nameserver{Host: strings.ToLower(host), Port: uint16(n)}, nil
}

// LookupRecordset asks every nameserver of the zone zoneID, or those of Options,
// for the recordset r until each serves the records and the TTL of want. It
// records one sample, which runs from active, the moment Designate reported the
// recordset ACTIVE, to the last nameserver's matching answer or to the end of the
// failed lookup.
//
// At the end of ctx it returns an ErrMismatch error when a nameserver answered
// but never matched, and otherwise an ErrNoAnswer error when one never answered,
// naming every failing server. A zone without nameservers is an ErrNoAnswer at
// once. A canceled ctx returns ctx.Err(). A failed listing of the nameservers is
// an ordinary API error, which may be retryable, and records no lookup sample.
func (c *Client) LookupRecordset(ctx context.Context, r resource.Resource, zoneID string, want plan.Recordset, active time.Time) error {
	servers := c.nameservers
	if len(servers) == 0 {
		var err error
		if servers, err = c.zoneNameservers(ctx, zoneID); err != nil {
			return fmt.Errorf("listing the nameservers of zone %s: %w", zoneID, err)
		}
	}
	matched, err := c.lookup(ctx, r, zoneID, want, servers)
	d, ek := matched.Sub(active), errKind(err)
	c.metrics.Record(metrics.Sample{Type: LabelLookup, Duration: d, Success: err == nil, ErrKind: ek})
	c.tel.RecordOperation(ctx, string(KindRecordset), "lookup", d, ek)
	return err
}

// listedServers holds the nameservers of one zone once Designate listed them.
// Its mutex makes the first lookup in a zone ask while the others wait.
type listedServers struct {
	mu      sync.Mutex
	servers []Nameserver
}

// zoneNameservers returns the nameservers Designate lists for the zone zoneID,
// recording the call under nameserver/list. It asks once per zone: a failed or
// empty listing is not kept, so the next lookup asks again. gophercloud has no
// binding for it.
func (c *Client) zoneNameservers(ctx context.Context, zoneID string) ([]Nameserver, error) {
	c.mu.Lock()
	z := c.listed[zoneID]
	if z == nil {
		z = &listedServers{}
		c.listed[zoneID] = z
	}
	c.mu.Unlock()

	z.mu.Lock()
	defer z.mu.Unlock()
	if len(z.servers) > 0 {
		return z.servers, nil
	}
	// ctx may have ended while another lookup held the lock.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var body struct {
		Nameservers []struct {
			Hostname string `json:"hostname"`
		} `json:"nameservers"`
	}
	err := c.timed(ctx, KindNameserver, "list", func(ctx context.Context) error {
		_, err := c.gc.Get(ctx, c.gc.ServiceURL("zones", zoneID, "nameservers"), &body, nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, ns := range body.Nameservers {
		z.servers = append(z.servers, Nameserver{Host: ns.Hostname, Port: defaultPort})
	}
	return z.servers, nil
}

// lookup is LookupRecordset without the nameserver listing and the sample. It
// asks all servers at once and returns when the last of them matched, or when it
// gave up.
func (c *Client) lookup(ctx context.Context, r resource.Resource, zoneID string, want plan.Recordset, servers []Nameserver) (time.Time, error) {
	if len(servers) == 0 {
		return time.Now(), fmt.Errorf("%w: recordset %s: Designate lists no nameserver for zone %s; %s", ErrNoAnswer, r.Name, zoneID, noAnswerHint)
	}
	q, err := newQuery(r.Name, want)
	if err != nil {
		return time.Now(), fmt.Errorf("looking up recordset %s: %w", r.Name, err)
	}
	outcomes := make([]outcome, len(servers))
	var wg sync.WaitGroup
	for i, ns := range servers {
		wg.Go(func() { outcomes[i] = q.askUntilMatch(ctx, ns) })
	}
	wg.Wait()

	var (
		last     time.Time
		failed   []string
		sentinel error
	)
	for i, o := range outcomes {
		switch {
		case !o.matched.IsZero():
			if o.matched.After(last) {
				last = o.matched
			}
		case o.answer != "":
			sentinel = ErrMismatch
			failed = append(failed, fmt.Sprintf("%s answered %s", servers[i], o.answer))
		default:
			if sentinel == nil {
				sentinel = ErrNoAnswer
			}
			failed = append(failed, fmt.Sprintf("%s never answered (%s)", servers[i], o.failure))
		}
	}
	if len(failed) == 0 {
		return last, nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return time.Now(), ctx.Err()
	}
	err = fmt.Errorf("%w: %s recordset %s, planned %s: %s", sentinel, want.Type, r.Name, q.describe(q.want), strings.Join(failed, "; "))
	if sentinel == ErrNoAnswer && len(c.nameservers) == 0 {
		err = fmt.Errorf("%w; %s", err, noAnswerHint)
	}
	return time.Now(), err
}

// answered is one record as a plan holds it or a nameserver serves it.
type answered struct {
	record plan.Record
	ttl    uint32
}

// query is the question of one lookup and the records that answer it.
type query struct {
	question dnsmessage.Question
	want     []answered
}

// questionTypes maps the types a plan can hold to their DNS codes.
var questionTypes = map[string]dnsmessage.Type{
	"A": dnsmessage.TypeA, "AAAA": dnsmessage.TypeAAAA, "CNAME": dnsmessage.TypeCNAME,
	"MX": dnsmessage.TypeMX, "SRV": dnsmessage.TypeSRV, "TXT": dnsmessage.TypeTXT,
}

// newQuery returns the query for the records of want under the full DNS name
// name.
func newQuery(name string, want plan.Recordset) (query, error) {
	owner, err := dnsmessage.NewName(name)
	if err != nil {
		return query{}, err
	}
	q := query{question: dnsmessage.Question{Name: owner, Type: questionTypes[want.Type], Class: dnsmessage.ClassINET}}
	for _, value := range want.Records {
		r, err := plan.ParseRecord(want.Type, value)
		if err != nil {
			return query{}, err
		}
		q.want = append(q.want, answered{r, uint32(want.TTL)})
	}
	return q, nil
}

// outcome is how one nameserver answered over a whole lookup.
type outcome struct {
	matched time.Time // when it served the planned records; zero if it never did
	answer  string    // what it answered last; empty if it never did
	failure string    // why the last query to it got no answer
}

// askUntilMatch asks ns until it serves the planned records or ctx ends, with
// the backoff of the waits between two rounds. It keeps the addresses of ns once
// they resolved, so the resolver of this host adds nothing to the later rounds.
func (q query) askUntilMatch(ctx context.Context, ns Nameserver) outcome {
	o := outcome{failure: "no answer in time"}
	var addrs []netip.AddrPort // the one that answered last comes first
	for backoff := pollInitial; ; backoff = nextBackoff(backoff) {
		var reply dnsmessage.Message
		var err error
		if len(addrs) == 0 {
			addrs, err = resolveNameserver(ctx, ns)
		}
		if err == nil {
			reply, err = q.ask(ctx, addrs)
		}
		switch {
		case err == nil:
			got := q.records(reply)
			if q.matches(got) {
				o.matched = time.Now()
				return o
			}
			o.answer = q.describeReply(reply, got)
		case !ended(ctx):
			o.failure = err.Error()
		}
		if !sleep(ctx, backoff) {
			return o
		}
	}
}

// ended reports whether ctx is done or its deadline has passed. A dial fails on a
// passed deadline a moment before ctx itself is done, and that timeout says
// nothing about the server.
func ended(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() != nil || ok && !time.Now().Before(deadline)
}

// resolveNameserver returns the addresses of ns through the resolver of this
// host. It is a variable because the names Designate lists are always asked on
// port 53: a test replaces it to reach its server on another port.
var resolveNameserver = func(ctx context.Context, ns Nameserver) ([]netip.AddrPort, error) {
	// LookupNetIP would drop the zone of a link-local address.
	if addr, err := netip.ParseAddr(ns.Host); err == nil {
		return []netip.AddrPort{netip.AddrPortFrom(addr, ns.Port)}, nil
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", ns.Host)
	addrs := make([]netip.AddrPort, len(ips))
	for i, ip := range ips {
		addrs[i] = netip.AddrPortFrom(ip.Unmap(), ns.Port)
	}
	return addrs, err
}

// ask sends the query once to the nameserver with the addresses addrs. They are
// asked in order until one answers, which then moves to the front. A truncated
// reply is asked for again over TCP.
func (q query) ask(ctx context.Context, addrs []netip.AddrPort) (dnsmessage.Message, error) {
	err := errors.New("the name has no address")
	for i, addr := range addrs {
		var reply dnsmessage.Message
		reply, err = q.exchange(ctx, "udp", addr)
		if err == nil && reply.Truncated {
			reply, err = q.exchange(ctx, "tcp", addr)
		}
		if err == nil {
			copy(addrs[1:i+1], addrs[:i])
			addrs[0] = addr
			return reply, nil
		}
	}
	return dnsmessage.Message{}, err
}

// exchangeTimeout bounds one query to one address over one network. It is a
// variable so tests can shrink it.
var exchangeTimeout = 2 * time.Second

// exchange sends the query to addr over network, without recursion and without
// EDNS, and returns the first packet that answers it. The end of ctx ends it at
// once, so a silent server does not hold up an interrupt.
func (q query) exchange(ctx context.Context, network string, addr netip.AddrPort) (dnsmessage.Message, error) {
	ctx, cancel := context.WithTimeout(ctx, exchangeTimeout)
	defer cancel()
	conn, err := new(net.Dialer).DialContext(ctx, network, addr.String())
	if err != nil {
		return dnsmessage.Message{}, err
	}
	defer func() { _ = conn.Close() }()
	// A deadline in the past ends a read as a close would, but with a timeout as
	// its error.
	defer context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })()

	id := uint16(rand.Uint32())
	msg := dnsmessage.Message{Header: dnsmessage.Header{ID: id}, Questions: []dnsmessage.Question{q.question}}
	packet, err := msg.Pack()
	if err != nil {
		return dnsmessage.Message{}, err
	}
	if network == "tcp" { // each message has its length in front
		packet = append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...)
	}
	if _, err := conn.Write(packet); err != nil {
		return dnsmessage.Message{}, err
	}
	buf := make([]byte, 65535)
	for {
		var n int
		if network == "tcp" {
			var length uint16
			if err := binary.Read(conn, binary.BigEndian, &length); err != nil {
				return dnsmessage.Message{}, err
			}
			n, err = io.ReadFull(conn, buf[:length])
		} else {
			n, err = conn.Read(buf)
		}
		if err != nil {
			return dnsmessage.Message{}, err
		}
		if reply, ok := q.parse(id, buf[:n]); ok {
			return reply, nil
		}
	}
}

// parse returns the reply packet holds and whether it answers the query with the
// given id. A packet with another ID or question, or one that does not parse,
// does not. A truncated reply is recognized by its header and returned without
// records, because it may be cut off in the middle of one. A server that refuses
// a query may leave out its question.
func (q query) parse(id uint16, packet []byte) (dnsmessage.Message, bool) {
	var p dnsmessage.Parser
	h, err := p.Start(packet)
	if err != nil || h.ID != id || !h.Response {
		return dnsmessage.Message{}, false
	}
	questions, err := p.AllQuestions()
	if err != nil {
		return dnsmessage.Message{}, false
	}
	refused := len(questions) == 0 && h.RCode != dnsmessage.RCodeSuccess
	if !refused && (len(questions) != 1 || !q.sameQuestion(questions[0])) {
		return dnsmessage.Message{}, false
	}
	if h.Truncated {
		return dnsmessage.Message{Header: h}, true
	}
	var reply dnsmessage.Message
	return reply, reply.Unpack(packet) == nil
}

// sameQuestion reports whether got is the question of the query. DNS names
// compare without regard to case.
func (q query) sameQuestion(got dnsmessage.Question) bool {
	return got.Type == q.question.Type && got.Class == q.question.Class && sameName(got.Name, q.question.Name)
}

func sameName(a, b dnsmessage.Name) bool { return strings.EqualFold(a.String(), b.String()) }

// records returns the records of the asked name and type in reply.
func (q query) records(reply dnsmessage.Message) []answered {
	var out []answered
	for _, a := range reply.Answers {
		if a.Header.Type != q.question.Type || a.Header.Class != q.question.Class || !sameName(a.Header.Name, q.question.Name) {
			continue
		}
		var r plan.Record
		switch b := a.Body.(type) {
		case *dnsmessage.AResource:
			r.Addr = netip.AddrFrom4(b.A)
		case *dnsmessage.AAAAResource:
			r.Addr = netip.AddrFrom16(b.AAAA)
		case *dnsmessage.CNAMEResource:
			r.Host = b.CNAME.String()
		case *dnsmessage.MXResource:
			r.Host, r.Priority = b.MX.String(), b.Pref
		case *dnsmessage.SRVResource:
			r.Host, r.Priority, r.Weight, r.Port = b.Target.String(), b.Priority, b.Weight, b.Port
		case *dnsmessage.TXTResource:
			r.Text = strings.Join(b.TXT, "")
		}
		r.Host = strings.ToLower(r.Host)
		out = append(out, answered{r, a.Header.TTL})
	}
	return out
}

// matches reports whether got are the planned records with the planned TTL, in
// any order.
func (q query) matches(got []answered) bool {
	left := slices.Clone(q.want)
	for _, a := range got {
		i := slices.Index(left, a)
		if i < 0 {
			return false
		}
		left = slices.Delete(left, i, i+1)
	}
	return len(left) == 0
}

// rcodes are the names of the response codes a nameserver commonly fails with.
var rcodes = map[dnsmessage.RCode]string{
	dnsmessage.RCodeFormatError: "FORMERR", dnsmessage.RCodeServerFailure: "SERVFAIL", dnsmessage.RCodeNameError: "NXDOMAIN",
	dnsmessage.RCodeNotImplemented: "NOTIMP", dnsmessage.RCodeRefused: "REFUSED",
}

// describeReply renders a reply that holds the records got for an error.
func (q query) describeReply(reply dnsmessage.Message, got []answered) string {
	text := q.describe(got)
	if reply.RCode != dnsmessage.RCodeSuccess {
		text = rcodes[reply.RCode]
		if text == "" {
			text = reply.RCode.String()
		}
	}
	if !reply.Authoritative {
		text += ", not authoritative"
	}
	return text
}

// describe renders records of the asked type for an error.
func (q query) describe(records []answered) string {
	if len(records) == 0 {
		return "no such record"
	}
	var parts []string
	for _, a := range records {
		text := a.record.Host
		switch q.question.Type {
		case dnsmessage.TypeA, dnsmessage.TypeAAAA:
			text = a.record.Addr.String()
		case dnsmessage.TypeMX:
			text = fmt.Sprintf("%d %s", a.record.Priority, a.record.Host)
		case dnsmessage.TypeSRV:
			text = fmt.Sprintf("%d %d %d %s", a.record.Priority, a.record.Weight, a.record.Port, a.record.Host)
		case dnsmessage.TypeTXT:
			text = strconv.Quote(a.record.Text)
		}
		parts = append(parts, fmt.Sprintf("%s (TTL %d)", text, a.ttl))
	}
	return strings.Join(parts, ", ")
}
