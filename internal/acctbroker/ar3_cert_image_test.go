package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

var ar3Image = "sha256:" + strings.Repeat("aa", 32)
var ar3WrongImage = "sha256:" + strings.Repeat("bb", 32)

func ar3CertEnv(image string) string {
	cert, _ := json.Marshal(map[string]any{"image_hash": image})
	env, _ := json.Marshal(map[string]any{"SANDBOX_SEAL_ATTESTATION": string(cert)})
	return string(env)
}

func ar3BadCertEnv() string {
	env, _ := json.Marshal(map[string]any{"SANDBOX_SEAL_ATTESTATION": `<cert at "13:00">`})
	return string(env)
}

func ar3SealedCreate(t *testing.T, f *userFixture, imageWish bool) (int, map[string]any) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	body := map[string]any{"snapshot": "agentdna-base", "sealed": true, "provider_app_id": "prov-1"}
	if imageWish {
		body["image_hash"] = ar3Image
	}
	raw, _ := json.Marshal(body)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
	var parsed map[string]any
	json.Unmarshal(resp, &parsed)
	return code, parsed
}

func ar3ImageProvider(t *testing.T, f *userFixture) {
	t.Helper()
	raw, _ := json.Marshal([]map[string]any{{"name": "agentdna-base", "state": "active", "cpu": 2, "mem": 4, "disk": 10, "image_hash": ar3Image}})
	f.prov1.snapshots.Store(string(raw))
	f.addListings()
}

func TestAR3RightHashIsAccepted(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	f.prov1.answerEnv.Store(ar3CertEnv(ar3Image))
	code, parsed := ar3SealedCreate(t, f, true)
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	env, _ := parsed["env"].(map[string]any)
	if env == nil || env["SANDBOX_SEAL_ATTESTATION"] == "" {
		t.Fatalf("certificate lost: %v", parsed)
	}
}

func TestAR3WrongHashIsRefusedAndDeleted(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	f.prov1.answerEnv.Store(ar3CertEnv(ar3WrongImage))
	code, parsed := ar3SealedCreate(t, f, false)
	if code != http.StatusConflict {
		t.Fatalf("wrong hash: code %d body %v", code, parsed)
	}
	if parsed["order"] != ar3Image || parsed["sandbox"] != ar3WrongImage {
		t.Fatalf("mismatch body = %v", parsed)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("orders = %+v", orders)
	}
	deletes, err := f.store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	if len(deletes) != 1 || deletes[0].SandboxID == "" {
		t.Fatalf("the mismatching sandbox is not queued for deletion: %+v", deletes)
	}
	if f.prov1.deletes.Load() != 0 {
		t.Fatalf("the check sent the delete itself: %d", f.prov1.deletes.Load())
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.prov1.deletes.Load() != 1 {
		t.Fatalf("mismatch delete not sent by the queue: %d", f.prov1.deletes.Load())
	}
}

func TestAR3NoCertificateWithAnImageWishIsRefused(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	code, parsed := ar3SealedCreate(t, f, true)
	if code != http.StatusConflict {
		t.Fatalf("no certificate, image wish: code %d body %v", code, parsed)
	}
	if parsed["error"] != "image_mismatch" || parsed["sandbox"] != "" || parsed["order"] != ar3Image {
		t.Fatalf("mismatch body = %v", parsed)
	}
}

func TestAR3NoCertificateWithoutAnImageWishStillSucceeds(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	code, _ := ar3SealedCreate(t, f, false)
	if code != http.StatusOK {
		t.Fatalf("no certificate, no image wish: code %d", code)
	}
}

func TestAR3CertificateThatIsNotJSONIsRefusedWithAnImageWish(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	f.prov1.answerEnv.Store(ar3BadCertEnv())
	code, parsed := ar3SealedCreate(t, f, true)
	if code != http.StatusConflict || parsed["error"] != "image_mismatch" {
		t.Fatalf("bad certificate: code %d body %v", code, parsed)
	}
	if parsed["sandbox"] != "" || parsed["order"] != ar3Image {
		t.Fatalf("mismatch body = %v", parsed)
	}
}

func TestAR3ProviderWithoutAdvertisedHashIsNotChecked(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.answerEnv.Store(ar3CertEnv(ar3WrongImage))
	code, parsed := ar3SealedCreate(t, f, false)
	if code != http.StatusOK {
		t.Fatalf("no advertised hash: code %d body %v", code, parsed)
	}
}

func TestAR3UnsealedCreateDoesNotNeedACertificate(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw, _ := json.Marshal(map[string]any{"snapshot": "agentdna-base", "image_hash": ar3Image, "provider_app_id": "prov-1"})
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
	if code != http.StatusOK {
		t.Fatalf("unsealed create: code %d", code)
	}
}

func TestAR3MismatchAlertsOncePerProviderAndHour(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	f.prov1.answerEnv.Store(ar3CertEnv(ar3WrongImage))
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	for i := 0; i < 2; i++ {
		code, _ := ar3SealedCreate(t, f, false)
		if code != http.StatusConflict {
			t.Fatalf("create %d: code %d", i, code)
		}
	}
	if got := len(rec.ofKind(alertKindSealedImageMismatch)); got != 1 {
		t.Fatalf("alerts = %d after two mismatches", got)
	}
	later := f.br.Now().Add(2 * time.Hour)
	f.br.Now = func() time.Time { return later }
	code, _ := ar3SealedCreate(t, f, false)
	if code != http.StatusConflict {
		t.Fatalf("create after an hour: code %d", code)
	}
	if got := len(rec.ofKind(alertKindSealedImageMismatch)); got != 2 {
		t.Fatalf("alerts = %d after the hour passed", got)
	}
}

func TestAR3TheReaperFindsAndDeletesTheSandboxOfAKilledCheck(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	f.prov1.answerEnv.Store(ar3CertEnv(ar3WrongImage))
	split, _, err := splitCreateBody([]byte(fmt.Sprintf(`{"snapshot":"agentdna-base","sealed":true,"image_hash":%q}`, ar3Image)))
	if err != nil {
		t.Fatal(err)
	}
	now := f.br.Now().Unix()
	order := &Order{ID: "ord-ar3", ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr,
		CPU: 2, MemGB: 4, DiskGB: 10, Rate: f.prov1.rate, State: OrderPlacing, CreatedAt: now, UpdatedAt: now}
	payload, _ := json.Marshal(map[string]any{"account_id": "acc-1", "principal_id": "pr-1", "key_id": f.addr, "order_id": "ord-ar3"})
	if err := f.store.PlaceOrder(context.Background(), order, now+300, now, split.forwardFor("agentdna-base"), payload); err != nil {
		t.Fatal(err)
	}
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	later := f.br.Now().Add(reaperQuietAfter + orderClaimSpan)
	f.br.Now = func() time.Time { return later }
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	after, _ := f.store.GetOrder(context.Background(), "ord-ar3")
	if after.State != OrderAbandoned {
		t.Fatalf("order = %s", after.State)
	}
	deletes, _ := f.store.DueProviderDeletes(context.Background(), farFuture)
	if len(deletes) != 1 || deletes[0].SandboxID == "" {
		t.Fatalf("deletes = %+v", deletes)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.prov1.deletes.Load() != 1 {
		t.Fatalf("the delete of the dead check's sandbox was not sent: %d", f.prov1.deletes.Load())
	}
}
