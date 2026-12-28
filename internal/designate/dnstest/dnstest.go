// Package dnstest runs a small DNS server on the loopback interface for the
// tests of dizzy's nameserver lookups, the way net/http/httptest runs an HTTP
// server. Only tests import it.
package dnstest

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/B42Labs/dizzy/internal/designate/plan"
)

// Handler answers the query q, which came in over network, "udp" or "tcp". The
// server sends the replies in order, and none means silence. The server calls it
// from several goroutines at once.
type Handler func(q dnsmessage.Message, network string) []dnsmessage.Message

// Query is one query a Server received.
type Query struct {
	Name    string
	Type    dnsmessage.Type
	Network string // "udp" or "tcp"
}

// Server is a DNS server that listens on UDP and TCP at the same port of
// 127.0.0.1.
type Server struct {
	t       testing.TB
	handler Handler
	udp     net.PacketConn
	tcp     net.Listener

	mu      sync.Mutex
	queries []Query
}

// New starts a server that answers through h until the test ends.
func New(t testing.TB, h Handler) *Server {
	t.Helper()
	s := &Server{t: t, handler: h}
	s.udp, s.tcp = listen(t)

	var wg sync.WaitGroup
	conns := make(map[net.Conn]struct{}) // the open TCP connections, under s.mu
	closed := false                      // under s.mu
	t.Cleanup(func() {
		_ = s.udp.Close()
		_ = s.tcp.Close()
		s.mu.Lock()
		closed = true
		for conn := range conns {
			_ = conn.Close()
		}
		s.mu.Unlock()
		wg.Wait()
	})
	wg.Go(func() {
		buf := make([]byte, 65535)
		for {
			n, from, err := s.udp.ReadFrom(buf)
			if err != nil {
				return
			}
			packet := slices.Clone(buf[:n])
			wg.Go(func() {
				for _, reply := range s.answer(packet, "udp") {
					_, _ = s.udp.WriteTo(reply, from)
				}
			})
		}
	})
	wg.Go(func() {
		for {
			conn, err := s.tcp.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			if closed {
				_ = conn.Close()
			}
			conns[conn] = struct{}{}
			s.mu.Unlock()
			wg.Go(func() {
				s.serveConn(conn)
				s.mu.Lock()
				delete(conns, conn)
				s.mu.Unlock()
			})
		}
	})
	return s
}

// listen returns a UDP and a TCP socket at the same free port of 127.0.0.1. It
// tries another port when another process holds the TCP side of the one UDP got.
func listen(t testing.TB) (net.PacketConn, net.Listener) {
	t.Helper()
	var err error
	for range 20 {
		var udp net.PacketConn
		if udp, err = net.ListenPacket("udp", "127.0.0.1:0"); err != nil {
			break
		}
		var tcp net.Listener
		if tcp, err = net.Listen("tcp", udp.LocalAddr().String()); err == nil {
			return udp, tcp
		}
		_ = udp.Close()
	}
	t.Fatalf("dnstest: no port is free for UDP and TCP: %v", err)
	return nil, nil
}

// serveConn answers the queries of one TCP connection, each of which has its
// length in front.
func (s *Server) serveConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	for {
		var length uint16
		if err := binary.Read(conn, binary.BigEndian, &length); err != nil {
			return
		}
		packet := make([]byte, length)
		if _, err := io.ReadFull(conn, packet); err != nil {
			return
		}
		for _, reply := range s.answer(packet, "tcp") {
			_, _ = conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(reply))), reply...))
		}
	}
}

// answer records the query in packet and returns the handler's replies to it,
// ready to send.
func (s *Server) answer(packet []byte, network string) [][]byte {
	var q dnsmessage.Message
	if err := q.Unpack(packet); err != nil || len(q.Questions) != 1 {
		s.t.Errorf("dnstest: malformed query over %s with %d question(s): %v", network, len(q.Questions), err)
		return nil
	}
	s.mu.Lock()
	s.queries = append(s.queries, Query{Name: q.Questions[0].Name.String(), Type: q.Questions[0].Type, Network: network})
	s.mu.Unlock()

	var packets [][]byte
	for _, reply := range s.handler(q, network) {
		// Pack writes into the headers of the resources, which a handler may share
		// between replies.
		reply.Answers = slices.Clone(reply.Answers)
		reply.Authorities = slices.Clone(reply.Authorities)
		reply.Additionals = slices.Clone(reply.Additionals)
		packed, err := reply.Pack()
		if err != nil {
			s.t.Errorf("dnstest: packing a reply: %v", err)
			continue
		}
		packets = append(packets, packed)
	}
	return packets
}

// Addr returns the server's address, 127.0.0.1:<port>.
func (s *Server) Addr() string { return s.udp.LocalAddr().String() }

// Queries returns the queries received so far, in the order they came in.
func (s *Server) Queries() []Query {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.queries)
}

// Reply returns the authoritative reply to q that holds answers.
func Reply(q dnsmessage.Message, answers ...dnsmessage.Resource) dnsmessage.Message {
	return dnsmessage.Message{
		Header:    dnsmessage.Header{ID: q.ID, Response: true, Authoritative: true, RecursionDesired: q.RecursionDesired},
		Questions: q.Questions,
		Answers:   answers,
	}
}

// Answers returns the records of the planned recordset rs under the full DNS
// name name.
func Answers(name string, rs plan.Recordset) ([]dnsmessage.Resource, error) {
	owner, err := dnsmessage.NewName(name)
	if err != nil {
		return nil, fmt.Errorf("name %q: %w", name, err)
	}
	var answers []dnsmessage.Resource
	for _, value := range rs.Records {
		r, err := plan.ParseRecord(rs.Type, value)
		if err != nil {
			return nil, err
		}
		// The host of a type without one is empty, which NewName takes.
		host, err := dnsmessage.NewName(r.Host)
		if err != nil {
			return nil, fmt.Errorf("host %q: %w", r.Host, err)
		}
		var body dnsmessage.ResourceBody
		switch rs.Type {
		case "A":
			body = &dnsmessage.AResource{A: r.Addr.As4()}
		case "AAAA":
			body = &dnsmessage.AAAAResource{AAAA: r.Addr.As16()}
		case "CNAME":
			body = &dnsmessage.CNAMEResource{CNAME: host}
		case "MX":
			body = &dnsmessage.MXResource{Pref: r.Priority, MX: host}
		case "SRV":
			body = &dnsmessage.SRVResource{Priority: r.Priority, Weight: r.Weight, Port: r.Port, Target: host}
		case "TXT":
			body = &dnsmessage.TXTResource{TXT: []string{r.Text}}
		}
		answers = append(answers, dnsmessage.Resource{
			Header: dnsmessage.ResourceHeader{Name: owner, Class: dnsmessage.ClassINET, TTL: uint32(rs.TTL)},
			Body:   body,
		})
	}
	return answers, nil
}
