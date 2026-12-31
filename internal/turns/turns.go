// Package turns lets whoever works on the same thing do so one after the other.
package turns

import (
	"context"
	"sync"
)

// Turns is one lock for every key that somebody holds or waits for. The zero
// value is ready for use.
type Turns struct {
	mu   sync.Mutex
	keys map[string]*turn
}

type turn struct {
	held chan struct{}
	refs int
}

// Lock waits until it is the caller's turn at key, or until ctx ends.
func (t *Turns) Lock(ctx context.Context, key string) (unlock func(), err error) {
	t.mu.Lock()
	if t.keys == nil {
		t.keys = map[string]*turn{}
	}
	e := t.keys[key]
	if e == nil {
		e = &turn{held: make(chan struct{}, 1)}
		t.keys[key] = e
	}
	e.refs++
	t.mu.Unlock()
	leave := func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if e.refs--; e.refs == 0 {
			delete(t.keys, key)
		}
	}
	select {
	case e.held <- struct{}{}:
		return func() { <-e.held; leave() }, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}
