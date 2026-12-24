package acctusage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

type partsBroker struct {
	srv     *httptest.Server
	mu      sync.Mutex
	parts   [][]string
	windows []int64
	answer  func(part int, w http.ResponseWriter)
}

func newPartsBroker(t *testing.T) *partsBroker {
	b := &partsBroker{}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body reportBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		var ids []string
		for _, item := range body.Items {
			ids = append(ids, item.SandboxID)
		}
		b.mu.Lock()
		b.parts, b.windows = append(b.parts, ids), append(b.windows, body.WindowStart)
		n, answer := len(b.parts), b.answer
		b.mu.Unlock()
		if answer != nil {
			answer(n, w)
			return
		}
		w.Write([]byte(`{"sandboxes":{}}`)) //nolint:errcheck
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *partsBroker) take() (sizes []int, ids []string, windows []int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, part := range b.parts {
		sizes = append(sizes, len(part))
		ids = append(ids, part...)
	}
	windows = b.windows
	b.parts, b.windows = nil, nil
	return sizes, ids, windows
}

func TestAMinuteWithManySandboxesGoesOutInParts(t *testing.T) {
	items := reportItems
	reportItems = 5
	defer func() { reportItems = items }()
	broker := newPartsBroker(t)
	f := newReporterFixture(t, broker.srv.URL)
	seed := func(start int64) (ids []string) {
		for i := range 12 {
			id := fmt.Sprintf("sb-%02d", i)
			ids = append(ids, id)
			if err := f.ledger.AddWindow(context.Background(), seededWindow(id, start, 60, false)); err != nil {
				t.Fatal(err)
			}
		}
		return ids
	}
	all := seed(anchor)
	f.clock.t = anchor + 120
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sizes, ids, windows := broker.take(); !slices.Equal(sizes, []int{5, 5, 2}) || !slices.Equal(ids, all) || !slices.Equal(windows, []int64{anchor, anchor, anchor}) {
		t.Fatalf("sent %v with %v for the minutes %v", sizes, ids, windows)
	}

	seed(anchor + 60)
	f.clock.t = anchor + 180
	broker.answer = func(part int, w http.ResponseWriter) {
		if part == 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write([]byte(`{"sandboxes":{}}`)) //nolint:errcheck
	}
	if err := f.reporter.ReportOnce(context.Background()); err == nil {
		t.Fatal("a part that the broker did not take is an error")
	}
	if sizes, _, _ := broker.take(); !slices.Equal(sizes, []int{5, 5}) {
		t.Fatalf("after a part that was not taken nothing more is sent, got %v", sizes)
	}
	broker.answer = nil
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sizes, ids, _ := broker.take(); !slices.Equal(sizes, []int{5, 2}) || !slices.Equal(ids, all[5:]) {
		t.Fatalf("only what was not acknowledged is sent again, got %v with %v", sizes, ids)
	}
}

func TestAnAnswerThatIsNotWholeAcknowledgesNothing(t *testing.T) {
	limit := answerLimit
	answerLimit = 1000
	defer func() { answerLimit = limit }()
	whole := `{"sandboxes":{"sb-1":{"verdict":"continue","reason":""}}}`
	for _, c := range []struct {
		name   string
		answer func(w http.ResponseWriter)
		again  bool
	}{
		{"whole", func(w http.ResponseWriter) { fmt.Fprint(w, whole) }, false},
		{"as long as it may be", func(w http.ResponseWriter) { fmt.Fprint(w, whole+strings.Repeat(" ", answerLimit-len(whole))) }, false},
		{"longer", func(w http.ResponseWriter) { fmt.Fprint(w, whole+strings.Repeat(" ", answerLimit-len(whole)+1)) }, true},
		{"broken off", func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", fmt.Sprint(len(whole)+1))
			fmt.Fprint(w, whole)
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			broker := newPartsBroker(t)
			broker.answer = func(_ int, w http.ResponseWriter) { c.answer(w) }
			f := newReporterFixture(t, broker.srv.URL)
			if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
				t.Fatal(err)
			}
			f.clock.t = anchor + 120
			if err := f.reporter.ReportOnce(context.Background()); err != nil != c.again {
				t.Fatalf("the report: %v", err)
			}
			broker.take()
			broker.answer = nil
			if err := f.reporter.ReportOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, ids, _ := broker.take(); slices.Equal(ids, []string{"sb-1"}) != c.again {
				t.Fatalf("the next report has %v", ids)
			}
		})
	}
}
