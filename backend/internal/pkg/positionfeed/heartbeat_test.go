package positionfeed

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// store is the two Redis commands a heartbeat uses, over a map.
type store struct {
	goredis.Cmdable
	values map[string][]byte
	ttls   map[string]time.Duration
	getErr error
}

func newStore() *store {
	return &store{values: map[string][]byte{}, ttls: map[string]time.Duration{}}
}

func (s *store) Set(_ context.Context, key string, value any, ttl time.Duration) *goredis.StatusCmd {
	s.values[key] = value.([]byte)
	s.ttls[key] = ttl
	return goredis.NewStatusResult("OK", nil)
}

func (s *store) Get(_ context.Context, key string) *goredis.StringCmd {
	if s.getErr != nil {
		return goredis.NewStringResult("", s.getErr)
	}
	v, ok := s.values[key]
	if !ok {
		return goredis.NewStringResult("", goredis.Nil)
	}
	return goredis.NewStringResult(string(v), nil)
}

func TestHeartbeatRoundTripsThroughTheCredentialsKey(t *testing.T) {
	rc := newStore()
	state := State{
		StreamAt: t0,
		FloorAt:  t0.Add(10 * time.Second),
		Stream:   wsfeed.Snapshot{Sessions: 2, Ended: 1, EndCause: "no data for 30m", Opened: t0},
	}
	h := NewHeartbeat("u1", "c1", "bybit", state, t0.Add(12*time.Second))

	if err := Publish(context.Background(), rc, h); err != nil {
		t.Fatal(err)
	}
	key := rediskey.UserPositionFeed("u1", "c1")
	if rc.ttls[key] != HeartbeatTTL {
		t.Errorf("ttl %s, want %s", rc.ttls[key], HeartbeatTTL)
	}

	got, ok, err := Load(context.Background(), rc, "u1", "c1")
	if err != nil || !ok {
		t.Fatalf("Load = %v, %v", ok, err)
	}
	if got.CredentialID != "c1" || got.ExchangeID != "bybit" || got.Stream.Sessions != 2 ||
		got.Stream.EndCause != "no data for 30m" || !got.WrittenAt.Equal(t0.Add(12*time.Second)) {
		t.Errorf("loaded %+v", got)
	}
	if !got.At().Equal(t0.Add(10 * time.Second)) {
		t.Errorf("At %s, want the later of the two", got.At())
	}
}

// What is published says how old things are and how the stream is doing, and
// nothing about the account.
func TestHeartbeatHoldsNoAccountData(t *testing.T) {
	h := NewHeartbeat("u1", "c1", "okx", State{}, t0)
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"symbol", "contracts", "balance", "positions", "api_key", "secret"} {
		if _, ok := fields[field]; ok {
			t.Errorf("heartbeat has a %q field", field)
		}
	}
	if strings.Contains(string(raw), "http") {
		t.Errorf("heartbeat holds a URL: %s", raw)
	}
}

func TestNoHeartbeatIsReportedAsNone(t *testing.T) {
	_, ok, err := Load(context.Background(), newStore(), "u1", "c1")
	if err != nil || ok {
		t.Errorf("Load = %v, %v, want no heartbeat and no error", ok, err)
	}
}

func TestLoadReportsARedisFailureAndAGarbledValue(t *testing.T) {
	rc := newStore()
	rc.getErr = errors.New("connection refused")
	if _, ok, err := Load(context.Background(), rc, "u1", "c1"); err == nil || ok {
		t.Errorf("redis error: ok=%v err=%v", ok, err)
	}

	rc = newStore()
	rc.values[rediskey.UserPositionFeed("u1", "c1")] = []byte("{not json")
	if _, ok, err := Load(context.Background(), rc, "u1", "c1"); err == nil || ok {
		t.Errorf("garbled value: ok=%v err=%v", ok, err)
	}
}

func TestAge(t *testing.T) {
	h := Heartbeat{StreamAt: t0, FloorAt: t0.Add(20 * time.Second)}
	if age, ok := h.Age(t0.Add(50 * time.Second)); !ok || age != 30*time.Second {
		t.Errorf("age %s, %v; want 30s", age, ok)
	}
	// A clock a little behind the collector's is no negative age.
	if age, ok := h.Age(t0); !ok || age != 0 {
		t.Errorf("age %s, %v; want 0", age, ok)
	}
	if _, ok := (Heartbeat{}).Age(t0); ok {
		t.Error("a heartbeat with no read has an age")
	}
	// Zero times survive the JSON round trip as never.
	raw, _ := json.Marshal(NewHeartbeat("u", "c", "x", State{}, t0))
	var back Heartbeat
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if _, ok := back.Age(t0); ok {
		t.Error("never became an age")
	}
}
