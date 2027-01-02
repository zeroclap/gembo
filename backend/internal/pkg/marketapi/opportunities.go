package marketapi

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage/recommend"
	"github.com/zeroclap/gembo/internal/pkg/envelope"
	"github.com/zeroclap/gembo/internal/pkg/fundingtiming"
)

// OpportunityReader reads the one stored opportunity of two venues.
type OpportunityReader interface {
	GetArbitrage(ctx context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) (*domain.Arbitrage, error)
}

// ArbitrageFor returns the opportunity to go long (for a spread, to buy) on one
// exchange and short (sell) on another, or nil when there is none. The store
// keeps one opportunity for two exchanges, in the direction that pays, so one for
// the opposite trade is not it (issue #139).
func ArbitrageFor(ctx context.Context, st OpportunityReader, arbType domain.ArbitrageType, symbol, long, short string) (*domain.Arbitrage, error) {
	arb, err := st.GetArbitrage(ctx, arbType, symbol, long, short)
	if err != nil || arb == nil {
		return nil, err
	}
	if l, s := arb.Direction(); l != long || s != short {
		return nil, nil
	}
	return arb, nil
}

// MaxOpportunityPage is the most rows a request for a page may ask for. A row is
// about 2 KB, so that a page stays far below the 8 MiB that gembo reads of any
// reply, with room for rows that grow (issue #231).
const MaxOpportunityPage = 1000

// opportunityRead is what a list route found: the rows of one strategy, and
// whether they are one page of a read by pages.
type opportunityRead struct {
	rows []domain.Arbitrage
	// paged is that the request asked for a page (?limit=). Such a read is in the
	// order of the store's pairs, which does not move; a client that reads page
	// after page ranks the rows itself. An unpaged read is ranked here.
	paged bool
	// next is where the page after this one starts, empty after the last.
	next string
}

// write answers with the rows, and for a page with where the next one starts.
func (o opportunityRead) write(w http.ResponseWriter) {
	if o.paged {
		envelope.Page(w, o.rows, o.next)
		return
	}
	envelope.OK(w, o.rows)
}

// listOpportunities reads the stored opportunities of one strategy. A request
// that names a symbol (?symbol=BTC/USDT:USDT, spelled as the replies spell it)
// gets that symbol's opportunities only: one pair is a few rows of its symbol,
// and a client that looks one up must not have to read the opportunity of every
// pair of every venue (issue #203), and neither does the store (issue #232).
//
// A request with ?limit= gets one page of at most that many rows, and the cursor
// of the next in the reply's next; ?after= is the cursor of the page before
// (issue #231). A client passes a cursor back as it got it and reads nothing
// into it. The list grows with the square of the venues and with the
// markets, so that a client that wants every row reads it by pages. A page is not
// ranked: it comes in the order of the pairs, which does not change when a row is
// recomputed, so that a row stored through the whole read is on one page and only
// one. ok is false when the reply has been written.
func (h *Handlers) listOpportunities(w http.ResponseWriter, r *http.Request, arbType domain.ArbitrageType) (read opportunityRead, ok bool) {
	q := r.URL.Query()
	query := domain.ArbitrageQuery{Type: arbType, Symbol: q.Get("symbol"), After: q.Get("after")}
	if q.Has("symbol") && query.Symbol == "" {
		badRequest(w, "symbol must not be empty: leave it out to list every symbol")
		return read, false
	}
	if q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 || n > MaxOpportunityPage {
			badRequest(w, fmt.Sprintf("limit must be a whole number from 1 to %d", MaxOpportunityPage))
			return read, false
		}
		query.Limit, read.paged = n, true
	}
	if q.Has("after") && (!read.paged || query.After == "") {
		badRequest(w, "after is the next of the page before, and needs a limit: leave it out to start at the first page")
		return read, false
	}

	page, err := h.store.ListArbitrage(r.Context(), query)
	if err != nil {
		fail(w, err)
		return read, false
	}
	read.rows, read.next = page.Rows, page.Next
	if h.listedOnly {
		read.rows = slices.DeleteFunc(read.rows, func(a domain.Arbitrage) bool { return !h.serves(a.ExchangeA, a.ExchangeB) })
	}
	if read.rows == nil {
		read.rows = []domain.Arbitrage{}
	}
	return read, true
}

// ListFundingArbitrage returns the pre-computed funding rate arbitrage
// opportunities, sorted by APR descending: all of them, those of the symbol the
// request names, or a page of them (see listOpportunities).
func (h *Handlers) ListFundingArbitrage(w http.ResponseWriter, r *http.Request) {
	read, ok := h.listOpportunities(w, r, domain.ArbitrageTypeFunding)
	if !ok {
		return
	}

	// Sort by APR descending (highest opportunity first). A page is not ranked,
	// and a tie keeps the order of the pairs, as the client that ranks pages does.
	if !read.paged {
		sort.SliceStable(read.rows, func(i, j int) bool {
			a, b := read.rows[i].Funding, read.rows[j].Funding
			return a != nil && b != nil && a.APR.GreaterThan(b.APR)
		})
	}

	// Flag recommended opportunities.
	recommend.Default().Annotate(read.rows)
	now := time.Now().UTC()
	for i := range read.rows {
		timeEntry(&read.rows[i], now)
	}

	read.write(w)
}

// ListSpreadArbitrage returns the pre-computed spread arbitrage opportunities,
// sorted by net spread percentage descending: all of them, those of the symbol
// the request names, or a page of them (see listOpportunities).
func (h *Handlers) ListSpreadArbitrage(w http.ResponseWriter, r *http.Request) {
	read, ok := h.listOpportunities(w, r, domain.ArbitrageTypeSpread)
	if !ok {
		return
	}

	// A page is not ranked, and a tie keeps the order of the pairs.
	if !read.paged {
		sort.SliceStable(read.rows, func(i, j int) bool {
			a, b := read.rows[i].Spread, read.rows[j].Spread
			return a != nil && b != nil && a.NetSpreadPct.GreaterThan(b.NetSpreadPct)
		})
	}

	read.write(w)
}

// timeEntry says on a funding opportunity when to enter it (issue #366). It is
// worked out as the row is served, because it changes with the time alone: a row
// is stored when its terms change, and its payments fall due in between.
func timeEntry(a *domain.Arbitrage, now time.Time) {
	if a.Funding == nil {
		return
	}
	timing := fundingtiming.Entry(fundingtiming.LegOf(a.Funding.Long), fundingtiming.LegOf(a.Funding.Short), now)
	a.Funding.Timing = &timing
}
