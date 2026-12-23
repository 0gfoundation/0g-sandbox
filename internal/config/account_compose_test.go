package config

import (
	"os"
	"regexp"
	"testing"
)

func TestTheComposeHandsOverEveryAccountSetting(t *testing.T) {
	read := func(path string) string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	code := read("config.go") + read("../../cmd/billing/main.go")
	compose, example := read("../../docker/sandbox/docker-compose.yml"), read("../../docker/sandbox/.env.example")
	names := map[string]bool{}
	for _, m := range regexp.MustCompile(`"((?:ACCOUNT|PRICE_USD)_[A-Z_]+|BROKER_APP_ID|BROKER_INSTANCE|SCAN_PUBLIC_KEY|ALERT_WEBHOOK_URL)"`).FindAllStringSubmatch(code, -1) {
		names[m[1]] = true
	}
	if len(names) < 10 {
		t.Fatalf("only %d account settings found in the code: %v", len(names), names)
	}
	for name := range names {
		if !regexp.MustCompile(`(?m)^      ` + name + `: +\$\{` + name + `:-\}$`).MatchString(compose) {
			t.Errorf("%s never reaches the container", name)
		}
		if !regexp.MustCompile(`(?m)^` + name + `=$`).MatchString(example) {
			t.Errorf("%s is missing in .env.example", name)
		}
	}
}

func TestEmptyAccountSettingsAreUnsetOnes(t *testing.T) {
	setRequiredEnv(t)
	for _, name := range []string{"BROKER_APP_ID", "BROKER_INSTANCE", "ACCOUNT_BROKER_URL", "ACCOUNT_PUBLIC_URL", "ACCOUNT_REGION", "ACCOUNT_PAYOUT", "ACCOUNT_MAX_STALE_SECS",
		"PRICE_USD_CPU_KSEC_MICROS", "PRICE_USD_MEM_GB_KSEC_MICROS", "PRICE_USD_DISK_GB_KMIN_MICROS"} {
		t.Setenv(name, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Account.MaxStaleSecs != 600 || cfg.Account.BrokerAppID != "" {
		t.Fatalf("%+v", cfg.Account)
	}
}
