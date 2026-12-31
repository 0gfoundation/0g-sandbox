package acctbroker

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

var (
	errPrivateDial = errors.New("acctbroker: provider resolves to a private address")
	errNoTLSPins   = errors.New("acctbroker: no tls pins for provider")
)

func badAddr(ip netip.Addr) bool { return appauth.PrivateAddr(ip) }

func validateProviderURL(raw string) error {
	if err := appauth.CheckPublicURL(raw); err != nil {
		return fmt.Errorf("acctbroker: provider url: %w", err)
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

// providerTransport keeps no connection for the next call: what a provider sends
// unasked on an idle one would go to the broker's log.
func providerTransport() *http.Transport {
	return &http.Transport{
		DisableKeepAlives:      true,
		TLSHandshakeTimeout:    connectCallLimit,
		MaxResponseHeaderBytes: 64 << 10,
	}
}

func pinnedTransport(pins []string) (*http.Transport, error) {
	cfg, err := appauth.PinnedTLSConfig(pins)
	if err != nil {
		return nil, err
	}
	tr := providerTransport()
	tr.TLSClientConfig, tr.DialContext = cfg, guardedDialer().DialContext
	return tr, nil
}
