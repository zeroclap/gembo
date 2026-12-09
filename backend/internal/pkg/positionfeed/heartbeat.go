package positionfeed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// HeartbeatTTL is how long a published heartbeat lives. account-data-collector
// writes one every few seconds, so a credential whose heartbeat has gone is one
// that nothing is reporting for.
const HeartbeatTTL = time.Minute

// Heartbeat is what account-data-collector publishes about one credential's
// position state: how recent it is, and what the stream behind it has done. It
// holds no account data, and its error text no URL.
type Heartbeat struct {
	UserID       string `json:"user_id"`
	CredentialID string `json:"credential_id"`
	ExchangeID   string `json:"exchange_id"`

	// WrittenAt is when the collector wrote it.
	WrittenAt time.Time `json:"written_at"`
	// StreamAt and FloorAt are State.StreamAt and State.FloorAt: the stream's age
	// and the REST read's. Zero is never.
	StreamAt time.Time `json:"stream_at"`
	FloorAt  time.Time `json:"floor_at"`
	// Stream is what the stream's sessions have done.
	Stream wsfeed.Snapshot `json:"stream"`
}

// NewHeartbeat is what to publish for a feed in state s at now.
func NewHeartbeat(userID, credentialID, exchangeID string, s State, now time.Time) Heartbeat {
	return Heartbeat{
		UserID:       userID,
		CredentialID: credentialID,
		ExchangeID:   exchangeID,
		WrittenAt:    now.UTC(),
		StreamAt:     s.StreamAt.UTC(),
		FloorAt:      s.FloorAt.UTC(),
		Stream:       s.Stream,
	}
}

// At is when the credential's positions were last known to be current: the later
// of the stream's last message and the last complete REST read. Zero is never.
func (h Heartbeat) At() time.Time { return State{StreamAt: h.StreamAt, FloorAt: h.FloorAt}.At() }

// Age is how old the positions are at now. It reports false when they have never
// been read.
func (h Heartbeat) Age(now time.Time) (time.Duration, bool) {
	at := h.At()
	if at.IsZero() {
		return 0, false
	}
	return max(now.Sub(at), 0), true
}

// Publish stores h, replacing the one before it.
func Publish(ctx context.Context, rc goredis.Cmdable, h Heartbeat) error {
	payload, err := json.Marshal(h)
	if err != nil {
		return fmt.Errorf("marshal position feed heartbeat: %w", err)
	}
	if err := rc.Set(ctx, rediskey.UserPositionFeed(h.UserID, h.CredentialID), payload, HeartbeatTTL).Err(); err != nil {
		return fmt.Errorf("store position feed heartbeat: %w", err)
	}
	return nil
}

// Load returns the credential's heartbeat. It reports false when there is none,
// which a reader must take as a feed that nothing is reporting for.
func Load(ctx context.Context, rc goredis.Cmdable, userID, credentialID string) (Heartbeat, bool, error) {
	raw, err := rc.Get(ctx, rediskey.UserPositionFeed(userID, credentialID)).Bytes()
	if errors.Is(err, goredis.Nil) {
		return Heartbeat{}, false, nil
	}
	if err != nil {
		return Heartbeat{}, false, fmt.Errorf("read position feed heartbeat: %w", err)
	}
	var h Heartbeat
	if err := json.Unmarshal(raw, &h); err != nil {
		return Heartbeat{}, false, fmt.Errorf("parse position feed heartbeat: %w", err)
	}
	return h, true, nil
}
