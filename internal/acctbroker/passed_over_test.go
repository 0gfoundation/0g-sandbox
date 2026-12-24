package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

type providerAnswers map[string]func(ctx context.Context) (int, string, error)

func (f *userFixture) answerWith(answers providerAnswers) *[]string {
	asked := &[]string{}
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, _, _ []byte) (int, []byte, error) {
		*asked = append(*asked, l.AppID)
		code, body, err := answers[l.AppID](ctx)
		return code, []byte(body), err
	})
	return asked
}

func made(id string) func(context.Context) (int, string, error) {
	return func(context.Context) (int, string, error) {
		return http.StatusOK, `{"id":"` + id + `","cpu":2,"memory":4,"disk":10,"state":"started"}`, nil
	}
}

func refusesTheBroker(context.Context) (int, string, error) {
	return http.StatusUnauthorized, `{"error":"appauth: app is not trusted"}`, nil
}

func leavesItUnanswered(context.Context) (int, string, error) { return 0, "", ErrRequestUnanswered }

func TestAProviderThatRefusesTheBrokersSignatureIsPassedOver(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.answerWith(providerAnswers{"prov-1": refusesTheBroker, "prov-2": made("sbx-2")})
	rec := f.create(t, nil)
	var got struct {
		Provider string `json:"provider_app_id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Code != http.StatusOK || got.Provider != "prov-2" {
		t.Fatalf("create = %d %s, want a sandbox at the next provider", rec.Code, rec.Body)
	}
	f.answerWith(providerAnswers{"prov-1": refusesTheBroker, "prov-2": refusesTheBroker})
	if rec := f.create(t, nil); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"create_failed"`) {
		t.Errorf("create = %d %s, want 503 create_failed: the user's own signature was fine", rec.Code, rec.Body)
	}
	for _, call := range [][2]string{{http.MethodGet, ""}, {http.MethodPost, "/start"}} {
		if code, body := f.call(t, call[0], "/api/sandbox/sbx-2"+call[1], nil, nil); code != http.StatusBadGateway || !strings.Contains(string(body), "provider_unreachable") {
			t.Errorf("%s%s = %d %s, want 502 provider_unreachable", call[0], call[1], code, body)
		}
	}
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/sbx-2/stop", nil, nil); code != http.StatusAccepted || !strings.Contains(string(body), `"stopping"`) {
		t.Errorf("stop = %d %s, want 202 stopping: the stop counts without the provider", code, body)
	}
}

func TestAProviderThatLeftACreateUnansweredIsTriedLast(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	now := f.br.Now()
	f.br.Now = func() time.Time { return now }
	answers := providerAnswers{"prov-1": leavesItUnanswered, "prov-2": made("sbx-a")}
	asked := f.answerWith(answers)
	if rec := f.create(t, nil); rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("create = %d %s, want 504 from the cheapest provider", rec.Code, rec.Body)
	}
	if rec := f.create(t, nil); rec.Code != http.StatusOK {
		t.Fatalf("the next create = %d %s, want a sandbox at the other provider", rec.Code, rec.Body)
	}
	if rec := f.create(t, func(m map[string]any) { m["provider_app_id"] = "prov-1" }); rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("a create that names the provider = %d %s, want it tried", rec.Code, rec.Body)
	}
	now = now.Add(10*time.Minute + time.Second)
	answers["prov-1"] = made("sbx-b")
	if rec := f.create(t, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "prov-1") {
		t.Fatalf("ten minutes later = %d %s, want the cheapest provider again", rec.Code, rec.Body)
	}
	if got := strings.Join(*asked, " "); got != "prov-1 prov-2 prov-1 prov-1" {
		t.Errorf("asked %s", got)
	}
}

func TestAUserWhoHangsUpDoesNotMoveAProviderToTheEnd(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	ctx, hangUp := context.WithCancel(context.Background())
	f.answerWith(providerAnswers{"prov-1": func(context.Context) (int, string, error) { hangUp(); return 0, "", ErrRequestUnanswered }})
	f.br.handleCreate(ctx, &userContext{address: f.addr, key: f.accounts.keys[f.addr], arrived: f.br.Now()}, createBody(f, nil))
	asked := f.answerWith(providerAnswers{"prov-1": made("sbx-c")})
	if rec := f.create(t, nil); rec.Code != http.StatusOK || (*asked)[0] != "prov-1" {
		t.Fatalf("create = %d %s after %v, want the cheapest provider first", rec.Code, rec.Body, *asked)
	}
}

func TestARouteThatIsNotOfferedSaysSo(t *testing.T) {
	f := newUserFixture(t)
	for _, path := range []string{"/api/toolbox", "/api/sandbox/sbx-1/labels"} {
		if code, body := f.call(t, http.MethodPost, path, []byte(`{}`), nil); code != http.StatusForbidden || !strings.Contains(string(body), `"not_offered"`) {
			t.Errorf("%s = %d %q, want 403 not_offered", path, code, body)
		}
	}
}
