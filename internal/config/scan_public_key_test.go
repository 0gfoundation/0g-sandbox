package config

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestScanPublicKeySetting(t *testing.T) {
	t.Run("valid without 0x", func(t *testing.T) {
		setRequiredEnv(t)
		raw := strings.ToUpper("ab" + strings.Repeat("cd", 31))
		t.Setenv("SCAN_PUBLIC_KEY", raw)
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Chain.ScanPublicKey != strings.ToLower(raw) {
			t.Errorf("normalized to %q, want %q", cfg.Chain.ScanPublicKey, strings.ToLower(raw))
		}
	})
	t.Run("valid with 0x", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("SCAN_PUBLIC_KEY", "0x"+strings.Repeat("ab", 32))
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Chain.ScanPublicKey != strings.Repeat("ab", 32) {
			t.Errorf("normalized to %q", cfg.Chain.ScanPublicKey)
		}
	})
	t.Run("invalid values stop the start", func(t *testing.T) {
		for _, raw := range []string{
			strings.Repeat("ab", 31),
			strings.Repeat("zz", 32),
			"0x" + strings.Repeat("ab", 33),
		} {
			setRequiredEnv(t)
			t.Setenv("SCAN_PUBLIC_KEY", raw)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "SCAN_PUBLIC_KEY") {
				t.Errorf("%q must stop the start, got %v", raw, err)
			}
		}
	})
	t.Run("unset as today", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("SCAN_PUBLIC_KEY", "")
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Chain.ScanPublicKey != "" {
			t.Errorf("unset setting became %q", cfg.Chain.ScanPublicKey)
		}
	})
}

func TestScanPublicKeyComposed(t *testing.T) {
	read := func(path string) string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	compose := read("../../docker/sandbox/docker-compose.yml")
	example := read("../../docker/sandbox/.env.example")
	if !regexp.MustCompile(`(?m)^      SCAN_PUBLIC_KEY: +\$\{SCAN_PUBLIC_KEY:-\}$`).MatchString(compose) {
		t.Error("the compose never hands SCAN_PUBLIC_KEY to the container")
	}
	if !containsLine(example, "SCAN_PUBLIC_KEY=") {
		t.Error(".env.example does not explain SCAN_PUBLIC_KEY")
	}
}

func containsLine(text, line string) bool {
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimRight(l, " ") == line {
			return true
		}
	}
	return false
}
