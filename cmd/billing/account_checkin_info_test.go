package main

import (
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/config"
)

func TestAccountInfoObjectCheckinFields(t *testing.T) {
	base := config.AccountConfig{BrokerAppID: "the-broker"}
	answers := []acctusage.CheckinState{
		{},
		{State: "pending", At: 100},
		{State: "listed", Note: "admitted", At: 200},
		{State: "suspended", Note: "up", At: 300, Error: "the broker refused it: 400", FailedAt: 400},
	}
	for _, answer := range answers {
		got := accountInfoObject(base, answer)
		if got == nil {
			t.Fatalf("account object missing for answer %+v", answer)
		}
		checkin, ok := got["checkin"].(gin.H)
		if !ok {
			t.Fatalf("checkin object missing for answer %+v", answer)
		}
		if checkin["state"] != answer.State {
			t.Errorf("state: got %v, want %q", checkin["state"], answer.State)
		}
		if checkin["note"] != answer.Note {
			t.Errorf("note: got %v, want %q", checkin["note"], answer.Note)
		}
		wantAt := any(int64(0))
		if answer.At != 0 {
			wantAt = answer.At
		}
		if checkin["at"] != wantAt {
			t.Errorf("at: got %v, want %v", checkin["at"], wantAt)
		}
		wantErr := any("")
		if answer.Error != "" {
			wantErr = answer.Error
		}
		if checkin["error"] != wantErr {
			t.Errorf("error: got %v, want %q", checkin["error"], answer.Error)
		}
		if checkin["failed_at"] != answer.FailedAt {
			t.Errorf("failed_at: got %v, want %d", checkin["failed_at"], answer.FailedAt)
		}
	}
}

func TestAccountInfoObjectPayoutAndRegion(t *testing.T) {
	empty := accountInfoObject(config.AccountConfig{BrokerAppID: "b"}, acctusage.CheckinState{})
	if _, has := empty["payout"]; !has {
		t.Error("payout must be present, empty when unset")
	}
	if _, has := empty["region"]; !has {
		t.Error("region must be present, empty when unset")
	}
	if empty["payout"] != "" || empty["region"] != "" {
		t.Errorf("defaults: got payout %v region %v", empty["payout"], empty["region"])
	}
	set := accountInfoObject(config.AccountConfig{
		BrokerAppID: "b",
		Region:      "eu-west",
		Payout:      "0xabcdef0000000000000000000000000000000001",
	}, acctusage.CheckinState{})
	if set["payout"] != "0xabcdef0000000000000000000000000000000001" {
		t.Errorf("payout: got %v", set["payout"])
	}
	if set["region"] != "eu-west" {
		t.Errorf("region: got %v", set["region"])
	}
}
