package proxy

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

type unreadableKeys struct{ prefix string }

func (h unreadableKeys) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h unreadableKeys) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		for _, a := range cmd.Args()[1:] {
			if key, ok := a.(string); ok && strings.HasPrefix(key, h.prefix) {
				cmd.SetErr(errors.New("the store is down"))
				return cmd.Err()
			}
		}
		return next(ctx, cmd)
	}
}

func (h unreadableKeys) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func TestAnUnreadableRecordAnswers503UnlessTheLabelsDecide(t *testing.T) {
	unlabelled := daytona.Sandbox{ID: "sb-rec", State: "started"}
	labelled := daytona.Sandbox{ID: "sb-lab", State: "started", Labels: map[string]string{
		"daytona-owner": "acct:acc-1", "0g-billing": "account", "0g-order": "o-lab",
	}}
	f := newAccountRouteFixture(t, []daytona.Sandbox{unlabelled, labelled})
	if err := f.h.Account.Ledger.Create(context.Background(), acctusage.Record{
		SandboxID: "sb-rec", OrderID: "o-rec", AccountID: "acc-1",
		Rate: "1000:2000:3000", CPU: 1, MemGB: 1, DiskGB: 1,
	}); err != nil {
		t.Fatal(err)
	}
	f.rdb.AddHook(unreadableKeys{prefix: "acct:ledger:"})

	if w := f.do(t, http.MethodGet, "/api/sandbox/sb-rec", nil, basePayload()); w.Code != http.StatusServiceUnavailable {
		t.Errorf("its own user must be told to retry, not that access is forbidden: got %d %s", w.Code, w.Body.String())
	}
	if w := f.do(t, http.MethodGet, "/api/sandbox/sb-lab", nil, basePayload()); w.Code != http.StatusOK {
		t.Errorf("the labels of a labelled sandbox are enough: got %d %s", w.Code, w.Body.String())
	}
}
