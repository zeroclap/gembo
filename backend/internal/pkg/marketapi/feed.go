package marketapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/envelope"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// Feed is what the live feed of a pair needs.
type Feed struct {
	// Updates is where the opportunities are published; nil serves no feed.
	Updates *goredis.Client
	// CheckOrigin says which pages may open the feed: a WebSocket is not held to
	// the same-origin policy, so the server is. Nil takes the upgrader's own
	// check, which refuses every other origin.
	CheckOrigin func(*http.Request) bool
	// Watch, when set, runs beside an open socket so that the program can close
	// it for a reason of its own, as the private API does when the session ends.
	// It may only write control messages, which may run beside the feed's own
	// writes, and then call end. It returns when ctx ends.
	Watch func(ctx context.Context, conn *websocket.Conn, end context.CancelFunc)
	// MinResubscribe is the least time between two subscriptions of one socket,
	// each of which costs Redis a subscription and two reads. A client that asks
	// sooner is moved to the newest pair it asked for when the time has passed;
	// updates of the pair it has go on meanwhile. Zero is no wait.
	MinResubscribe time.Duration
}

// wsMessage is the envelope for all WebSocket messages (both directions).
type wsMessage struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data,omitempty"`
}

// wsSubscribePayload is sent by the client to subscribe to a symbol pair.
type wsSubscribePayload struct {
	Symbol    string `json:"symbol"`
	ExchangeA string `json:"exchange_a"`
	ExchangeB string `json:"exchange_b"`
}

// arbitrageTypes are the strategies a pair has an opportunity of.
var arbitrageTypes = []domain.ArbitrageType{domain.ArbitrageTypeFunding, domain.ArbitrageTypeSpread}

// maxFeedMessage is the longest message a client may send: a subscription is a
// symbol and two venues.
const maxFeedMessage = 4 << 10

// confirmWait is how long a subscription to a pair's channels has to be confirmed
// by Redis.
const confirmWait = 5 * time.Second

// ArbitrageFeed upgrades to WebSocket and streams real-time arbitrage updates
// for a subscribed symbol pair. On subscribe it subscribes to the pair's Redis
// channels, one for each strategy, and then sends the stored opportunities as a
// snapshot, so that nothing written in between is missed. After that it forwards
// what is published on those channels and nothing else: an opportunity written or
// removed (issue #250), of this pair only. A client that subscribes again, to
// another pair, moves to that pair's channels.
//
// A client subscribes with {"type":"subscribe","data":{"symbol":"BTC/USDT:USDT",
// "exchange_a":"bybit","exchange_b":"okx"}}. Messages to it are "arbitrage", an
// opportunity as stored, and "arbitrage_removed", a domain.ArbitrageRemoval: the
// pair stopped qualifying and the opportunity is gone.
func (h *Handlers) ArbitrageFeed(w http.ResponseWriter, r *http.Request) {
	if h.feed.Updates == nil {
		envelope.Fail(w, http.StatusServiceUnavailable, "unavailable", "websocket requires redis")
		return
	}

	upgrader := websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		CheckOrigin:     h.feed.CheckOrigin,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Error("websocket upgrade", "error", err)
		return
	}
	defer func() { _ = conn.Close() }()
	conn.SetReadLimit(maxFeedMessage)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	if h.feed.Watch != nil {
		go h.feed.Watch(ctx, conn, cancel)
	}

	// The read loop hands each subscription to the loop below, which writes to the
	// connection alone. One that has not been taken is replaced by a newer one.
	subs := make(chan wsSubscribePayload, 1)
	go func() {
		defer cancel()
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var message wsMessage
			if err := json.Unmarshal(msg, &message); err != nil || message.Type != "subscribe" {
				continue
			}
			var payload wsSubscribePayload
			if err := json.Unmarshal(message.Data, &payload); err != nil {
				continue
			}
			if payload.Symbol == "" || payload.ExchangeA == "" || payload.ExchangeB == "" ||
				!h.serves(payload.ExchangeA, payload.ExchangeB) {
				continue
			}
			select {
			case <-subs:
			default:
			}
			subs <- payload // this goroutine is the only sender, and the buffer is empty
		}
	}()

	var feed *pairFeed
	defer func() { feed.close() }()
	var (
		pending  wsSubscribePayload // the newest pair asked for and not yet followed
		due      <-chan time.Time   // when to follow it; nil when there is none
		earliest time.Time          // before which no other subscription is made
	)
	for {
		var updates <-chan *goredis.Message
		if feed != nil {
			updates = feed.updates
		}
		select {
		case <-ctx.Done():
			return

		case pending = <-subs:
			if due == nil {
				due = time.After(time.Until(earliest))
			}

		case <-due:
			due = nil
			feed.close()
			feed, err = h.follow(ctx, conn, pending)
			if err != nil {
				if ctx.Err() == nil { // not a client that left meanwhile
					slog.Warn("websocket subscribe", "symbol", pending.Symbol, "error", err)
				}
				return
			}
			earliest = time.Now().Add(h.feed.MinResubscribe)

		case msg, ok := <-updates:
			if !ok {
				return
			}
			feed.forward(conn, msg.Payload)
		}
	}
}

// pairFeed is one client's subscription to one pair's channels.
type pairFeed struct {
	pubsub  *goredis.PubSub
	updates <-chan *goredis.Message
	// sent is the time of the newest write or removal sent for each strategy, so
	// that a message that was published before the snapshot was read, and is
	// delivered after it, does not take the client back to an older state.
	sent map[domain.ArbitrageType]time.Time
}

// close ends the subscription. A nil feed has none.
func (f *pairFeed) close() {
	if f != nil {
		_ = f.pubsub.Close()
	}
}

// follow subscribes to the channels of a pair, waits until Redis has confirmed
// them, and only then reads the snapshot and sends it, so that an update that is
// published while the snapshot is read is held and forwarded after it. The
// updates that were already held when the confirmation came are forwarded before
// follow returns.
func (h *Handlers) follow(ctx context.Context, conn *websocket.Conn, sub wsSubscribePayload) (*pairFeed, error) {
	channels := make([]string, len(arbitrageTypes))
	for i, arbType := range arbitrageTypes {
		channels[i] = rediskey.ArbitragePairPubSub(string(arbType), sub.Symbol, sub.ExchangeA, sub.ExchangeB)
	}
	pubsub := h.feed.Updates.Subscribe(ctx, channels...)
	feed := &pairFeed{pubsub: pubsub, sent: make(map[domain.ArbitrageType]time.Time, len(arbitrageTypes))}

	var early []*goredis.Message
	for confirmed := 0; confirmed < len(channels); {
		v, err := pubsub.ReceiveTimeout(ctx, confirmWait)
		if err != nil {
			feed.close()
			return nil, err
		}
		switch v := v.(type) {
		case *goredis.Subscription:
			confirmed++
		case *goredis.Message:
			early = append(early, v)
		}
	}

	h.sendArbitrageSnapshot(ctx, conn, sub, feed.sent)
	for _, m := range early {
		feed.forward(conn, m.Payload)
	}
	feed.updates = pubsub.Channel()
	return feed, nil
}

// forward sends the client what a message on a pair's channel says: the
// opportunity as it was written, or that it was removed. It sends nothing that is
// older than what the client already has.
func (f *pairFeed) forward(conn *websocket.Conn, payload string) {
	var gone domain.ArbitrageRemoval
	if err := json.Unmarshal([]byte(payload), &gone); err == nil && gone.Removed {
		if gone.RemovedAt.Before(f.sent[gone.Type]) {
			return
		}
		f.sent[gone.Type] = gone.RemovedAt
		writeWSMessage(conn, "arbitrage_removed", gone)
		return
	}
	var a domain.Arbitrage
	if err := json.Unmarshal([]byte(payload), &a); err != nil {
		return
	}
	if a.UpdatedAt.Before(f.sent[a.Type]) {
		return
	}
	f.sent[a.Type] = a.UpdatedAt
	timeEntry(&a, time.Now().UTC())
	writeWSMessage(conn, "arbitrage", a)
}

// sendArbitrageSnapshot reads current data from the store and pushes full
// snapshots to the WebSocket client for all strategy types. It notes in sent the
// time of each one it sends.
func (h *Handlers) sendArbitrageSnapshot(ctx context.Context, conn *websocket.Conn, sub wsSubscribePayload, sent map[domain.ArbitrageType]time.Time) {
	for _, arbType := range arbitrageTypes {
		arb, _ := h.store.GetArbitrage(ctx, arbType, sub.Symbol, sub.ExchangeA, sub.ExchangeB)
		if arb != nil {
			sent[arbType] = arb.UpdatedAt
			timeEntry(arb, time.Now().UTC())
			writeWSMessage(conn, "arbitrage", arb)
		}
	}
}

// writeWSMessage marshals and sends a typed WebSocket message.
func writeWSMessage(conn *websocket.Conn, msgType string, data interface{}) {
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	msg := wsMessage{Type: msgType, Data: raw}
	b, err := json.Marshal(msg)
	if err != nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second)) // a failed write says so
	if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
		slog.Debug("websocket write", "error", err)
	}
}
