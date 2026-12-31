package acctbroker

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func neverTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	return s
}

func neverSeed(t *testing.T, s *SQLiteStore, appID, owner string) *Listing {
	t.Helper()
	l := &Listing{AppID: appID, URL: "https://" + appID + ".example", Payout: "0xp",
		Owner: owner, State: ListingPending, Admission: AdmissionPending,
		Rate: appauth.Rate{}, BrokerAppID: "broker-1", CreatedAt: 1, UpdatedAt: 1}
	if err := s.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	return l
}

func ownerChangeToPending(t *testing.T, s *SQLiteStore, appID string) {
	t.Helper()
	row, err := s.GetListing(context.Background(), appID)
	if err != nil {
		t.Fatal(err)
	}
	w := CheckWrite{URL: row.URL, Owner: "0xnewowner", Payout: row.Payout, Region: row.Region,
		Rate: row.Rate, SealedOnly: row.SealedOnly, BrokerAppID: row.BrokerAppID,
		Code: row.Code, CodeNote: row.CodeNote, CodeApproved: row.CodeApproved,
		RunningCode: row.RunningCode, CodeReadAt: row.CodeReadAt,
		Note: row.RefreshNote, CheckedAt: row.CheckedAt, State: ListingPending,
		Suspended: row.Suspended, Admission: AdmissionPending}
	stored, err := s.WriteCheck(context.Background(), appID, row.Version, w)
	if err != nil || !stored {
		t.Fatalf("the owner change did not take: %v %v", stored, err)
	}
}

func TestOnceAdmittedThenPrunedIsNotAStrangerAgain(t *testing.T) {
	s := neverTestStore(t)
	neverSeed(t, s, "prov-1", "0xowner1")
	seen, err := s.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AdmitListing(context.Background(), seen, "admin-1", "0xowner1", 100); err != nil || !ok {
		t.Fatalf("the admission failed: %v %v", ok, err)
	}
	ownerChangeToPending(t, s, "prov-1")
	for i := 0; i < 25; i++ {
		if err := s.InsertProviderDecision(context.Background(), Decision{AppID: "prov-1", At: 200 + int64(i), By: "admin-1", Action: "stop", Reason: "r"}); err != nil {
			t.Fatal(err)
		}
	}
	row, err := s.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if row.Admission != AdmissionPending || row.AdmissionOwner == "" {
		t.Fatalf("the row is not in the owner-changed state: %+v", row)
	}
	if err := s.TouchCheckin(context.Background(), "prov-1", 300); err != nil {
		t.Fatal(err)
	}
	never, err := s.NeverAdmittedAppIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if never["prov-1"] {
		t.Fatal("a provider somebody admitted once counts as never admitted")
	}
	dropped, err := s.DropSilentStrangers(context.Background(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if dropped != 0 {
		t.Fatalf("a provider somebody admitted once was dropped as a stranger: %d", dropped)
	}
	if _, err := s.GetListing(context.Background(), "prov-1"); err != nil {
		t.Fatalf("the admitted-once provider is gone: %v", err)
	}
}

func TestOnceAdmittedThenPrunedDoesNotTakeAStrangersPlace(t *testing.T) {
	s := neverTestStore(t)
	neverSeed(t, s, "prov-old", "0xowner-old")
	seen, err := s.GetListing(context.Background(), "prov-old")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AdmitListing(context.Background(), seen, "admin-1", "0xowner-old", 100); err != nil || !ok {
		t.Fatalf("the admission failed: %v %v", ok, err)
	}
	ownerChangeToPending(t, s, "prov-old")
	for i := 0; i < 25; i++ {
		if err := s.InsertProviderDecision(context.Background(), Decision{AppID: "prov-old", At: 200 + int64(i), By: "admin-1", Action: "stop", Reason: "r"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.TouchCheckin(context.Background(), "prov-old", 50); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		appID := "stranger-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		l := neverSeed(t, s, appID, "0xstranger")
		l.LastCheckinAt = int64(60 + i)
		if err := s.TouchCheckin(context.Background(), appID, int64(60+i)); err != nil {
			t.Fatal(err)
		}
	}
	newcomer := &Listing{AppID: "prov-new", URL: "https://prov-new.example", Owner: "0xnew", State: ListingPending, Admission: AdmissionPending, CreatedAt: 400, UpdatedAt: 400}
	if err := s.AddStranger(context.Background(), newcomer, 200); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetListing(context.Background(), "prov-old"); err != nil {
		t.Fatalf("the admitted-once provider was evicted for a stranger: %v", err)
	}
}

func TestACheckInAfterADropCountsAsAStrangerRegardlessOfOldDecisions(t *testing.T) {
	s := neverTestStore(t)
	neverSeed(t, s, "prov-1", "0xowner1")
	if ok, err := s.AdmitWaiting(context.Background(), "prov-1", "0xowner1", 100); err != nil || !ok {
		t.Fatalf("the admission failed: %v %v", ok, err)
	}
	if _, err := s.db.Exec(`DELETE FROM listings WHERE app_id=?`, "prov-1"); err != nil {
		t.Fatal(err)
	}
	if decisions, err := s.ProviderDecisions(context.Background(), "prov-1", 10); err != nil || len(decisions) != 1 {
		t.Fatalf("the decisions of the dropped provider should have stayed: %v %v", decisions, err)
	}
	again := &Listing{AppID: "prov-1", URL: "https://prov-1.example", Owner: "0xowner1", State: ListingPending, Admission: AdmissionPending, CreatedAt: 500, UpdatedAt: 500}
	if err := s.AddStranger(context.Background(), again, 200); err != nil {
		t.Fatal(err)
	}
	never, err := s.NeverAdmittedAppIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !never["prov-1"] {
		t.Fatal("a row that nobody has admitted this time counts as admitted once")
	}
}
