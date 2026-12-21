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
		t.Setenv("ACCOUNT_BROKER_URL", "https://broker.example")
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

func TestAccountBrokerURL(t *testing.T) {
	t.Run("account variables only keep the legacy hooks off", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("BROKER_APP_ID", "the-broker")
		t.Setenv("ACCOUNT_BROKER_URL", "https://broker.example")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Account.BrokerURL != "https://broker.example" {
			t.Errorf("ACCOUNT_BROKER_URL: got %q", cfg.Account.BrokerURL)
		}
		if cfg.Server.BrokerURL != "" {
			t.Errorf("the legacy broker URL must stay empty so the legacy session hooks stay off, got %q", cfg.Server.BrokerURL)
		}
	})
	t.Run("BROKER_APP_ID without ACCOUNT_BROKER_URL is a startup error", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("BROKER_APP_ID", "the-broker")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ACCOUNT_BROKER_URL") {
			t.Fatalf("BROKER_APP_ID without ACCOUNT_BROKER_URL must be refused naming ACCOUNT_BROKER_URL, got %v", err)
		}
	})
	t.Run("legacy BROKER_URL alone does not configure the reporter", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("BROKER_URL", "https://legacy.example")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Account.BrokerURL != "" {
			t.Errorf("BROKER_URL must not be the account broker's URL, got %q", cfg.Account.BrokerURL)
		}
		if cfg.Server.BrokerURL != "https://legacy.example" {
			t.Errorf("the legacy BROKER_URL must reach the server config, got %q", cfg.Server.BrokerURL)
		}
	})
	t.Run("both URLs stay separate", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("BROKER_URL", "https://legacy.example")
		t.Setenv("BROKER_APP_ID", "the-broker")
		t.Setenv("ACCOUNT_BROKER_URL", "https://broker.example")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Server.BrokerURL != "https://legacy.example" || cfg.Account.BrokerURL != "https://broker.example" {
			t.Errorf("urls: server %q account %q", cfg.Server.BrokerURL, cfg.Account.BrokerURL)
		}
	})
}

func TestAccountBrokerURLScheme(t *testing.T) {
	t.Run("http refused outside mock mode", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("MOCK_TEE", "")
		t.Setenv("BROKER_APP_ID", "the-broker")
		t.Setenv("ACCOUNT_BROKER_URL", "http://broker.example")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "https") {
			t.Fatalf("an http ACCOUNT_BROKER_URL must be refused outside mock mode, got %v", err)
		}
	})
	t.Run("http allowed in mock mode", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("MOCK_TEE", "true")
		t.Setenv("BROKER_APP_ID", "the-broker")
		t.Setenv("ACCOUNT_BROKER_URL", "http://broker.example")
		if _, err := Load(); err != nil {
			t.Fatalf("mock mode must allow an http broker URL, got %v", err)
		}
	})
	t.Run("https accepted", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("MOCK_TEE", "")
		t.Setenv("BROKER_APP_ID", "the-broker")
		t.Setenv("ACCOUNT_BROKER_URL", "https://broker.example")
		if _, err := Load(); err != nil {
			t.Fatalf("https must be accepted, got %v", err)
		}
	})
}
