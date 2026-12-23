package main

import (
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"

	"github.com/0gfoundation/0g-sandbox/internal/config"
)

func TestAccountInfoObject(t *testing.T) {
	off := config.AccountConfig{}
	if got := accountInfoObject(off, acctusage.CheckinState{}); got != nil {
		t.Errorf("account object absent when BROKER_APP_ID unset, got %v", got)
	}
	on := config.AccountConfig{
		BrokerAppID:           "the-broker",
		PriceCPUKSecMicros:    1000,
		PriceMemGBKSecMicros:  2000,
		PriceDiskGBKMinMicros: 3000,
	}
	got := accountInfoObject(on, acctusage.CheckinState{})
	if got == nil {
		t.Fatal("account object missing with broker configured")
	}
	if got["broker_app_id"] != "the-broker" {
		t.Errorf("broker_app_id: got %v", got["broker_app_id"])
	}
	rate, ok := got["rate"].(map[string]int64)
	if !ok {
		t.Fatalf("rate object missing: %T", got["rate"])
	}
	if rate["cpu_ksec_micros"] != 1000 || rate["mem_gb_ksec_micros"] != 2000 || rate["disk_gb_kmin_micros"] != 3000 {
		t.Errorf("rate: got %v", rate)
	}
}
