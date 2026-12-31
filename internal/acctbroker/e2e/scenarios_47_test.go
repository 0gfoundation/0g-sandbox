package e2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/settler"
)

// A customer starts his sandbox, sends a crowd of archives, which the runtime
// refuses one after the other, and a stop behind them. However long the stop
// then waits at the provider, what runs meanwhile is paid for.
func TestS47ACrowdOfArchivesInFrontOfAStopBuysNothing(t *testing.T) {
	t.Run("started right after the report", func(t *testing.T) { archivesInFrontOfAStop(t, 1) })
	t.Run("started half a minute after it", func(t *testing.T) { archivesInFrontOfAStop(t, 30) })
}

func archivesInFrontOfAStop(t *testing.T, startAt int64) {
	t.Parallel()
	const second, archives, cycles = 100 * time.Millisecond, 110, 2 // a tenth of a second stands for a second
	e := readyEnv(t)
	id := e.placed(t, `{"snapshot":"snap-1"}`)
	e.runFor(3 * time.Minute)
	path := "/api/sandbox/" + id

	var mu sync.Mutex
	var stoppedAt int64
	var asked atomic.Int64
	e.daytonaS.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/archive"):
			asked.Add(1)
			time.Sleep(second / 2)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"statusCode":400,"message":"Sandbox is not stopped"}`)) //nolint:errcheck
			return
		case strings.HasSuffix(r.URL.Path, "/stop"):
			mu.Lock()
			stoppedAt = e.clock.Now().Unix()
			mu.Unlock()
		}
		e.daytonaF.ServeHTTP(w, r)
	})

	// The provider's own stops, in turn with the broker's requests as its main program has them.
	account := e.prov.handler.Account
	ctx, cancel := context.WithCancel(context.Background())
	queued := make(chan settler.StopSignal, 100)
	reporter := acctusage.NewReporter(acctusage.ReporterDeps{
		Ledger: e.prov.ledger, Lister: e.prov.daytona, SignKey: e.prov.key, OwnAppID: provApp, BrokerAppID: brokerApp,
		BrokerURL: e.brokerURL(), MaxStaleSecs: 600, Mock: true, Alerter: alert.Nop{}, Starts: &account.Starts, Now: e.clock.Now, Log: zap.NewNop(),
		QueueStop: func(ctx context.Context, id, reason string) error {
			return settler.QueueAccountStop(ctx, e.prov.rdb, queued, id, reason, zap.NewNop())
		},
	})
	var background sync.WaitGroup
	t.Cleanup(func() { cancel(); background.Wait() })
	background.Add(2)
	go func() {
		defer background.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case sig := <-queued:
				done, err := account.Turns.Lock(ctx, sig.SandboxID)
				if err != nil {
					return
				}
				marker := "stop:sandbox:" + sig.SandboxID
				if e.prov.rdb.Exists(ctx, marker).Val() == 1 && e.daytonaF.state(sig.SandboxID) == "started" {
					e.prov.daytona.StopSandbox(ctx, sig.SandboxID) //nolint:errcheck
				}
				e.prov.rdb.Del(ctx, marker)
				done()
			}
		}
	}()
	go func() {
		defer background.Done()
		for i := 1; ; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(second):
			}
			e.clock.Advance(time.Second)
			if i%15 != 0 {
				continue
			}
			e.prov.sampler.Tick(ctx)
			if e.clock.Now().Unix()%60 == 0 {
				reporter.ReportOnce(ctx) //nolint:errcheck
			}
			e.brokerPass()
		}
	}()
	atSecond := func(n int64) {
		for e.clock.Now().Unix()%60 != n {
			time.Sleep(second / 20)
		}
	}

	if code, _ := e.userDo(t, http.MethodPost, path+"/stop", []byte("{}")); code != http.StatusOK {
		t.Fatalf("the first stop: %d", code)
	}
	atSecond(1)
	atSecond(0) // whatever ran before is reported and paid by then
	time.Sleep(second / 2)
	before := e.balance()
	e.mu.Lock()
	seen := len(e.usageReports)
	e.mu.Unlock()
	var ran int64
	for range cycles {
		atSecond(startAt)
		if code, body := e.userDo(t, http.MethodPost, path+"/start", []byte("{}")); code != http.StatusOK {
			t.Fatalf("start: %d %s", code, body)
		}
		up := e.clock.Now().Unix()
		had := asked.Load()
		var sent sync.WaitGroup
		for range archives {
			sent.Add(1)
			go func() { defer sent.Done(); e.userDo(t, http.MethodPost, path+"/archive", []byte("{}")) }()
		}
		for asked.Load() == had {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(second)
		e.userDo(t, http.MethodPost, path+"/stop", []byte("{}"))
		sent.Wait()
		mu.Lock()
		ran += stoppedAt - up
		mu.Unlock()
	}
	atSecond(1)
	time.Sleep(65 * second)
	cancel()
	background.Wait()

	var minutes int64
	e.mu.Lock()
	for _, raw := range e.usageReports[seen:] {
		var report struct {
			Items []struct {
				Present bool `json:"present"`
			} `json:"items"`
		}
		json.Unmarshal([]byte(raw), &report) //nolint:errcheck
		for _, it := range report.Items {
			if it.Present {
				minutes++
			}
		}
	}
	e.mu.Unlock()
	disk := minutes * appauth.Amount(10*1000, e.rate.DiskGBKMinMicros)
	aMinute := appauth.Amount(2*60*1000, e.rate.CPUKSecMicros) + appauth.Amount(4*60*1000, e.rate.MemGBKSecMicros)
	paid := (before - e.balance() - disk) * 60 / aMinute
	t.Logf("in %d rounds it ran %d s, %d of them were paid for", cycles, ran, paid)
	if ran-paid > cycles*15 {
		t.Errorf("it ran %d s and %d of them were paid for; what runs between two samples of the provider, 15 s apart, may be missing in each round, no more", ran, paid)
	}
}
