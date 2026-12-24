package e2e_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func TestS45StartsThatFailHideNoRunTime(t *testing.T) {
	e := readyEnv(t)
	refused := func(w http.ResponseWriter, why string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"statusCode":400,"message":"` + why + `"}`))
	}
	comingUp := true
	underWay := make(chan struct{}, 1)
	e.daytonaS.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/stop"):
			refused(w, "State change in progress") // for as long as this test needs the sandbox up
			return
		case strings.HasSuffix(r.URL.Path, "/start"):
			e.mu.Lock()
			seen := len(e.usageAnswers)
			e.mu.Unlock()
			underWay <- struct{}{}
			for i := 0; i < 400; i++ { // as long as the broker takes to read a report
				e.mu.Lock()
				read := len(e.usageAnswers) > seen
				e.mu.Unlock()
				if read {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			refused(w, "Sandbox is not in valid state")
			return
		}
		e.daytonaF.ServeHTTP(w, r)
	})
	before := e.balance()
	id := e.placed(t, `{"snapshot":"snap-1"}`)
	if code, body := e.user(t, http.MethodPost, "/api/sandbox/"+id+"/stop", "{}"); code != http.StatusAccepted || !comingUp {
		t.Fatalf("a stop of what comes up: %d %v", code, body)
	}
	const minutes = 12
	answered := make(chan int, minutes)
	for i := 0; i < minutes; i++ {
		e.mu.Lock()
		e.duringUsage = func() {
			go func() {
				code, _ := e.userDo(t, http.MethodPost, "/api/sandbox/"+id+"/start", []byte("{}"))
				answered <- code
			}()
			<-underWay
		}
		e.mu.Unlock()
		e.runFor(time.Minute)
		if code := <-answered; code != http.StatusBadRequest {
			t.Fatalf("start %d = %d, want the provider's 400", i, code)
		}
	}
	disk := appauth.Amount(10*1000, e.rate.DiskGBKMinMicros)
	run := appauth.Amount(2*60*1000, e.rate.CPUKSecMicros) + appauth.Amount(4*60*1000, e.rate.MemGBKSecMicros)
	if ran := before - e.balance() - minutes*disk; ran < (minutes-1)*run || ran > minutes*run {
		t.Errorf("it ran for %d minutes, run seconds of %.1f were charged", minutes, float64(ran)/float64(run))
	}
}

func TestS46AMinuteSentAgainStopsNothingThatWasStartedSince(t *testing.T) {
	e := readyEnv(t)
	id := e.placed(t, `{"snapshot":"snap-1"}`)
	e.runFor(3 * time.Minute)
	e.provDown.Store(true)
	if code, body := e.user(t, http.MethodPost, "/api/sandbox/"+id+"/stop", "{}"); code != http.StatusAccepted {
		t.Fatalf("a stop that does not get through: %d %v", code, body)
	}
	e.provDown.Store(false)
	e.loseUsageAnswers.Store(1)
	e.runFor(time.Minute)
	e.step15()
	if code, body := e.user(t, http.MethodPost, "/api/sandbox/"+id+"/start", "{}"); code != http.StatusOK {
		t.Fatalf("start: %d %v", code, body)
	}
	e.runFor(2 * time.Minute)
	if state := e.daytonaF.state(id); state != "started" {
		reason, _ := e.provStops.Load(id)
		t.Errorf("the last word was the start, and the sandbox is %s for %v", state, reason)
	}
}
