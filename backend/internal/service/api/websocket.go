package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		return true // Allow all origins in development; tighten for production.
	},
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

// confirmWait is how long a subscription to a pair's channels has to be confirmed
// by Redis.
const confirmWait = 5 * time.Second

// handleArbitrageWS upgrades to WebSocket and streams real-time arbitrage
// updates for a subscribed symbol pair. On subscribe it subscribes to the pair's
// Redis channels, one for each strategy, and then sends the stored opportunities
// as a snapshot, so that nothing written in between is missed. After that it
// forwards what is published on those channels and nothing else: an opportunity
// written or removed (issue #250), of this pair only. A client that subscribes
// again, to another pair, moves to that pair's channels.
//
// Messages to the client are "arbitrage", an opportunity as stored, and
// "arbitrage_removed", a domain.ArbitrageRemoval: the pair stopped qualifying and
// the opportunity is gone.
func (h *Handler) handleArbitrageWS(w http.ResponseWriter, r *http.Request) {
	if h.redis == nil {
		writeErr(w, http.StatusServiceUnavailable, "unavailable", "websocket requires redis")
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Error("websocket upgrade", "error", err)
		return
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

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
			var envelope wsMessage
			if err := json.Unmarshal(msg, &envelope); err != nil || envelope.Type != "subscribe" {
				continue
			}
			var payload wsSubscribePayload
			if err := json.Unmarshal(envelope.Data, &payload); err != nil {
				continue
			}
			if payload.Symbol == "" || payload.ExchangeA == "" || payload.ExchangeB == "" {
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
	for {
		var updates <-chan *goredis.Message
		if feed != nil {
			updates = feed.updates
		}
		select {
		case <-ctx.Done():
			return

		case sub := <-subs:
			feed.close()
			feed, err = h.follow(ctx, conn, sub)
			if err != nil {
				if ctx.Err() == nil { // not a client that left meanwhile
					slog.Warn("websocket subscribe", "symbol", sub.Symbol, "error", err)
				}
				return
			}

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
func (h *Handler) follow(ctx context.Context, conn *websocket.Conn, sub wsSubscribePayload) (*pairFeed, error) {
	channels := make([]string, len(arbitrageTypes))
	for i, arbType := range arbitrageTypes {
		channels[i] = rediskey.ArbitragePairPubSub(string(arbType), sub.Symbol, sub.ExchangeA, sub.ExchangeB)
	}
	pubsub := h.redis.Subscribe(ctx, channels...)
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
	writeWSMessage(conn, "arbitrage", a)
}

// sendArbitrageSnapshot reads current data from the store and pushes full
// snapshots to the WebSocket client for all strategy types. It notes in sent the
// time of each one it sends.
func (h *Handler) sendArbitrageSnapshot(ctx context.Context, conn *websocket.Conn, sub wsSubscribePayload, sent map[domain.ArbitrageType]time.Time) {
	for _, arbType := range arbitrageTypes {
		arb, _ := h.store.GetArbitrage(ctx, arbType, sub.Symbol, sub.ExchangeA, sub.ExchangeB)
		if arb != nil {
			sent[arbType] = arb.UpdatedAt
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
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
		slog.Debug("websocket write", "error", err)
	}
}
