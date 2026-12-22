package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAnAccountCallForASandboxThatIsGoneAnswers404AndWithoutALookup503(t *testing.T) {
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(broken.Close)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/sandbox/sb-gone"},
		{http.MethodDelete, "/api/sandbox/sb-gone"},
		{http.MethodPost, "/api/sandbox/sb-gone/start"},
		{http.MethodPost, "/api/sandbox/sb-gone/stop"},
		{http.MethodPost, "/api/sandbox/sb-gone/archive"},
	} {
		if w := newAccountRouteFixture(t, nil).do(t, c.method, c.path, nil, basePayload()); w.Code != http.StatusNotFound {
			t.Errorf("%s %s, the runtime no longer has it: want 404, got %d %s", c.method, c.path, w.Code, w.Body.String())
		}
		f := newAccountRouteFixtureRaw(t, broken, &[][]byte{})
		if w := f.do(t, c.method, c.path, nil, basePayload()); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s, the runtime cannot say: want 503, got %d %s", c.method, c.path, w.Code, w.Body.String())
		}
	}
}
