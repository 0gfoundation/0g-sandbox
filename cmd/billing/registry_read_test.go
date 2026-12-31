package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// registryCall is a read of the registry that the test answers by hand.
type registryCall struct {
	answer chan instanceWord
}

type handRegistry struct {
	calls chan *registryCall
}

func (h *handRegistry) GetAppInstance(ctx context.Context, _ string) (uint64, common.Address, error) {
	call := &registryCall{answer: make(chan instanceWord, 1)}
	h.calls <- call
	select {
	case w := <-call.answer:
		return w.registeredAt, w.owner, w.err
	case <-ctx.Done():
		return 0, common.Address{}, ctx.Err()
	}
}

func (h *handRegistry) next(t *testing.T, why string) *registryCall {
	t.Helper()
	select {
	case call := <-h.calls:
		return call
	case <-time.After(5 * time.Second):
		t.Fatalf("the registry was not read: %s", why)
		return nil
	}
}

func (h *handRegistry) none(t *testing.T, why string) {
	t.Helper()
	select {
	case <-h.calls:
		t.Fatalf("the registry was read once more: %s", why)
	case <-time.After(50 * time.Millisecond):
	}
}

func handRegistryFixture(t *testing.T) (*attestorIdentity, *handRegistry, *moveClock) {
	t.Helper()
	identity, _, _, clock := knownIdentityFixture(t, common.HexToAddress("0x1111111111111111111111111111111111111111"))
	clock.t = time.Unix(1800000000, 0)
	registry := &handRegistry{calls: make(chan *registryCall, 8)}
	identity.chain = registry
	return identity, registry, clock
}

func ask(identity *attestorIdentity) chan instanceWord {
	got := make(chan instanceWord, 1)
	go func() {
		var w instanceWord
		w.registeredAt, w.owner, w.err = identity.liveInstance(context.Background())
		got <- w
	}()
	return got
}

func hear(t *testing.T, got chan instanceWord, what string) instanceWord {
	t.Helper()
	select {
	case w := <-got:
		return w
	case <-time.After(5 * time.Second):
		t.Fatalf("no answer: %s", what)
		return instanceWord{}
	}
}

func TestAnAnswerOfTheRegistryIsAsOldAsItsQuestion(t *testing.T) {
	identity, registry, clock := handRegistryFixture(t)
	first := ask(identity)
	slow := registry.next(t, "the first question")
	clock.Move(3 * time.Second)
	second := ask(identity)
	registry.next(t, "the second question came three seconds after the first read began").answer <- instanceWord{registeredAt: 200}
	if w := hear(t, second, "the second question"); w.registeredAt != 200 {
		t.Fatalf("the second question heard %d", w.registeredAt)
	}
	slow.answer <- instanceWord{registeredAt: 100}
	if w := hear(t, first, "the first question"); w.registeredAt != 100 {
		t.Fatalf("the first question heard %d", w.registeredAt)
	}
}

func TestAReadThatHangsHoldsUpOnlyTheSecondItBeganIn(t *testing.T) {
	identity, registry, clock := handRegistryFixture(t)
	hung := ask(identity)
	lost := registry.next(t, "the first question")
	sameSecond := ask(identity)
	registry.none(t, "somebody asks in the same second")
	for i := range 3 {
		clock.Move(time.Second)
		later := ask(identity)
		registry.next(t, "a second later").answer <- instanceWord{registeredAt: uint64(200 + i)}
		if w := hear(t, later, "a second later"); w.err != nil || w.registeredAt != uint64(200+i) {
			t.Fatalf("%d s after a read that nobody answers: %d %v", i+1, w.registeredAt, w.err)
		}
	}
	lost.answer <- instanceWord{err: errors.New("nobody answered")}
	if w := hear(t, hung, "the first question"); w.err == nil {
		t.Fatal("the first question heard no error")
	}
	if w := hear(t, sameSecond, "the one of the same second"); w.err == nil {
		t.Fatal("the one of the same second heard no error")
	}
}

func TestARegistryThatRefusesIsAskedOnceASecond(t *testing.T) {
	identity, registry, clock := handRegistryFixture(t)
	first := ask(identity)
	registry.next(t, "the first question").answer <- instanceWord{err: errors.New("the chain refuses")}
	if w := hear(t, first, "the first question"); w.err == nil {
		t.Fatal("no error")
	}
	for range 20 {
		if w := hear(t, ask(identity), "in the same second"); w.err == nil {
			t.Fatal("no error in the same second")
		}
	}
	registry.none(t, "twenty questions in the second of a refusal")
	clock.Move(time.Second)
	later := ask(identity)
	registry.next(t, "a second later").answer <- instanceWord{registeredAt: 100}
	if w := hear(t, later, "a second later"); w.err != nil || w.registeredAt != 100 {
		t.Fatalf("a second later: %d %v", w.registeredAt, w.err)
	}
}

func TestASlowAnswerOfTheRegistryIsNotKeptForThoseWhoComeAfterIt(t *testing.T) {
	identity, registry, clock := handRegistryFixture(t)
	first := ask(identity)
	slow := registry.next(t, "the first question")
	clock.Move(3 * time.Second)
	slow.answer <- instanceWord{registeredAt: 100}
	hear(t, first, "the first question")
	later := ask(identity)
	registry.next(t, "the answer is three seconds old when it arrives").answer <- instanceWord{registeredAt: 200}
	if w := hear(t, later, "the later question"); w.registeredAt != 200 {
		t.Fatalf("the later question heard %d", w.registeredAt)
	}
}

func TestAReadOfTheRegistryThatHangsEndsByItself(t *testing.T) {
	was := instanceReadLimit
	instanceReadLimit = 50 * time.Millisecond
	t.Cleanup(func() { instanceReadLimit = was })
	identity, registry, clock := handRegistryFixture(t)
	hung := ask(identity)
	registry.next(t, "the first question")
	if w := hear(t, hung, "nobody answers the read"); !errors.Is(w.err, context.DeadlineExceeded) {
		t.Fatalf("a read that nobody answers: %v", w.err)
	}
	clock.Move(time.Second)
	again := ask(identity)
	registry.next(t, "a read that failed serves nobody who comes later").answer <- instanceWord{registeredAt: 100}
	if w := hear(t, again, "the next question"); w.err != nil || w.registeredAt != 100 {
		t.Fatalf("the next question: %d %v", w.registeredAt, w.err)
	}
}

func TestAClockThatIsSetBackKeepsNoOldAnswer(t *testing.T) {
	identity, registry, clock := handRegistryFixture(t)
	first := ask(identity)
	registry.next(t, "the first question").answer <- instanceWord{registeredAt: 100}
	hear(t, first, "the first question")
	clock.Move(-time.Hour)
	later := ask(identity)
	registry.next(t, "the clock was set back since the last read").answer <- instanceWord{registeredAt: 300}
	if w := hear(t, later, "after the clock was set back"); w.registeredAt != 300 {
		t.Fatalf("after the clock was set back: %d", w.registeredAt)
	}
}

func TestWhoeverGivesUpTakesTheAnswerFromNobody(t *testing.T) {
	identity, registry, _ := handRegistryFixture(t)
	ctx, giveUp := context.WithCancel(context.Background())
	gone := make(chan error, 1)
	go func() {
		_, _, err := identity.liveInstance(ctx)
		gone <- err
	}()
	read := registry.next(t, "the first question")
	waits := ask(identity)
	time.Sleep(20 * time.Millisecond)
	giveUp()
	select {
	case err := <-gone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("whoever gave up heard %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("whoever gave up still waits")
	}
	time.Sleep(20 * time.Millisecond)
	read.answer <- instanceWord{registeredAt: 100}
	if w := hear(t, waits, "whoever still waited"); w.err != nil || w.registeredAt != 100 {
		t.Fatalf("whoever still waited heard %d %v", w.registeredAt, w.err)
	}
	registry.none(t, "one read serves both")
}

func TestWhoeverAsksInTheSecondOfAnAnswerReadsNothingMore(t *testing.T) {
	identity, registry, _ := handRegistryFixture(t)
	first := ask(identity)
	registry.next(t, "the first question").answer <- instanceWord{registeredAt: 100}
	hear(t, first, "the first question")
	again := ask(identity)
	registry.none(t, "an answer of this second is there")
	if w := hear(t, again, "in the same second"); w.registeredAt != 100 {
		t.Fatalf("in the same second: %d", w.registeredAt)
	}
}
