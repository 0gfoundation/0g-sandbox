package config

import (
	"strings"
	"testing"
)

func TestIdentityMaxAgeSecs(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		setRequiredEnv(t)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Account.IdentityMaxAgeSecs != 86400 {
			t.Errorf("IDENTITY_MAX_AGE_SECS default must be a day, got %d", cfg.Account.IdentityMaxAgeSecs)
		}
	})
	t.Run("bounds", func(t *testing.T) {
		for _, tc := range []struct {
			name, val string
			want      int64
			refused   bool
		}{
			{"zero disables the fallback", "0", 0, false},
			{"a week", "604800", 604800, false},
			{"an hour", "3600", 3600, false},
			{"negative", "-1", 0, true},
			{"past a week", "604801", 0, true},
			{"non-integer", "abc", 0, true},
			{"fractional", "1.5", 0, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prodAccountEnv(t)
				t.Setenv("ACCOUNT_BROKER_URL", "https://broker.example")
				t.Setenv("PRICE_USD_CPU_KSEC_MICROS", "1000")
				t.Setenv("PRICE_USD_MEM_GB_KSEC_MICROS", "2000")
				t.Setenv("PRICE_USD_DISK_GB_MIN_MICROS", "3000")
				t.Setenv("IDENTITY_MAX_AGE_SECS", tc.val)
				cfg, err := Load()
				if tc.refused {
					if err == nil || !strings.Contains(err.Error(), "IDENTITY_MAX_AGE_SECS") {
						t.Fatalf("IDENTITY_MAX_AGE_SECS=%s must be refused naming the setting, got %v", tc.val, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				if cfg.Account.IdentityMaxAgeSecs != tc.want {
					t.Errorf("IDENTITY_MAX_AGE_SECS=%s: got %d want %d", tc.val, cfg.Account.IdentityMaxAgeSecs, tc.want)
				}
			})
		}
	})
}
