package marketdatacollector

import (
	"context"
	"slices"
	"testing"
	"time"
)

type update struct {
	symbol string
	n      int
}

func newUpdates() *latest[update] {
	return newLatest(func(u update) string { return u.symbol })
}

func TestTheNewestUpdateOfASymbolReplacesTheOlderOnes(t *testing.T) {
	l := newUpdates()

	replaced := []bool{
		l.put(update{"A", 1}), l.put(update{"B", 1}), l.put(update{"A", 2}), l.put(update{"A", 3}),
	}

	if want := []bool{false, false, true, true}; !slices.Equal(replaced, want) {
		t.Errorf("put reported %v, want %v", replaced, want)
	}
	b := l.take(nil)
	// A keeps the place of its first update; its value is the newest.
	if want := []update{{"A", 3}, {"B", 1}}; !slices.Equal(b.items, want) || b.replaced != 2 || b.done {
		t.Fatalf("batch = %+v, want %v with 2 replaced", b, want)
	}
}

func TestAnUpdateAfterATakeIsInTheNextBatch(t *testing.T) {
	l := newUpdates()
	l.put(update{"A", 1})
	first := l.take(nil)

	// The first batch is being written. A newer update of A is not a replacement
	// of anything waiting: the first is already out, and untouched.
	if l.put(update{"A", 2}) {
		t.Error("an update that arrived after the take replaced the one already taken")
	}
	if want := []update{{"A", 1}}; !slices.Equal(first.items, want) {
		t.Errorf("the batch being written changed under the writer: %v", first.items)
	}
	second := l.take(first.items)

	if want := []update{{"A", 2}}; !slices.Equal(second.items, want) || second.replaced != 0 {
		t.Fatalf("second batch = %+v, want %v", second, want)
	}
}

func TestATakeOfNothingIsEmpty(t *testing.T) {
	l := newUpdates()
	if b := l.take(nil); len(b.items) != 0 || b.replaced != 0 || b.done {
		t.Fatalf("batch = %+v, want an empty one that is not the end", b)
	}
}

func TestAClosedSetGivesWhatIsLeftThenSaysItIsDone(t *testing.T) {
	l := newUpdates()
	l.put(update{"A", 1})
	l.close()

	last := l.take(nil)
	if want := []update{{"A", 1}}; !slices.Equal(last.items, want) || last.done {
		t.Fatalf("last batch = %+v, want %v and not done: what waited when the channel closed is still stored", last, want)
	}
	end := l.take(last.items)
	if len(end.items) != 0 || !end.done {
		t.Fatalf("end = %+v, want empty and done", end)
	}
}

func TestPutNeverWaitsForAWriter(t *testing.T) {
	l := newUpdates()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 100_000 {
			l.put(update{"A", i})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("put blocked with no writer taking")
	}
	if b := l.take(nil); len(b.items) != 1 || b.items[0].n != 99_999 || b.replaced != 99_999 {
		t.Fatalf("batch = %+v, want the last of 100,000 and 99,999 replaced", b)
	}
}

func TestTheWriterTakesAnUpdateAtOnceAndEndsWhenClosed(t *testing.T) {
	l := newUpdates()
	got := make(chan []update, 8)
	finished := make(chan error, 1)
	go func() {
		finished <- runWriter(context.Background(), l, func(_ context.Context, b batch[update]) {
			got <- slices.Clone(b.items)
		})
	}()

	// Nothing is waiting, so the first update is a batch of one, with no timer.
	l.put(update{"A", 1})
	select {
	case b := <-got:
		if want := []update{{"A", 1}}; !slices.Equal(b, want) {
			t.Fatalf("batch = %v, want %v", b, want)
		}
	case <-time.After(time.Second):
		t.Fatal("the writer did not take an update that arrived while it was idle")
	}

	l.put(update{"B", 1})
	l.close()
	select {
	case b := <-got:
		if want := []update{{"B", 1}}; !slices.Equal(b, want) {
			t.Fatalf("last batch = %v, want %v", b, want)
		}
	case <-time.After(time.Second):
		t.Fatal("the writer did not store what waited when the set closed")
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("the writer ended with %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the writer did not end after the set closed and was empty")
	}
}

func TestTheWriterStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() {
		finished <- runWriter(ctx, newUpdates(), func(context.Context, batch[update]) {})
	}()
	cancel()
	select {
	case err := <-finished:
		if err != context.Canceled {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the writer did not stop")
	}
}
