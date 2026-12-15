package config

import (
	"crypto/tls"
	"net/http"
	"time"
)

// The HTTP/2 health check of every transport NewTransport returns: a PING
// after http2SendPingTimeout without a frame from the server, and closing the
// connection when http2PingTimeout more passes without an answer.
const (
	http2SendPingTimeout = 15 * time.Second
	http2PingTimeout     = 15 * time.Second
)

// NewTransport returns a new clone of http.DefaultTransport whose TLS
// configuration is tlsConfig, set as given, and whose HTTP/2 connections
// have a health check. A nil tlsConfig means Go's defaults. When no frame
// arrives on a connection for 15 s, the transport sends a PING, and when no
// answer arrives within 15 s more, it closes the connection: a request in
// flight on it fails with "http2: client connection lost", and the next
// request opens a new connection. Without the check, a connection whose peer
// vanished without a reset, such as a deleted gateway pod, is reused until
// the kernel gives up on it about 15 minutes later, and every request sent
// on it runs into its timeout. A peer that answers slowly still answers the
// PING and keeps its connection. HTTP/1.1 connections have no such check.
//
// Every call returns a transport with its own connection pool and its own
// HTTP2Config, and sets nothing on http.DefaultTransport. Cloning it only
// runs the one-time HTTP/2 setup that its first request would run as well.
func NewTransport(tlsConfig *tls.Config) *http.Transport {
	return newTransport(tlsConfig, http2SendPingTimeout, http2PingTimeout)
}

// newTransport is NewTransport with the two intervals of the health check
// as parameters, so that a test can run the check in milliseconds.
func newTransport(tlsConfig *tls.Config, sendPingTimeout, pingTimeout time.Duration) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsConfig
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: sendPingTimeout, PingTimeout: pingTimeout}
	return tr
}
