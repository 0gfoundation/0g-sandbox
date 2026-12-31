package e2e_test

import (
	"net/http"
	"testing"
	"time"
)

func TestS38WhoeverStartsASandboxPaysForIt(t *testing.T) {
	e := readyEnv(t)
	id := e.placed(t, `{"snapshot":"snap-1"}`)
	e.runFor(2 * time.Minute)
	e.suspendKey(e.private.userAddr, true)
	e.pushKeyEvent("key")
	e.runFor(3 * time.Minute)
	if st := e.daytonaF.state(id); st != "stopped" {
		t.Fatalf("three minutes after its key was revoked the sandbox is %s, want stopped", st)
	}
	second := e.private.secondKey
	if code, out := e.userAs(t, second, http.MethodPost, "/api/sandbox/"+id+"/start", nil); code != http.StatusOK {
		t.Fatalf("another key of the account starts it: %d %v, want 200", code, out)
	}
	if o := e.orderOf(t, id); o.PrincipalID != "pr-2" || o.KeyID != keyAddr(second) {
		t.Errorf("the order belongs to %s/%s, want the key that started it", o.PrincipalID, o.KeyID)
	}
	e.runFor(time.Minute)
	b0 := e.balance()
	e.runFor(3 * time.Minute)
	if st, v := e.daytonaF.state(id), e.lastAnswer(t, id); st != "started" || v != "continue" {
		t.Errorf("four minutes later: state %s, verdict %s, want started and continue", st, v)
	}
	if got, want := b0-e.balance(), 3*e.minuteAt(e.rate); got != want {
		t.Errorf("three minutes billed %d, want %d", got, want)
	}
}
