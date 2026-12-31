package appauth

import "testing"

func TestCheckPublicURL(t *testing.T) {
	for _, ok := range []string{
		"https://provider.example", "https://provider.example:8443", "https://provider.example:443/", "https://provider.example/base",
		"https://1.1.1.1", "https://[2606:4700::1111]:8443", "https://sandbox-dev.35-253-41-164.sslip.io",
	} {
		if err := CheckPublicURL(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"", "provider.example", "http://provider.example", "ftp://provider.example", "https://", "https://:443", "https:///x",
		"https://user@provider.example", "https://provider.example?", "https://provider.example?a=1", "https://provider.example#", "https://provider.example#x",
		"https://provider.example:80", "https://provider.example:22", "https://provider.example:99999", "https://provider.example:0", "https://provider.example:x",
		"https://127.0.0.1", "https://10.0.0.5:8080", "https://192.168.1.1",
		"https://169.254.169.254", "https://100.64.1.1", "https://0.0.0.0", "https://[::1]", "https://[::ffff:10.0.0.1]", "https://[::ffff:100.64.1.1]", "https://[64:ff9b::a00:1]", "https://240.0.0.1",
	} {
		if CheckPublicURL(bad) == nil {
			t.Errorf("%q passes", bad)
		}
	}
}
