package appauth

import (
	"errors"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

var (
	ErrPublicURL     = errors.New("it must be https:// with a public host and no user, query or fragment")
	ErrPublicURLPort = errors.New("its port must be 443 or 1024 to 65535")
)

// CheckPublicURL says what is wrong with the address at which a provider can be
// reached. The provider asks at its start and the broker before every use, so
// that no provider starts with an address the broker refuses. A name that leads
// to a private address is found only when the broker connects.
func CheckPublicURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || strings.ContainsAny(raw, "?#") {
		return ErrPublicURL
	}
	if u.Hostname() == "" {
		return ErrPublicURL
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && PrivateAddr(ip) {
		return ErrPublicURL
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n != 443 && (n < 1024 || n > 65535) {
			return ErrPublicURLPort
		}
	}
	return nil
}

var reservedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// PrivateAddr is true for an address that nobody on the internet can have.
func PrivateAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	for _, p := range reservedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast()
}
