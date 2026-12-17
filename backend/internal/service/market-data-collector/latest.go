package marketdatacollector

import (
	"context"
	"sync"
)

// latest holds, for one venue and one kind of update, the newest update of each
// symbol that has not been taken to be stored yet (issue #248, task 2 of #240).
//
// A reader puts every update the adapter sends into it and does nothing else, so
// the adapter's channel is always drained and a slow Redis cannot hold a stream
// up. A writer takes everything that is waiting at once. An update that is
// replaced by a newer one of its symbol before it was taken is never stored: the
// newest price no longer waits behind old ones.
//
// There is no timer. A writer that is idle is woken by the first update and takes
// a batch of one; while it writes, updates gather, and the next batch holds as
// many symbols as arrived, at most one of each. A batch is so bounded by the
// venue's symbols, whatever the venue sends.
type latest[T any] struct {
	symbolOf func(T) string

	mu       sync.Mutex
	index    map[string]int // symbol → place in items
	items    []T            // the waiting updates, in the order their symbols first arrived
	replaced int            // updates replaced since the last take
	closed   bool           // the adapter's channel is closed: no more will arrive

	wake chan struct{} // one token when something is waiting or the channel closed
}

func newLatest[T any](symbolOf func(T) string) *latest[T] {
	return &latest[T]{
		symbolOf: symbolOf,
		index:    make(map[string]int),
		wake:     make(chan struct{}, 1),
	}
}

// put keeps v as the newest update of its symbol and reports whether it replaced
// one that was still waiting. It never blocks on a writer.
func (l *latest[T]) put(v T) (replaced bool) {
	sym := l.symbolOf(v)
	l.mu.Lock()
	if i, ok := l.index[sym]; ok {
		l.items[i] = v
		l.replaced++
		replaced = true
	} else {
		l.index[sym] = len(l.items)
		l.items = append(l.items, v)
	}
	l.mu.Unlock()
	l.signal()
	return replaced
}

// close says that no more updates will arrive, so that a writer that has taken
// what is left can stop.
func (l *latest[T]) close() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.signal()
}

func (l *latest[T]) signal() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// batch is what take hands a writer.
type batch[T any] struct {
	items    []T // at most one of each symbol, the newest
	replaced int // updates dropped for a newer one since the last take
	done     bool
}

// take hands over everything waiting and starts an empty set, so that an update
// that arrives while the batch is being written is in the next one. spare is a
// slice the writer is finished with, which the new set reuses.
//
// done is set when the channel is closed and nothing is left: the batch of the
// last take still holds what was waiting when it closed.
func (l *latest[T]) take(spare []T) batch[T] {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := batch[T]{items: l.items, replaced: l.replaced}
	clear(spare)
	l.items = spare[:0]
	clear(l.index)
	l.replaced = 0
	b.done = l.closed && len(b.items) == 0
	if l.closed {
		// Wake the writer again: it must see the empty set to know it is finished.
		l.signal()
	}
	return b
}

// write is what a writer does with one batch.
type write[T any] func(ctx context.Context, b batch[T])

// runWriter takes the batches of l and gives each to w, one at a time, until l is
// closed and empty, or ctx is done. It adds no wait: it sleeps only when nothing
// is waiting, and the first update wakes it.
func runWriter[T any](ctx context.Context, l *latest[T], w write[T]) error {
	var spare []T
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-l.wake:
		}
		b := l.take(spare)
		if b.done {
			return nil
		}
		// A token can outlive the batch it announced, so a take may find nothing.
		if len(b.items) > 0 || b.replaced > 0 {
			w(ctx, b)
		}
		spare = b.items
	}
}
