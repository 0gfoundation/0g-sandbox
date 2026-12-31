package config

import (
	"strings"
	"testing"
)

func mockAccountEnv(t *testing.T) {
	t.Helper()
	prodAccountEnv(t)
	t.Setenv("MOCK_TEE", "true")
}

func TestAccountCheckinSettings(t *testing.T) {
	t.Run("public url not required without broker", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("BROKER_APP_ID", "")
		t.Setenv("ACCOUNT_PUBLIC_URL", "")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Account.PublicURL != "" {
			t.Errorf("ACCOUNT_PUBLIC_URL default must be empty, got %q", cfg.Account.PublicURL)
		}
	})
	t.Run("public url required when broker set", func(t *testing.T) {
		mockAccountEnv(t)
		t.Setenv("ACCOUNT_PUBLIC_URL", "")
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "ACCOUNT_PUBLIC_URL") {
			t.Fatalf("missing ACCOUNT_PUBLIC_URL must be refused naming it, got %v", err)
		}
	})
	cases := []struct {
		name, env, value, wantErr string
		want                      string
	}{
		{"public url https", "ACCOUNT_PUBLIC_URL", "https://provider.example", "", "https://provider.example"},
		{"public url trailing slash dropped", "ACCOUNT_PUBLIC_URL", "https://provider.example/", "", "https://provider.example"},
		{"public url path kept without slash", "ACCOUNT_PUBLIC_URL", "https://provider.example/a", "", "https://provider.example/a"},
		{"public url must be https", "ACCOUNT_PUBLIC_URL", "ftp://provider.example", "ACCOUNT_PUBLIC_URL", ""},
		{"public url needs a host", "ACCOUNT_PUBLIC_URL", "https://", "ACCOUNT_PUBLIC_URL", ""},
		{"public url no query", "ACCOUNT_PUBLIC_URL", "https://provider.example?x=1", "ACCOUNT_PUBLIC_URL", ""},
		{"public url no fragment", "ACCOUNT_PUBLIC_URL", "https://provider.example#f", "ACCOUNT_PUBLIC_URL", ""},
		{"public url no user", "ACCOUNT_PUBLIC_URL", "https://user@provider.example", "ACCOUNT_PUBLIC_URL", ""},
		{"public url with a port but no host", "ACCOUNT_PUBLIC_URL", "https://:443", "ACCOUNT_PUBLIC_URL", ""},
		{"public url with an empty query", "ACCOUNT_PUBLIC_URL", "https://provider.example?", "ACCOUNT_PUBLIC_URL", ""},
		{"public url on this machine in mock mode", "ACCOUNT_PUBLIC_URL", "https://127.0.0.1:8443", "", "https://127.0.0.1:8443"},
		{"region known", "ACCOUNT_REGION", "eu-west", "", "eu-west"},
		{"region unknown", "ACCOUNT_REGION", "mars", "ACCOUNT_REGION", ""},
		{"payout address lowercased", "ACCOUNT_PAYOUT", "0xaBCdEf0000000000000000000000000000000001", "", "0xabcdef0000000000000000000000000000000001"},
		{"payout with a mistyped character", "ACCOUNT_PAYOUT", "0xaBCdEf0000000000000000000000000000000002", "ACCOUNT_PAYOUT", ""},
		{"payout in upper case", "ACCOUNT_PAYOUT", "0xABCDEF0000000000000000000000000000000001", "", "0xabcdef0000000000000000000000000000000001"},
		{"cpu price missing", "PRICE_USD_CPU_KSEC_MICROS", "", "PRICE_USD_CPU_KSEC_MICROS", ""},
		{"memory price missing", "PRICE_USD_MEM_GB_KSEC_MICROS", " ", "PRICE_USD_MEM_GB_KSEC_MICROS", ""},
		{"disk price missing", "PRICE_USD_DISK_GB_KMIN_MICROS", "", "PRICE_USD_DISK_GB_KMIN_MICROS", ""},
		{"payout not an address", "ACCOUNT_PAYOUT", "not-an-address", "ACCOUNT_PAYOUT", ""},
		{"payout without 0x", "ACCOUNT_PAYOUT", "abcdef0000000000000000000000000000000001", "ACCOUNT_PAYOUT", ""},
		{"payout to nobody", "ACCOUNT_PAYOUT", "0x0000000000000000000000000000000000000000", "ACCOUNT_PAYOUT", ""},
		{"payout with 0X and spaces", "ACCOUNT_PAYOUT", " 0XaBCdEf0000000000000000000000000000000001 ", "", "0xabcdef0000000000000000000000000000000001"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mockAccountEnv(t)
			t.Setenv("BROKER_APP_ID", "the-broker")
			t.Setenv("ACCOUNT_PUBLIC_URL", "https://provider.example")
			t.Setenv(tc.env, tc.value)
			cfg, err := Load()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("%s=%q must be refused naming %s, got %v", tc.env, tc.value, tc.env, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("%s=%q must be accepted, got %v", tc.env, tc.value, err)
			}
			switch tc.env {
			case "ACCOUNT_PUBLIC_URL":
				if cfg.Account.PublicURL != tc.want {
					t.Errorf("%s: got %q, want %q", tc.env, cfg.Account.PublicURL, tc.want)
				}
			case "ACCOUNT_REGION":
				if cfg.Account.Region != tc.want {
					t.Errorf("%s: got %q, want %q", tc.env, cfg.Account.Region, tc.want)
				}
			case "ACCOUNT_PAYOUT":
				if cfg.Account.Payout != tc.want {
					t.Errorf("%s: got %q, want %q", tc.env, cfg.Account.Payout, tc.want)
				}
			}
		})
	}
	t.Run("http public url only under mock tee", func(t *testing.T) {
		t.Run("mock allows http", func(t *testing.T) {
			mockAccountEnv(t)
			t.Setenv("ACCOUNT_PUBLIC_URL", "http://provider.local")
			cfg, err := Load()
			if err != nil {
				t.Fatalf("http url must be accepted under MOCK_TEE, got %v", err)
			}
			if cfg.Account.PublicURL != "http://provider.local" {
				t.Errorf("ACCOUNT_PUBLIC_URL: got %q", cfg.Account.PublicURL)
			}
		})
		t.Run("production refuses http and what only this machine reaches", func(t *testing.T) {
			prodAccountEnv(t)
			for _, bad := range []string{"http://provider.local", "https://localhost", "https://LOCALHOST.:8443", "https://10.0.0.5:8080", "https://provider.example:99999"} {
				t.Setenv("ACCOUNT_PUBLIC_URL", bad)
				if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ACCOUNT_PUBLIC_URL") {
					t.Errorf("%s must be refused in production naming ACCOUNT_PUBLIC_URL, got %v", bad, err)
				}
			}
			t.Setenv("ACCOUNT_PUBLIC_URL", "https://provider.example:8443")
			if _, err := Load(); err != nil {
				t.Error(err)
			}
		})
	})
	t.Run("region error names the allowed regions", func(t *testing.T) {
		mockAccountEnv(t)
		t.Setenv("ACCOUNT_REGION", "mars")
		_, err := Load()
		if err == nil {
			t.Fatal("unknown region must be refused")
		}
		for _, name := range []string{"us-east", "australia", "eu-west"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("region error must name %q, got %v", name, err)
			}
		}
	})
	t.Run("empty region and payout fine", func(t *testing.T) {
		mockAccountEnv(t)
		t.Setenv("ACCOUNT_REGION", "")
		t.Setenv("ACCOUNT_PAYOUT", "")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Account.Region != "" || cfg.Account.Payout != "" {
			t.Errorf("region and payout must default to empty, got %+v", cfg.Account)
		}
	})
}
