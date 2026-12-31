package config

import (
	"strings"
	"testing"
)

func prodAccountEnv(t *testing.T) {
	t.Helper()
	setRequiredEnv(t)
	t.Setenv("BROKER_APP_ID", "the-broker")
	setPrices(t)
	t.Setenv("ACCOUNT_BROKER_URL", "https://broker.example")
	t.Setenv("ACCOUNT_PUBLIC_URL", "https://provider.example")
	t.Setenv("PROVIDER_KEY_SOURCE", "kms")
	t.Setenv("TLS_ENABLED", "true")
	t.Setenv("BACKEND_TAPP_SOCKET", "/run/tapp/tapp.sock")
	t.Setenv("SCAN_PUBLIC_KEY", strings.Repeat("ab", 32))
	t.Setenv("MOCK_TEE", "")
}

func TestAccountRouteSettingsThatCannotWorkInProductionAreStartupErrors(t *testing.T) {
	for _, tc := range []struct{ name, env, want string }{
		{"key source", "PROVIDER_KEY_SOURCE", "PROVIDER_KEY_SOURCE must be \"kms\""},
		{"tls off", "TLS_ENABLED", "TLS_ENABLED"},
		{"no tapp socket", "BACKEND_TAPP_SOCKET", "BACKEND_TAPP_SOCKET"},
		{"no scan named", "SCAN_PUBLIC_KEY", "SCAN_PUBLIC_KEY is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prodAccountEnv(t)
			switch tc.env {
			case "PROVIDER_KEY_SOURCE":
				t.Setenv("PROVIDER_KEY_SOURCE", "local")
			case "TLS_ENABLED":
				t.Setenv("TLS_ENABLED", "false")
			case "BACKEND_TAPP_SOCKET", "SCAN_PUBLIC_KEY":
				t.Setenv(tc.env, "")
			}
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("BROKER_APP_ID with %s must be a startup error naming %s, got %v", tc.env, tc.env, err)
			}
		})
	}
	t.Run("mock mode passes", func(t *testing.T) {
		for _, tc := range []struct{ env, val string }{
			{"PROVIDER_KEY_SOURCE", "local"},
			{"TLS_ENABLED", "false"},
			{"BACKEND_TAPP_SOCKET", ""},
			{"SCAN_PUBLIC_KEY", ""},
		} {
			t.Run(tc.env, func(t *testing.T) {
				prodAccountEnv(t)
				t.Setenv(tc.env, tc.val)
				t.Setenv("MOCK_TEE", "true")
				if _, err := Load(); err != nil {
					t.Fatalf("in mock mode the combinations must load, got %v", err)
				}
			})
		}
	})
	t.Run("each alone passes", func(t *testing.T) {
		prodAccountEnv(t)
		t.Setenv("BROKER_APP_ID", "")
		t.Setenv("PROVIDER_KEY_SOURCE", "local")
		t.Setenv("TLS_ENABLED", "false")
		t.Setenv("BACKEND_TAPP_SOCKET", "")
		t.Setenv("SCAN_PUBLIC_KEY", "")
		if _, err := Load(); err != nil {
			t.Fatalf("without BROKER_APP_ID nothing changes, got %v", err)
		}
	})
}
