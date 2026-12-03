package privatetest

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// wait bounds every step of a stream test.
const wait = 10 * time.Second

// Stream is a venue's private WebSocket on a local server. It answers what the
// adapter sends and pushes the frames the test hands it.
type Stream struct {
	t       testing.TB
	url     string
	replies map[string]string

	connected chan string
	received  chan string

	mu   sync.Mutex
	conn *websocket.Conn
}

// NewStream starts a server that answers a message containing a key of replies
// with that key's value, such as an authentication request with its
// acknowledgement.
func NewStream(t testing.TB, replies map[string]string) *Stream {
	s := &Stream{
		t:         t,
		replies:   replies,
		connected: make(chan string, 16),
		received:  make(chan string, 64),
	}
	server := httptest.NewServer(s)
	s.url = "ws" + strings.TrimPrefix(server.URL, "http")
	t.Cleanup(func() {
		s.mu.Lock()
		if s.conn != nil {
			_ = s.conn.Close()
		}
		s.mu.Unlock()
		server.Close()
	})
	return s
}

// ServeHTTP implements http.Handler.
func (s *Stream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()
	s.connected <- r.URL.RequestURI()
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		msg := string(data)
		for key, reply := range s.replies {
			if strings.Contains(msg, key) {
				s.Send(reply)
			}
		}
		select {
		case s.received <- msg:
		default:
		}
	}
}

// PointAt replaces the host of every wss:// address in a CCXT URL table with
// this server's. CCXT dials a ws:// address only with a proxy setting, so the
// caller also sets HttpProxy to "".
func (s *Stream) PointAt(urls any) {
	table, ok := urls.(map[string]any)
	if !ok {
		return
	}
	for key, value := range table {
		address, ok := value.(string)
		if !ok {
			s.PointAt(value)
			continue
		}
		if rest, found := strings.CutPrefix(address, "wss://"); found {
			_, path, _ := strings.Cut(rest, "/")
			table[key] = s.url + "/" + path
		}
	}
}

// AwaitConnection waits for the adapter to dial and returns the path it asked
// for.
func (s *Stream) AwaitConnection() string {
	s.t.Helper()
	select {
	case path := <-s.connected:
		return path
	case <-time.After(wait):
		s.t.Fatal("privatetest: the adapter opened no WebSocket")
		return ""
	}
}

// AwaitMessage waits for a message containing substr and returns it.
func (s *Stream) AwaitMessage(substr string) string {
	s.t.Helper()
	timeout := time.After(wait)
	for {
		select {
		case msg := <-s.received:
			if strings.Contains(msg, substr) {
				return msg
			}
		case <-timeout:
			s.t.Fatalf("privatetest: the adapter sent no message containing %q", substr)
			return ""
		}
	}
}

// Send pushes a frame to the adapter.
func (s *Stream) Send(frame string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		_ = s.conn.WriteMessage(websocket.TextMessage, []byte(frame))
	}
}

// Push sends a frame and returns what the adapter emits for it. CCXT drops an
// update that arrives while no call is waiting for one, so the adapter is given
// time to call again first.
func (s *Stream) Push(frame string, emitted <-chan []base.ExchangePosition) []base.ExchangePosition {
	s.t.Helper()
	time.Sleep(300 * time.Millisecond)
	s.Send(frame)
	return s.Next(emitted)
}

// Next returns the adapter's next emission.
func (s *Stream) Next(emitted <-chan []base.ExchangePosition) []base.ExchangePosition {
	s.t.Helper()
	return Receive(s.t, emitted)
}

// Receive returns the next value an adapter puts on one of its channels.
func Receive[T any](t testing.TB, ch <-chan T) T {
	t.Helper()
	select {
	case v, ok := <-ch:
		if !ok {
			t.Fatal("privatetest: the adapter closed its channel")
		}
		return v
	case <-time.After(wait):
		t.Fatal("privatetest: the adapter emitted nothing")
		var zero T
		return zero
	}
}
