package whitebit

// The position stream (issue #337, Phase 2), read by a client of our own: CCXT
// 4.5.92 has no WatchPositions for WhiteBIT.
//
// A connection asks a REST call for a token, authorizes with it and subscribes to
// positionsMargin. The venue then sends every open position at once, also when
// there is none, and every one of them again each time something changes, at
// most once a second. A connection is a wsfeed session as the others are.
//
// The client pings every 30 s and the venue answers, so a connection that has
// said nothing for 75 s is dead and is replaced. A message that is not a full
// list of positions fails the session: it is never read as an account with none.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/gorilla/websocket"

	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/positionstream"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

const (
	authorizeMethod      = "authorize"
	positionsSubscribe   = "positionsMargin_subscribe"
	positionsUpdate      = "positionsMargin_update"
	positionsSilence     = 75 * time.Second
	authorizeID          = 1
	positionsSubscribeID = 2
)

// positionsFrame is what the stream sends: a push (method and params) or the
// answer to a request (id, and error or result).
type positionsFrame struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	ID     *int64          `json:"id"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// positionsOfPush reads the params of a positionsMargin_update: every open
// position, and how many there are.
func positionsOfPush(params json.RawMessage) ([]map[string]any, error) {
	var p struct {
		Total   *int              `json:"total"`
		Records *[]map[string]any `json:"records"`
	}
	dec := json.NewDecoder(bytes.NewReader(params))
	dec.UseNumber()
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%w: %w", errUnreadable, err)
	}
	if p.Total == nil || p.Records == nil || len(*p.Records) != *p.Total {
		return nil, fmt.Errorf("%w: a position message that is not a full list", errUnreadable)
	}
	return *p.Records, nil
}

// positionConn is one connection to the position stream.
type positionConn struct {
	logger *slog.Logger
	url    string
	// token is the REST call that gives the connection its token, which is a
	// secret and is never logged.
	token func(context.Context) (string, error)

	ping, silence time.Duration

	ctx    context.Context
	cancel context.CancelCauseFunc
	opened chan struct{}
	done   chan struct{} // closed when the connection is over; err is set by then
	err    error
	// latest holds the newest list that was not taken yet.
	latest chan []map[string]any
}

func newPositionConn(logger *slog.Logger, url string, token func(context.Context) (string, error), ping, silence time.Duration) *positionConn {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &positionConn{
		logger: logger, url: url, token: token, ping: ping, silence: silence,
		ctx: ctx, cancel: cancel,
		opened: make(chan struct{}), done: make(chan struct{}),
		latest: make(chan []map[string]any, 1),
	}
}

func (p *positionConn) start() {
	go func() {
		err := p.serve()
		if err == nil {
			err = errors.New("position connection ended")
		}
		p.cancel(err)
		p.err = err
		close(p.done)
	}()
}

func (p *positionConn) close() { p.cancel(errors.New("connection closed")) }

func (p *positionConn) serve() error {
	token, err := p.token(p.ctx)
	if err != nil {
		return fmt.Errorf("position stream token: %w", err)
	}
	dialer := websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: bookDialTimeout}
	conn, _, err := dialer.DialContext(p.ctx, p.url, nil)
	if err != nil {
		return fmt.Errorf("dial position stream: %w", err)
	}
	defer func() { _ = conn.Close() }()
	conn.SetReadLimit(bookReadLimit)
	close(p.opened)

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-p.ctx.Done():
			_ = conn.Close() // ends the read below
		case <-stop:
		}
	}()

	send := func(id int, method string, params []any) error {
		_ = conn.SetWriteDeadline(time.Now().Add(bookWriteTimeout))
		return conn.WriteJSON(map[string]any{"id": id, "method": method, "params": params})
	}
	read := func() (positionsFrame, error) {
		var f positionsFrame
		_ = conn.SetReadDeadline(time.Now().Add(p.silence))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			if cause := context.Cause(p.ctx); cause != nil {
				return f, cause
			}
			return f, fmt.Errorf("read position stream: %w", err)
		}
		if err := json.Unmarshal(msg, &f); err != nil {
			return f, fmt.Errorf("read position stream: %w: %w", errUnreadable, err)
		}
		if f.Error != nil {
			return f, fmt.Errorf("whitebit refused a position stream request: code %d: %s", f.Error.Code, f.Error.Message)
		}
		return f, nil
	}

	if err := send(authorizeID, authorizeMethod, []any{token, "public"}); err != nil {
		return fmt.Errorf("authorize the position stream: %w", err)
	}
	for {
		f, err := read()
		if err != nil {
			return err
		}
		if f.ID != nil && *f.ID == authorizeID {
			break
		}
	}
	if err := send(positionsSubscribeID, positionsSubscribe, []any{}); err != nil {
		return fmt.Errorf("subscribe to the position stream: %w", err)
	}

	// From here on the pings are the only writer.
	go func() {
		ticker := time.NewTicker(p.ping)
		defer ticker.Stop()
		for id := positionsSubscribeID + 1; ; id++ {
			select {
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				if err := send(id, "ping", []any{}); err != nil {
					p.cancel(fmt.Errorf("write to the position stream: %w", err))
					return
				}
			}
		}
	}()

	for {
		f, err := read()
		if err != nil {
			return err
		}
		if f.Method != positionsUpdate {
			continue
		}
		rows, err := positionsOfPush(f.Params)
		if err != nil {
			return err
		}
		// Each list is the whole of the account, so only the newest matters.
		select {
		case <-p.latest:
		default:
		}
		p.latest <- rows
	}
}

// next blocks until there is a list that was not taken. It is a wsfeed watch: it
// returns an error once the connection is over, which replaces the session.
func (p *positionConn) next() ([]map[string]any, error) {
	select {
	case rows := <-p.latest:
		return rows, nil
	case <-p.done:
		return nil, p.err
	}
}

// positionToken asks for a token of the WebSocket.
func (c *Client) positionToken(ctx context.Context) (string, error) {
	reply, err := c.private.object(ctx, pathWebsocketToken, nil)
	if err != nil {
		return "", err
	}
	token := base.InfoString(reply, "websocket_token")
	if token == "" {
		return "", fmt.Errorf("whitebit %s: %w: no token", pathWebsocketToken, errUnreadable)
	}
	return token, nil
}

// openPositionSession starts a connection to the position stream and returns it
// as a wsfeed session.
func (c *Client) openPositionSession(out chan<- []base.ExchangePosition) wsfeed.Session {
	conn := newPositionConn(c.logger, c.wsURL, c.positionToken, c.bookPing, c.positionSilence)
	conn.start()
	// A list that cannot be read ends the session from here.
	deliver := func(ctx context.Context, rows []map[string]any) {
		positions, err := c.positionsOf(rows, streamPosition)
		if err != nil {
			conn.cancel(fmt.Errorf("position stream: %w", err))
			return
		}
		select {
		case out <- positions:
		case <-ctx.Done():
		}
	}
	return wsfeed.Session{
		Streams: []wsfeed.Stream{wsfeed.Watching(positionstream.Name, conn.next, deliver)},
		Opened:  func(context.Context) <-chan struct{} { return conn.opened },
		Close:   conn.close,
	}
}

// Positions streams the account's open positions, each update all of them.
func (c *Client) Positions(ctx context.Context) (<-chan []base.ExchangePosition, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("whitebit: credentials required for position streaming")
	}
	out := make(chan []base.ExchangePosition, 256)
	go func() {
		defer close(out)
		// The symbols of the rows are read from the markets.
		if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
			return
		}
		timing := c.wsTiming
		if timing.Idle == 0 {
			timing.Idle = positionstream.Idle
		}
		wsfeed.Run(ctx, c.logger, timing, func() wsfeed.Session { return c.openPositionSession(out) },
			wsfeed.WithStats(&c.positionStats), wsfeed.WithRedactor(ccxtutil.RedactURLs))
	}()
	return out, nil
}

// PositionStream is what the position stream's sessions have done.
func (c *Client) PositionStream() wsfeed.Snapshot { return c.positionStats.Snapshot() }
