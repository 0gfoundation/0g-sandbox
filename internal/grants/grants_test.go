package grants

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

const (
	ownerA   = "0x00000000000000000000000000000000000000aa"
	granteeB = "0x00000000000000000000000000000000000000bb"
	granteeC = "0x00000000000000000000000000000000000000cc"
)

type fixedNow struct{ t time.Time }

func (f *fixedNow) now() time.Time { return f.t }

func newStore(t *testing.T) (*Store, *miniredis.Miniredis, *fixedNow) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	clock := &fixedNow{t: time.Unix(1_700_000_000, 0)}
	return &Store{RDB: rdb, Now: clock.now}, mr, clock
}

func TestStore_PutGetReplace(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()

	g := Grant{Owner: ownerA, Grantee: granteeB, Actions: []string{"start", "stop"}, ValidUntil: 0, CreatedAt: s.Now().Unix()}
	if err := s.Put(ctx, g); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, ownerA, granteeB)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("expected grant, got nil")
	}
	if got.Owner != ownerA || got.Grantee != granteeB {
		t.Errorf("roundtrip mismatch: %+v", got)
	}
	if len(got.Actions) != 2 || got.Actions[0] != "start" || got.Actions[1] != "stop" {
		t.Errorf("actions mismatch: %v", got.Actions)
	}

	replace := Grant{Owner: ownerA, Grantee: granteeB, Actions: []string{"stop"}, ValidUntil: 0, CreatedAt: s.Now().Unix()}
	if err := s.Put(ctx, replace); err != nil {
		t.Fatal(err)
	}
	got, err = s.Get(ctx, ownerA, granteeB)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got.Actions) != 1 || got.Actions[0] != "stop" {
		t.Errorf("replace failed: %+v", got)
	}
}

func TestStore_KeysAreLowercaseAndCaseInsensitiveLookup(t *testing.T) {
	s, mr, _ := newStore(t)
	ctx := context.Background()

	g := Grant{Owner: "0xABC", Grantee: "0xDEF", Actions: []string{"start"}, ValidUntil: 0, CreatedAt: 1}
	if err := s.Put(ctx, g); err != nil {
		t.Fatal(err)
	}
	if !mr.Exists("grant:0xabc:0xdef") {
		t.Errorf("key must be lowercase, expected grant:0xabc:0xdef")
	}
	if m, _ := mr.SMembers("grants:0xabc"); len(m) != 1 {
		t.Errorf("set grants:0xabc must exist")
	}
	got, err := s.Get(ctx, "0xAbC", "0xdEf")
	if err != nil || got == nil {
		t.Errorf("lookup must be case-insensitive: %v %v", got, err)
	}
}

func TestStore_TTLSetWhenValidUntilPositive(t *testing.T) {
	s, mr, clock := newStore(t)
	ctx := context.Background()

	validUntil := clock.t.Unix() + 3600
	if err := s.Put(ctx, Grant{Owner: ownerA, Grantee: granteeB, Actions: []string{"start"}, ValidUntil: validUntil, CreatedAt: clock.t.Unix()}); err != nil {
		t.Fatal(err)
	}
	ttl := mr.TTL("grant:" + ownerA + ":" + granteeB)
	if ttl <= 0 {
		t.Fatalf("expected a TTL on the grant key, got %v", ttl)
	}
	if ttl > 3600*time.Second || ttl < 3590*time.Second {
		t.Errorf("TTL should end at valid_until (~3600s), got %v", ttl)
	}
}

func TestStore_NoTTLWhenValidUntilZero(t *testing.T) {
	s, mr, _ := newStore(t)
	ctx := context.Background()

	if err := s.Put(ctx, Grant{Owner: ownerA, Grantee: granteeB, Actions: []string{"start"}, ValidUntil: 0, CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if ttl := mr.TTL("grant:" + ownerA + ":" + granteeB); ttl > 0 {
		t.Errorf("valid_until=0 must have no TTL, got %v", ttl)
	}
}

func TestStore_ExpiredGrantIsNil(t *testing.T) {
	s, _, clock := newStore(t)
	ctx := context.Background()

	validUntil := clock.t.Unix() + 60
	if err := s.Put(ctx, Grant{Owner: ownerA, Grantee: granteeB, Actions: []string{"start"}, ValidUntil: validUntil, CreatedAt: clock.t.Unix()}); err != nil {
		t.Fatal(err)
	}
	clock.t = time.Unix(validUntil, 0)
	got, err := s.Get(ctx, ownerA, granteeB)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("expired grant must return nil, got %+v", got)
	}
}

func TestStore_Delete(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()

	if err := s.Put(ctx, Grant{Owner: ownerA, Grantee: granteeB, Actions: []string{"start"}, ValidUntil: 0, CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	revoked, err := s.Delete(ctx, ownerA, granteeB)
	if err != nil || !revoked {
		t.Fatalf("expected revoked=true, got %v %v", revoked, err)
	}
	if got, _ := s.Get(ctx, ownerA, granteeB); got != nil {
		t.Fatalf("grant must be gone after delete")
	}
	again, err := s.Delete(ctx, ownerA, granteeB)
	if err != nil || again {
		t.Fatalf("second delete must be revoked=false, got %v %v", again, err)
	}
}

func TestStore_ListDropsMissingKeys(t *testing.T) {
	s, mr, clock := newStore(t)
	ctx := context.Background()

	if err := s.Put(ctx, Grant{Owner: ownerA, Grantee: granteeB, Actions: []string{"start"}, ValidUntil: 0, CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	expiring := clock.t.Unix() + 30
	if err := s.Put(ctx, Grant{Owner: ownerA, Grantee: granteeC, Actions: []string{"stop"}, ValidUntil: expiring, CreatedAt: clock.t.Unix()}); err != nil {
		t.Fatal(err)
	}
	mr.Del("grant:" + ownerA + ":" + granteeB)

	list, err := s.List(ctx, ownerA)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Grantee != granteeC {
		t.Fatalf("list must drop members whose key is gone: %+v", list)
	}
	if members, _ := mr.SMembers("grants:" + ownerA); len(members) != 1 || members[0] != granteeC {
		t.Errorf("dropped member must be removed from the set, got %v", members)
	}
}

func TestStore_ListOmitsExpired(t *testing.T) {
	s, _, clock := newStore(t)
	ctx := context.Background()

	validUntil := clock.t.Unix() + 10
	if err := s.Put(ctx, Grant{Owner: ownerA, Grantee: granteeB, Actions: []string{"start"}, ValidUntil: validUntil, CreatedAt: clock.t.Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, Grant{Owner: ownerA, Grantee: granteeC, Actions: []string{"stop"}, ValidUntil: 0, CreatedAt: clock.t.Unix()}); err != nil {
		t.Fatal(err)
	}
	clock.t = time.Unix(validUntil, 0)

	list, err := s.List(ctx, ownerA)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Grantee != granteeC {
		t.Fatalf("list must leave out expired grants: %+v", list)
	}
}

func TestStore_Allows(t *testing.T) {
	s, _, _ := newStore(t)
	ctx := context.Background()

	if err := s.Put(ctx, Grant{Owner: ownerA, Grantee: granteeB, Actions: []string{"start", "stop"}, ValidUntil: 0, CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"start", "stop"} {
		ok, err := s.Allows(ctx, ownerA, granteeB, action)
		if err != nil || !ok {
			t.Errorf("Allows(%s): expected true, got %v %v", action, ok, err)
		}
	}
	ok, err := s.Allows(ctx, ownerA, granteeB, "delete")
	if err != nil || ok {
		t.Errorf("Allows(delete): expected false, got %v %v", ok, err)
	}
	ok, err = s.Allows(ctx, ownerA, granteeC, "start")
	if err != nil || ok {
		t.Errorf("Allows for unknown grantee: expected false, got %v %v", ok, err)
	}
}

func TestStore_AllowsExpiredIsFalse(t *testing.T) {
	s, _, clock := newStore(t)
	ctx := context.Background()

	validUntil := clock.t.Unix() + 5
	if err := s.Put(ctx, Grant{Owner: ownerA, Grantee: granteeB, Actions: []string{"start"}, ValidUntil: validUntil, CreatedAt: clock.t.Unix()}); err != nil {
		t.Fatal(err)
	}
	clock.t = time.Unix(validUntil, 0)
	ok, err := s.Allows(ctx, ownerA, granteeB, "start")
	if err != nil || ok {
		t.Errorf("expired grant must not allow, got %v %v", ok, err)
	}
}

func TestParsePayload_Valid(t *testing.T) {
	actions, validUntil, err := ParsePayload([]byte(`{"actions":["start","stop"],"valid_until":0}`), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) != 2 || actions[0] != "start" || actions[1] != "stop" {
		t.Errorf("actions: %v", actions)
	}
	if validUntil != 0 {
		t.Errorf("valid_until: %d", validUntil)
	}

	actions, validUntil, err = ParsePayload([]byte(`{"actions":["stop"],"valid_until":2000}`), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) != 1 || actions[0] != "stop" || validUntil != 2000 {
		t.Errorf("got %v %d", actions, validUntil)
	}

	// Trailing whitespace, such as json.Encoder's newline, is not data.
	if _, _, err := ParsePayload([]byte("{\"actions\":[\"start\"],\"valid_until\":0}\n"), 1000); err != nil {
		t.Errorf("trailing newline: %v", err)
	}
}

func TestParsePayload_Rejections(t *testing.T) {
	now := int64(1000)
	cases := []struct {
		name string
		raw  string
	}{
		{"unknown field", `{"actions":["start"],"valid_until":0,"extra":1}`},
		{"empty actions", `{"actions":[],"valid_until":0}`},
		{"action outside the set", `{"actions":["delete"],"valid_until":0}`},
		{"mixed valid and invalid", `{"actions":["start","delete"],"valid_until":0}`},
		{"duplicate actions", `{"actions":["start","start"],"valid_until":0}`},
		{"valid_until in the past", `{"actions":["start"],"valid_until":999}`},
		{"valid_until equals now", `{"actions":["start"],"valid_until":1000}`},
		{"negative valid_until", `{"actions":["start"],"valid_until":-5}`},
		{"missing actions", `{"valid_until":0}`},
		{"malformed json", `{"actions":`},
		{"a second object after it", `{"actions":["start"],"valid_until":0}{"actions":["stop"]}`},
		{"invalid bytes after it", `{"actions":["start"],"valid_until":0} trailing`},
		{"empty body", ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := ParsePayload([]byte(tc.raw), now); err == nil {
				t.Errorf("%s: expected error, got none", tc.name)
			}
		})
	}
}
