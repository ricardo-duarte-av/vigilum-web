// Package safehttp provides the HTTP client Vigilum uses for addresses that
// users choose (feeds, images): by default it refuses to connect to private,
// loopback and link-local addresses.
package safehttp

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// ErrBlockedAddress is returned when a feed URL points to a private or
// local network address and that is not allowed.
var ErrBlockedAddress = errors.New("the address is on a private or local network")

// cgnat is the carrier-grade NAT range, not covered by netip's IsPrivate.
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func blockedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || cgnat.Contains(ip)
}

// NewClient returns an HTTP client for fetching feeds. Unless allowPrivate
// is set, it refuses to connect to private, loopback and link-local
// addresses, checked after DNS resolution so redirects and DNS tricks are
// covered too.
func NewClient(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if !allowPrivate {
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			if blockedIP(ap.Addr()) {
				return ErrBlockedAddress
			}
			return nil
		}
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          50,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	}
	return &http.Client{
		Transport: localTransport{next: transport},
		Timeout:   45 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to unsupported scheme %q", req.URL.Scheme)
			}
			return nil
		},
	}
}

// A local route serves requests for one origin and path prefix from an
// in-process handler, without the network (the sample feed: the server
// would otherwise fetch its own public address, which is often unreachable
// from inside and private anyway).
type localRoute struct {
	scheme, host, prefix string
	handler              http.Handler
}

var local atomic.Pointer[localRoute]

// ServeLocally makes every client from NewClient answer requests under
// base (scheme, host and path prefix) with h. Pass a nil h to stop.
func ServeLocally(base *url.URL, h http.Handler) {
	if h == nil {
		local.Store(nil)
		return
	}
	prefix := base.Path
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	local.Store(&localRoute{scheme: base.Scheme, host: base.Host, prefix: prefix, handler: h})
}

type localTransport struct{ next http.RoundTripper }

func (t localTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := local.Load()
	if r == nil || req.URL.Scheme != r.scheme || !strings.EqualFold(req.URL.Host, r.host) || !strings.HasPrefix(req.URL.Path, r.prefix) {
		return t.next.RoundTrip(req)
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

// SimplifyError strips the URL wrapper from client errors, so messages
// shown to users read "connection refused" rather than repeating the URL.
func SimplifyError(err error) error {
	if errors.Is(err, ErrBlockedAddress) {
		return ErrBlockedAddress
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
