package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"github.com/0gfoundation/0g-sandbox/internal/turns"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

var (
	accountStopsAtOnce = 8
	accountStopWait    = 2 * time.Minute
	accountStopLook    = 2 * time.Second
)

// accountStops carries out the stops of account sandboxes, accountStopsAtOnce
// next to each other and apart from runStopHandler: one that does not come to
// rest holds up nobody else's. The marker decides. A start takes it away, and
// with it the stop, whether that still waits or is under way.
type accountStops struct {
	dtona      *daytona.Client
	rdb        *redis.Client
	log        *zap.Logger
	deregister func(context.Context, string)
	hooks      stopHooks
	turns      *turns.Turns
	places     chan struct{}

	mu       sync.Mutex
	underWay map[string]bool
}

func newAccountStops(dtona *daytona.Client, rdb *redis.Client, log *zap.Logger, deregister func(context.Context, string), hooks stopHooks, t *turns.Turns) *accountStops {
	return &accountStops{dtona: dtona, rdb: rdb, log: log, deregister: deregister, hooks: hooks, turns: t,
		places: make(chan struct{}, accountStopsAtOnce), underWay: map[string]bool{}}
}

func (a *accountStops) run(ctx context.Context, stopCh <-chan settler.StopSignal) {
	for {
		select {
		case sig := <-stopCh:
			a.take(ctx, sig)
		case <-ctx.Done():
			return
		}
	}
}

// take returns at once. recoverPendingStops brings a stop again that still
// waits or is under way: one of them is enough.
func (a *accountStops) take(ctx context.Context, sig settler.StopSignal) {
	key := sig.SandboxID + "|" + sig.Token
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.underWay[key] {
		return
	}
	a.underWay[key] = true
	go func() {
		a.carryOut(ctx, sig)
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.underWay, key)
	}()
}

func (a *accountStops) carryOut(ctx context.Context, sig settler.StopSignal) {
	endTurn := a.turnAndPlace(ctx, sig)
	if endTurn == nil {
		return
	}
	defer func() { <-a.places }()
	sent := a.send(ctx, sig)
	endTurn()
	if !sent {
		return
	}
	state, ended := a.awaitRest(ctx, sig)
	if !ended || !a.dropMarker(ctx, sig) {
		return
	}
	if state == "stopped" || state == "error" {
		stopDone(ctx, sig, a.rdb, a.log, a.deregister, a.hooks)
	} else if a.deregister != nil {
		a.deregister(ctx, sig.SandboxID)
	}
}

// turnAndPlace waits until this stop has its turn at the sandbox and one of the
// places. It gives back the end of the turn, nil when there is nothing left to
// carry out.
//
// The turn comes first: what one sandbox has to wait for must not take a place
// from the others. And it is given up again while every place is taken, so that
// the broker's requests for this sandbox do not wait for other sandboxes.
func (a *accountStops) turnAndPlace(ctx context.Context, sig settler.StopSignal) (endTurn func()) {
	for {
		done, err := a.turns.Lock(ctx, sig.SandboxID)
		if err != nil {
			return nil
		}
		if !a.inForce(ctx, sig) {
			done()
			a.log.Info("stop skipped: a start has ended it, or it was already carried out",
				zap.String("sandbox", sig.SandboxID), zap.String("reason", sig.Reason))
			return nil
		}
		select {
		case a.places <- struct{}{}:
			return done
		case <-time.After(accountStopLook):
		case <-ctx.Done():
		}
		done()
	}
}

// send asks the runtime for the stop and says whether there is an end to wait for.
func (a *accountStops) send(ctx context.Context, sig settler.StopSignal) bool {
	if _, rests, _ := a.look(ctx, sig.SandboxID); rests {
		return true
	}
	if err := a.dtona.StopSandbox(ctx, sig.SandboxID); err != nil {
		a.dropMarker(ctx, sig)
		a.log.Warn("stop given up: the runtime did not take it; the next report's answer brings it again",
			zap.String("sandbox", sig.SandboxID), zap.String("reason", sig.Reason), zap.Error(err))
		return false
	}
	return true
}

func (a *accountStops) awaitRest(ctx context.Context, sig settler.StopSignal) (state string, ended bool) {
	wait, cancel := context.WithTimeout(ctx, accountStopWait)
	defer cancel()
	for {
		state, rests, err := a.look(wait, sig.SandboxID)
		if rests {
			return state, true
		}
		select {
		case <-ctx.Done():
			return "", false
		case <-wait.Done():
			a.dropMarker(ctx, sig)
			a.log.Warn("stop given up: the sandbox did not come to rest; the next report's answer brings it again",
				zap.String("sandbox", sig.SandboxID), zap.String("reason", sig.Reason), zap.String("state", state), zap.Error(err))
			return "", false
		case <-time.After(accountStopLook):
		}
		if !a.inForce(ctx, sig) {
			return "", false
		}
	}
}

func (a *accountStops) look(ctx context.Context, sandboxID string) (state string, rests bool, err error) {
	sb, err := a.dtona.GetSandbox(ctx, sandboxID)
	if errors.Is(err, daytona.ErrNotFound) {
		return "gone", true, nil
	}
	if err != nil {
		return "", false, err
	}
	state = strings.ToLower(sb.State)
	return state, state == "stopped" || state == "error" || state == "archived", nil
}

// inForce says whether the marker is still this signal's. While it cannot be
// read the stop is not carried out: recoverPendingStops brings it again.
func (a *accountStops) inForce(ctx context.Context, sig settler.StopSignal) bool {
	value, err := a.rdb.Get(ctx, "stop:sandbox:"+sig.SandboxID).Result()
	return err == nil && slices.Contains(ownedMarkerValues(sig), any(value))
}

func (a *accountStops) dropMarker(ctx context.Context, sig settler.StopSignal) bool {
	return dropOwnMarker(ctx, a.rdb, sig, a.log)
}

// dropOwnMarker leaves the marker of another stop alone and says whether there
// was one of this signal.
func dropOwnMarker(ctx context.Context, rdb *redis.Client, sig settler.StopSignal, log *zap.Logger) bool {
	n, err := stopMarkerDelIfOwned.Run(ctx, rdb, []string{"stop:sandbox:" + sig.SandboxID}, ownedMarkerValues(sig)...).Int()
	if err != nil && ctx.Err() == nil {
		log.Error("stop marker could not be removed; the stop is tried again", zap.String("sandbox", sig.SandboxID), zap.Error(err))
	}
	return n == 1
}
