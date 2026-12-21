package config

import (
	"strings"
	"testing"
)

func TestAccountPrices(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("BROKER_APP_ID", "")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Account.BrokerAppID != "" {
			t.Errorf("BROKER_APP_ID default must be empty, got %q", cfg.Account.BrokerAppID)
		}
		if cfg.Account.PriceCPUKSecMicros != 0 || cfg.Account.PriceMemGBKSecMicros != 0 || cfg.Account.PriceDiskGBKMinMicros != 0 {
			t.Errorf("prices must default to 0, got %+v", cfg.Account)
		}
		if cfg.Account.MaxStaleSecs != 600 {
			t.Errorf("ACCOUNT_MAX_STALE_SECS default must be 600, got %d", cfg.Account.MaxStaleSecs)
		}
	})
	t.Run("broker set", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("BROKER_APP_ID", "the-broker")
		t.Setenv("PRICE_USD_CPU_KSEC_MICROS", "1000")
		t.Setenv("PRICE_USD_MEM_GB_KSEC_MICROS", "2000")
		t.Setenv("PRICE_USD_DISK_GB_KMIN_MICROS", "3000")
		t.Setenv("ACCOUNT_MAX_STALE_SECS", "120")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Account.BrokerAppID != "the-broker" {
			t.Errorf("BROKER_APP_ID: got %q", cfg.Account.BrokerAppID)
		}
		if cfg.Account.PriceCPUKSecMicros != 1000 || cfg.Account.PriceMemGBKSecMicros != 2000 || cfg.Account.PriceDiskGBKMinMicros != 3000 {
			t.Errorf("prices: got %+v", cfg.Account)
		}
		if cfg.Account.MaxStaleSecs != 120 {
			t.Errorf("ACCOUNT_MAX_STALE_SECS: got %d", cfg.Account.MaxStaleSecs)
		}
	})
	t.Run("negative refused", func(t *testing.T) {
		setRequiredEnv(t)
		for _, env := range []string{"PRICE_USD_CPU_KSEC_MICROS", "PRICE_USD_MEM_GB_KSEC_MICROS", "PRICE_USD_DISK_GB_KMIN_MICROS"} {
			t.Run(env, func(t *testing.T) {
				t.Setenv(env, "-1")
				if _, err := Load(); err == nil || !strings.Contains(err.Error(), env) {
					t.Fatalf("negative price must be refused naming %s, got %v", env, err)
				}
			})
		}
	})
	t.Run("non-integer refused", func(t *testing.T) {
		setRequiredEnv(t)
		for _, tc := range []struct{ env, val string }{
			{"PRICE_USD_CPU_KSEC_MICROS", "abc"},
			{"PRICE_USD_MEM_GB_KSEC_MICROS", "1.5"},
			{"PRICE_USD_DISK_GB_KMIN_MICROS", "10x"},
		} {
			t.Run(tc.env+"="+tc.val, func(t *testing.T) {
				t.Setenv(tc.env, tc.val)
				if _, err := Load(); err == nil || !strings.Contains(err.Error(), tc.env) {
					t.Fatalf("non-integer price must be refused naming %s, got %v", tc.env, err)
				}
			})
		}
	})
	t.Run("stale negative refused", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("ACCOUNT_MAX_STALE_SECS", "-5")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ACCOUNT_MAX_STALE_SECS") {
			t.Fatalf("negative ACCOUNT_MAX_STALE_SECS must be refused, got %v", err)
		}
	})
}
