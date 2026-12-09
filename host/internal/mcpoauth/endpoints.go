package mcpoauth

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

func loopback(host string) bool {
	return strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") || net.ParseIP(host).IsLoopback()
}

func validEndpoint(u *url.URL, allowLocal bool) bool {
	if u == nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	if loopback(u.Hostname()) {
		return allowLocal && (u.Scheme == "http" || u.Scheme == "https")
	}
	ip, err := netip.ParseAddr(u.Hostname())
	return u.Scheme == "https" && (err != nil || publicIP(ip))
}

var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !sharedAddressSpace.Contains(ip)
}

// OAuth discovery follows server-supplied URLs. Verify the IP selected for
// every direct connection, including after DNS changes. An HTTP proxy would
// choose the destination IP independently, so this transport dials directly.
var discoveryTransport = metadataTransport(false)
var localDiscoveryTransport = metadataTransport(true)

func metadataTransport(allowLoopback bool) *http.Transport {
	transport := &http.Transport{
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConns:        100,
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		canDialLocal := allowLoopback && loopback(host)
		d := net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
		d.ControlContext = func(_ context.Context, _, dest string, _ syscall.RawConn) error {
			addr, err := netip.ParseAddrPort(dest)
			if err != nil || !publicIP(addr.Addr()) && !(canDialLocal && addr.Addr().IsLoopback()) {
				return errors.New("OAuth endpoint resolved to a non-public address")
			}
			return nil
		}
		return d.DialContext(ctx, network, address)
	}
	return transport
}

// The application opens the authorization URL with its own network stack.
// Validate current DNS answers immediately before handing the URL to it.
func validateBrowserHost(ctx context.Context, endpoint string, allowLocal bool) error {
	u, err := url.Parse(endpoint)
	if err != nil || !validEndpoint(u, allowLocal) {
		return errors.New("invalid OAuth authorization endpoint")
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil {
		return err
	}
	for _, ip := range ips {
		if !publicIP(ip) && !(allowLocal && loopback(u.Hostname()) && ip.IsLoopback()) {
			return errors.New("OAuth authorization endpoint resolved to a non-public address")
		}
	}
	return nil
}
