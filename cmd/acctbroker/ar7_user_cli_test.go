package main_test

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

func runUserWorld(t *testing.T, args ...string) string {
	t.Helper()
	out, err := runUser(t, args...)
	if err == nil && !strings.Contains(out, "unknown subcommand: account") && args[0] == "account" {
	}
	return out
	return out
}

func TestAR7CreateSendsTheNewWishes(t *testing.T) {
	w := newWorld(t)
	base := []string{"--api", w.url, "--key", hex.EncodeToString(crypto.FromECDSA(w.userKey))}
	out := runUserWorld(t, append([]string{"create", "--snapshot", "agentdna-base", "--name", "agent-1", "--sealed-only"}, base...)...)
	if !strings.Contains(out, "no provider can serve this create") || !strings.Contains(out, "sealed_only=1") {
		t.Fatalf("sealed-only wish never reached the broker:\n%s", out)
	}
	out = runUserWorld(t, append([]string{"create", "--snapshot", "agentdna-base", "--region", "eu-west,narnia"}, base...)...)
	if !strings.Contains(out, "regions=1") {
		t.Fatalf("region wish never reached the broker:\n%s", out)
	}
	out = runUserWorld(t, append([]string{"create", "--region", "eu-west"}, base...)...)
	if !strings.Contains(out, "snapshot") {
		t.Fatalf("a create without a snapshot or an image must be refused:\n%s", out)
	}
	knownImage := "sha256:" + strings.Repeat("ab", 32)
	out = runUserWorld(t, append([]string{"create", "--snapshot", "agentdna-base", "--image-hash", knownImage}, base...)...)
	if !strings.Contains(out, "snapshot=1") {
		t.Fatalf("image wish never reached the broker:\n%s", out)
	}
}

func TestAR7CreateNamesTheBrokerFourHundred(t *testing.T) {
	w := newWorld(t)
	base := []string{"--api", w.url, "--key", hex.EncodeToString(crypto.FromECDSA(w.userKey))}
	out := runUserWorld(t, append([]string{"create", "--snapshot", "agentdna-base", "--image-hash", "not-a-hash"}, base...)...)
	if !strings.Contains(out, "the server does not accept image_hash") {
		t.Fatalf("the broker's 400 was not shown:\n%s", out)
	}
	out = runUserWorld(t, append([]string{"create", "--snapshot", "agentdna-base", "--region", "eu-west,narnia"}, base...)...)
	if !strings.Contains(out, "the server does not accept regions") {
		t.Fatalf("the broker's 400 was not shown:\n%s", out)
	}
}

func TestAR7AccountShowsLeftRunningSpentAndSandboxes(t *testing.T) {
	w := newWorld(t)
	base := []string{"--api", w.url, "--key", hex.EncodeToString(crypto.FromECDSA(w.userKey))}
	out := runUserWorld(t, append([]string{"create", "--snapshot", "agentdna-base", "--name", "agent-1"}, base...)...)
	if !strings.Contains(out, "sbx-e2e") {
		t.Fatalf("create: %s", out)
	}
	out = runUserWorld(t, append([]string{"account"}, base...)...)
	for _, want := range []string{"Left: $", "Running: $0.0378 per hour", "Spent today: $", "Spent this month: $", "sbx-e2e"} {
		if !strings.Contains(out, want) {
			t.Fatalf("account view misses %q:\n%s", want, out)
		}
	}
}

func TestAR7AccountJsonPrintsTheAnswerAsItCame(t *testing.T) {
	w := newWorld(t)
	base := []string{"--api", w.url, "--key", hex.EncodeToString(crypto.FromECDSA(w.userKey))}
	out := runUserWorld(t, append([]string{"account", "--json"}, base...)...)
	var answer struct {
		AccountID   string `json:"account_id"`
		PrincipalID string `json:"principal_id"`
		Serve       bool   `json:"serve"`
		Spent       struct {
			TodayMicros int64 `json:"today_micros"`
			MonthMicros int64 `json:"month_micros"`
		} `json:"spent"`
		Sandboxes []map[string]any `json:"sandboxes"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &answer); err != nil {
		t.Fatalf("account --json did not print the answer as it is:\n%s", out)
	}
	if answer.AccountID != "acc-1" || answer.PrincipalID != "pr-1" || !answer.Serve {
		t.Fatalf("account --json answer = %s", out)
	}
}

func TestAR7AccountOfAnEmptyAccount(t *testing.T) {
	w := newWorld(t)
	base := []string{"--api", w.url, "--key", hex.EncodeToString(crypto.FromECDSA(w.userKey))}
	out := runUserWorld(t, append([]string{"account"}, base...)...)
	if !strings.Contains(out, "Running: $0.0000 per hour") || !strings.Contains(out, "Open sandboxes: 0") {
		t.Fatalf("the empty account's view:\n%s", out)
	}
}
