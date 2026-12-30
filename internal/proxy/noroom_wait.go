package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

var (
	leavesWithin = 12 * time.Second
	countedAfter = 2 * time.Second
	lookEvery    = 250 * time.Millisecond
)

const startAnswersWithin = 2 * time.Minute

type callerKey struct{}

func withoutItsCaller(ctx context.Context) context.Context {
	return context.WithValue(context.WithoutCancel(ctx), callerKey{}, ctx)
}

func callerOf(ctx context.Context) context.Context {
	if caller, goesOnWithout := ctx.Value(callerKey{}).(context.Context); goesOnWithout {
		return caller
	}
	return ctx
}

type roomTransport struct {
	next    http.RoundTripper
	runtime *daytona.Client
}

func (t *roomTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if noRoomFor(req) == "" {
		return t.next.RoundTrip(req)
	}
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	send := func() (*http.Response, bool, error) {
		again := req.Clone(req.Context())
		again.Body, again.ContentLength = http.NoBody, int64(len(body))
		if len(body) > 0 {
			again.Body = io.NopCloser(bytes.NewReader(body))
		}
		resp, err := t.next.RoundTrip(again)
		if err != nil {
			return nil, false, err
		}
		stopHelps, err := wouldAStopHelp(resp)
		if err != nil {
			return nil, false, err
		}
		return resp, stopHelps, nil
	}
	resp, stopHelps, err := send()
	if err != nil || !stopHelps {
		return resp, err
	}
	caller := callerOf(req.Context())
	waits, done := context.WithTimeout(caller, leavesWithin)
	defer done()
	leaving := t.leaving(waits, t.ownerOf(waits, req, body))
	if pause(waits, lookEvery) {
		if resp, stopHelps, err = send(); err != nil {
			return nil, err
		}
	}
	for stopHelps && len(leaving) > 0 && pause(waits, lookEvery) {
		still := t.stillLeaving(waits, leaving)
		if len(still) == len(leaving) {
			continue
		}
		leaving = still
		for counted := time.Now().Add(countedAfter); ; {
			if resp, stopHelps, err = send(); err != nil {
				return nil, err
			}
			if !stopHelps || time.Now().After(counted) || !pause(caller, lookEvery) {
				break
			}
		}
	}
	return resp, nil
}

func (t *roomTransport) ownerOf(ctx context.Context, req *http.Request, body []byte) string {
	if parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/"); len(parts) == 4 {
		sb, err := t.runtime.GetSandbox(ctx, parts[2])
		if err != nil {
			return ""
		}
		return sb.Labels[ownerLabel]
	}
	var asked struct {
		Labels map[string]string `json:"labels"`
	}
	if json.Unmarshal(body, &asked) != nil {
		return ""
	}
	return asked.Labels[ownerLabel]
}

func (t *roomTransport) leaving(ctx context.Context, owner string) []string {
	if owner == "" {
		return nil
	}
	sandboxes, err := t.runtime.ListSandboxes(ctx)
	if err != nil {
		return nil
	}
	var leaving []string
	for _, sb := range sandboxes {
		if !sb.MayRun() || !strings.EqualFold(sb.Labels[ownerLabel], owner) {
			continue
		}
		if now, err := t.runtime.GetSandbox(ctx, sb.ID); err == nil && isLeaving(now) {
			leaving = append(leaving, sb.ID)
		}
	}
	return leaving
}

func (t *roomTransport) stillLeaving(ctx context.Context, ids []string) []string {
	var still []string
	for _, id := range ids {
		sb, err := t.runtime.GetSandbox(ctx, id)
		if errors.Is(err, daytona.ErrNotFound) || err == nil && !isLeaving(sb) {
			continue
		}
		still = append(still, id)
	}
	return still
}

func isLeaving(sb *daytona.Sandbox) bool {
	return strings.EqualFold(sb.State, "stopping") || strings.EqualFold(sb.State, "destroying")
}

func wouldAStopHelp(resp *http.Response) (bool, error) {
	if resp.StatusCode != http.StatusBadRequest {
		return false, nil
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return false, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return answerBeginsWith(body, stoppingHelps...), nil
}

func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
