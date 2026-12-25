package webhook

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

var (
	// Unresolvable and private hosts share one message: telling them apart, or passing on what
	// the resolver said, would let a tenant map the internal network.
	errNotPublic = errors.New("the host does not resolve to a public address")
	errTimeout   = errors.New("the endpoint did not answer in time")
	errTLS       = errors.New("the TLS connection could not be verified")
	errConnect   = errors.New("the connection failed")
	errRedirect  = errors.New("the endpoint answered with a redirect, which is not followed")
)

// Ranges that are not globally reachable, from the IANA special-purpose registries, and
// tunnels that embed an IPv4 address. IPv6 outside 2000::/3 is refused as a whole.
var blockedRanges = func() (out []netip.Prefix) {
	for _, p := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
	} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

var globalIPv6 = netip.MustParsePrefix("2000::/3")

func blocked(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.Zone() != "" || (addr.Is6() && !globalIPv6.Contains(addr)) {
		return true
	}
	for _, p := range blockedRanges {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// refusePrivate runs after name resolution, on the address about to be connected, so neither
// a hostname that points inside nor a DNS answer that changes later gets past it.
func refusePrivate(_ context.Context, _, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || blocked(ap.Addr()) {
		return errNotPublic
	}
	return nil
}

// classify replaces a transport error, which can name internal hosts and addresses.
func classify(err error) error {
	var dns *net.DNSError
	var timeout net.Error
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var alert tls.AlertError
	switch {
	case errors.Is(err, errNotPublic), errors.As(err, &dns):
		return errNotPublic
	case errors.As(err, &timeout) && timeout.Timeout():
		return errTimeout
	case errors.As(err, &cert), errors.As(err, &record), errors.As(err, &alert):
		return errTLS
	}
	return errConnect
}

// newClient never follows redirects. Unless private addresses are allowed, it also replaces
// the dialer and drops any proxy, because a proxy would resolve the name itself.
func newClient(o Options) *http.Client {
	client := http.Client{}
	if o.Client != nil {
		client = *o.Client
	}
	if client.Timeout <= 0 || client.Timeout > maxAttemptTime {
		client.Timeout = maxAttemptTime
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.Jar = nil
	if o.AllowPrivate {
		return &client
	}
	base, ok := client.Transport.(*http.Transport)
	if !ok {
		base = http.DefaultTransport.(*http.Transport)
	}
	tr := base.Clone()
	tr.Proxy = nil
	tr.DialTLSContext = nil
	tr.DialContext = (&net.Dialer{Timeout: maxAttemptTime, KeepAlive: 30 * time.Second, ControlContext: refusePrivate}).DialContext
	client.Transport = tr
	return &client
}
