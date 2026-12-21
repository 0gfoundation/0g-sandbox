package acctbroker

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"
)

var (
	errProviderURL = errors.New("acctbroker: provider url must be https with a public host")
	errPrivateDial = errors.New("acctbroker: provider resolves to a private address")
	errNoTLSPins   = errors.New("acctbroker: no tls pins for provider")
)

func badAddr(ip netip.Addr) bool {
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast()
}

func validateProviderURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errProviderURL
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil && badAddr(ip) {
		return errProviderURL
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

func pinnedTransport(pins []string) *http.Transport {
	return &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify:    true,
			MinVersion:            tls.VersionTLS12,
			VerifyPeerCertificate: pinVerifier(pins),
		},
		DialContext:       guardedDialer().DialContext,
		ForceAttemptHTTP2: false,
	}
}
