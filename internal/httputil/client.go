package httputil

import (
	"fmt"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"
)

// NewHTTPClient returns the standard HTTP client used for upstream calls.
//
//  1. No redirect following. A compromised or misconfigured backend could 3xx
//     the proxy into an internal address; redirects are refused outright and
//     the caller decides.
//
//  2. One shared transport. Every client returned here uses the same
//     connection pool, so keep-alive connections are reused across handlers
//     and requests instead of each call opening its own sockets. Callers may
//     set Client.Timeout on their own copy; the transport itself is shared.
//
//  3. Dial and TLS-handshake timeouts, but NO response-header timeout.
//     Inference calls legitimately take a long time to produce headers (a
//     slow prefill, or a non-streaming generation that returns everything at
//     once). The wait is bounded by the per-model timeout, which callers
//     arm on the request context (see handler.armUntilHeaders), not by the
//     transport.
//
//  4. connect:// URLs (see connect.go) are resolved to the Eidonix connect
//     hub and labelled at this layer, so every caller that uses these clients
//     supports them without any per-call-site code.
//
// The SSRF-safe fetcher for user-supplied URLs (internal/pipeline/safe_http.go)
// is deliberately separate and never goes through here.
func NewHTTPClient() *http.Client {
	return newClient(0)
}

// NewProbeHTTPClient returns an HTTP client for admin backend/workload probes.
// Unlike NewHTTPClient, its dialer blocks cloud metadata and link-local IP
// ranges (169.254.0.0/16, fe80::/10, fd00:ec2::254) at connection time while
// still allowing loopback and RFC1918 addresses for local inference servers.
func NewProbeHTTPClient() *http.Client {
	return &http.Client{
		Transport: probeTransport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

var (
	probeOnce sync.Once
	probeRT   http.RoundTripper
	awsIMDSv6 = func() *net.IPNet {
		_, n, _ := net.ParseCIDR("fd00:ec2::254/128")
		return n
	}()
)

func probeTransport() http.RoundTripper {
	probeOnce.Do(func() {
		probeRT = &connectRoundTripper{base: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
				Control: func(network, address string, c syscall.RawConn) error {
					host, _, err := net.SplitHostPort(address)
					if err != nil {
						return fmt.Errorf("invalid dial address %q", address)
					}
					ip := net.ParseIP(host)
					if ip == nil {
						return fmt.Errorf("unparseable IP %q", host)
					}
					if v4 := ip.To4(); v4 != nil {
						ip = v4
					}
					if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || (awsIMDSv6 != nil && awsIMDSv6.Contains(ip)) {
						return fmt.Errorf("probing link-local or metadata address %s is not permitted", ip)
					}
					return nil
				},
			}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			IdleConnTimeout:       30 * time.Second,
			MaxIdleConns:          16,
		}}
	})
	return probeRT
}

// NewHTTPClientWithResponseHeaderTimeout returns a client whose transport also
// enforces a response-header timeout. Prefer NewHTTPClient plus a request
// context deadline; this exists for callers that want a transport-level bound
// as well. Transports are cached per timeout value, so repeated calls with the
// same value share one connection pool.
func NewHTTPClientWithResponseHeaderTimeout(headerTimeout time.Duration) *http.Client {
	if headerTimeout < 0 {
		headerTimeout = 0
	}
	return newClient(headerTimeout)
}

func newClient(headerTimeout time.Duration) *http.Client {
	return &http.Client{
		Transport: sharedTransport(headerTimeout),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

var (
	transportsMu sync.Mutex
	transports   = map[time.Duration]http.RoundTripper{}
)

func sharedTransport(headerTimeout time.Duration) http.RoundTripper {
	transportsMu.Lock()
	defer transportsMu.Unlock()
	if rt, ok := transports[headerTimeout]; ok {
		return rt
	}
	rt := &connectRoundTripper{base: &http.Transport{
		// HTTP_PROXY / HTTPS_PROXY / NO_PROXY apply to upstream requests,
		// including connect:// backends once resolved to the hub's URL.
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: headerTimeout, // 0 = none
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   32,
		ForceAttemptHTTP2:     true,
		// Detect dead HTTP/2 connections with pings rather than a header
		// timeout: an idle-but-healthy connection stays up, a half-dead
		// one is dropped within PingTimeout.
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: 30 * time.Second,
			PingTimeout:     15 * time.Second,
		},
	}}
	transports[headerTimeout] = rt
	return rt
}
