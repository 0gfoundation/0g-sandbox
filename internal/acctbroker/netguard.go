package acctbroker

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"strconv"
	"syscall"
	"time"
)

var (
	errProviderURL = errors.New("acctbroker: provider url must be https with a public host")
	errBadPort     = errors.New("acctbroker: provider url must use port 443 or 1024-65535")
	errPrivateDial = errors.New("acctbroker: provider resolves to a private address")
	errNoTLSPins   = errors.New("acctbroker: no tls pins for provider")
)

func badAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	with := func(prefix string) bool {
		p, err := netip.ParsePrefix(prefix)
		return err == nil && p.Contains(ip)
	}
	if with("64:ff9b::/96") {
		return true
	}
	if ip.Is4() {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
			ip.IsUnspecified() || ip.IsMulticast() || with("100.64.0.0/10") || with("198.18.0.0/15") || with("240.0.0.0/4")
	}
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast()
}

func validateProviderURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errProviderURL
	}
	if err := validateProviderPort(u.Port()); err != nil {
		return err
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil && badAddr(ip) {
		return errProviderURL
	}
	return nil
}

func validateProviderPort(port string) error {
	n := 443
	if port != "" {
		v, err := strconv.Atoi(port)
		if err != nil {
			return errBadPort
		}
		n = v
	}
	if n != 443 && (n < 1024 || n > 65535) {
		return errBadPort
	}
	return nil
}

func guardedDialer() *net.Dialer {
	return &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(network, address string, c syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip, err := netip.ParseAddr(host); err == nil && badAddr(ip) {
				return errPrivateDial
			}
			return nil
		},
	}
}

func noRedirect(req *http.Request, via []*http.Request) error {
	return http.ErrUseLastResponse
}

func pinnedTransport(pins []string) (*http.Transport, error) {
	cfg, err := appauth.PinnedTLSConfig(pins)
	if err != nil {
		return nil, err
	}
	return &http.Transport{
		TLSClientConfig:   cfg,
		DialContext:       guardedDialer().DialContext,
		ForceAttemptHTTP2: false,
		IdleConnTimeout:   gatewayIdleConnTimeout,
	}, nil
}
