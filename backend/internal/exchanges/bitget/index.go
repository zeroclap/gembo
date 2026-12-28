package bitget

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"sync"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

const (
	// indexEvery is the least time between two index-components calls: ten a
	// second, half of what Bitget takes (x-mbx-used-remain-limit: 19 after one).
	indexEvery = 100 * time.Millisecond
	// indexReaders is how many calls may wait for their replies at once. A
	// reply takes a few hundred milliseconds, so one at a time would read the
	// venue's contracts (927 on 2026-12-28) in over four minutes instead of a
	// minute and a half, and until a contract is read it is paired with none.
	indexReaders = 4
	// indexTTL is how long a contract's index sources are kept before they are
	// read again: a pre-market contract gets outside sources when it is
	// converted, which Bitget announces days ahead.
	indexTTL = time.Hour
)

// indexReader keeps the sources of each contract's index, which is what tells a
// pre-market contract (ccxtutil.TradingStatusOf). Bitget states one contract a
// call, so Markets queues what it lacks and Run reads the queue.
type indexReader struct {
	mu     sync.Mutex
	known  map[string]indexSources // by Bitget's contract name
	queue  []string                // contracts waiting to be read, in order
	queued map[string]bool         // queued or being read
	asked  map[string]bool         // read at least once, whether or not it worked
	wake   chan struct{}           // holds one value when the queue grew
}

// indexRead reads one contract's sources. reader, below indexReaders, says which
// of the concurrent callers asks.
type indexRead func(reader int, id string) ([]string, error)

// indexSources are the exchanges of a contract's index components.
type indexSources struct {
	exchanges []string
	readAt    time.Time
}

func newIndexReader() *indexReader {
	return &indexReader{
		known:  map[string]indexSources{},
		queued: map[string]bool{},
		asked:  map[string]bool{},
		wake:   make(chan struct{}, 1),
	}
}

// annotate adds to each contract's raw reply what is known of its index, and
// queues those that are not known or were read more than indexTTL ago. An old
// reading is used until the new one is in.
func (r *indexReader) annotate(markets []ccxt.MarketInterface, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	grew := false
	for i, m := range markets {
		id := ccxtutil.DerefString(m.Id)
		sources, known := r.known[id]
		if (!known || now.Sub(sources.readAt) >= indexTTL) && !r.queued[id] {
			r.queued[id] = true
			r.queue = append(r.queue, id)
			grew = true
		}
		if info, ok := m.Info.(map[string]any); ok && known {
			info = maps.Clone(info)
			info[ccxtutil.IndexExchangesField] = sources.exchanges
			markets[i].Info = info
		}
	}
	if grew {
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
}

func (r *indexReader) next() (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.queue) == 0 {
		return "", false
	}
	id := r.queue[0]
	r.queue = r.queue[1:]
	return id, true
}

// done records the reading of a contract. One that failed keeps what was read
// before, if anything, and is queued again by the next annotate.
func (r *indexReader) done(id string, exchanges []string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.queued, id)
	r.asked[id] = true
	if err == nil {
		r.known[id] = indexSources{exchanges: exchanges, readAt: time.Now()}
	}
}

// pending reports whether a queued contract has never been asked for. One whose
// read failed does not count: it waits for the next regular markets read.
func (r *indexReader) pending() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id := range r.queued {
		if !r.asked[id] {
			return true
		}
	}
	return false
}

// readQueued reads every queued contract, in order and indexEvery apart, until
// the queue is empty or ctx is done. It returns how many failed, with the last
// error.
func (r *indexReader) readQueued(ctx context.Context, pace *pacer.Pacer, read indexRead) (failed int, lastErr error) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	for reader := range indexReaders {
		wg.Go(func() {
			for {
				// The turn is waited for first, so that the contract taken
				// is the next in the queue when it is asked for.
				if err := pace.Wait(ctx); err != nil {
					return
				}
				id, ok := r.next()
				if !ok {
					return
				}
				exchanges, err := read(reader, id)
				r.done(id, exchanges, err)
				if err != nil {
					mu.Lock()
					failed, lastErr = failed+1, err
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	return failed, lastErr
}

// run reads the queue as it fills, until ctx is done.
func (r *indexReader) run(ctx context.Context, logger *slog.Logger, read indexRead) {
	pace := pacer.New(1, indexEvery)
	for {
		if failed, err := r.readQueued(ctx, pace, read); failed > 0 {
			logger.Warn("index sources not read, contracts left as they were", "contracts", failed, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		}
	}
}

// readIndex reads the exchanges of one contract's index components.
func (c *Client) readIndex(reader int, id string) ([]string, error) {
	reply := <-c.indexAPI[reader].PublicUtaGetV3MarketIndexComponents(map[string]any{"symbol": id})
	if reply.Err != nil {
		return nil, reply.Err
	}
	data, _ := reply.Value["data"].(map[string]any)
	rows, _ := data["componentList"].([]any)
	exchanges := make([]string, 0, len(rows))
	for _, row := range rows {
		component, _ := row.(map[string]any)
		name, ok := component["exchange"].(string)
		if !ok || name == "" {
			return nil, errors.New(id + ": a component names no exchange")
		}
		exchanges = append(exchanges, name)
	}
	if len(exchanges) == 0 {
		return nil, errors.New(id + ": no index components")
	}
	return exchanges, nil
}
