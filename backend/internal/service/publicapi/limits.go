package publicapi

// The limits of a program anyone can reach: how often one client address may
// ask, and how many live feeds may be open. A client address is the address
// that connected, or, behind a reverse proxy named in the configuration, the one
// the proxy says. Nothing of an address is written down or logged.

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/config"
)

// The limits when none is set.
const (
	DefaultRequestsPerMinute = 300
	DefaultBurst             = 60
	DefaultSocketsPerAddress = 10
	DefaultMaxSockets        = 2000
)

// maxClients is how many client addresses the rate limit remembers. A flood of
// new ones makes it forget some, never stop.
const maxClients = 100_000

// Limits are what a client, and all clients together, are held to. A zero is the
// default, never no limit.
type Limits struct {
	RequestsPerMinute int // units of one client address
	Burst             int // units at once; never less than the dearest request
	SocketsPerAddress int
	MaxSockets        int
	TrustedProxies    []netip.Prefix // whose X-Forwarded-For names the client
}

// LimitsOf reads the configuration's limits.
func LimitsOf(c config.PublicAPIConfig) (Limits, error) {
	l := Limits{
		RequestsPerMinute: c.RequestsPerMinute,
		Burst:             c.Burst,
		SocketsPerAddress: c.SocketsPerAddress,
		MaxSockets:        c.MaxSockets,
	}
	for _, s := range c.TrustedProxies {
		p, err := parsePrefix(s)
		if err != nil {
			return Limits{}, fmt.Errorf("public_api.trusted_proxies (PUBLIC_API_TRUSTED_PROXIES): %w", err)
		}
		l.TrustedProxies = append(l.TrustedProxies, p)
	}
	return l.withDefaults()
}

// parsePrefix reads an address or a network.
func parsePrefix(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if addr, err := netip.ParseAddr(s); err == nil {
		addr = addr.Unmap()
		return netip.PrefixFrom(addr, addr.BitLen()), nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%q is not an address or a network", s)
	}
	return p.Masked(), nil
}

func (l Limits) withDefaults() (Limits, error) {
	for name, field := range map[string]struct {
		value *int
		def   int
	}{
		"requests_per_minute": {&l.RequestsPerMinute, DefaultRequestsPerMinute},
		"burst":               {&l.Burst, DefaultBurst},
		"sockets_per_address": {&l.SocketsPerAddress, DefaultSocketsPerAddress},
		"max_sockets":         {&l.MaxSockets, DefaultMaxSockets},
	} {
		if *field.value < 0 {
			return Limits{}, fmt.Errorf("public_api.%s must not be negative", name)
		}
		if *field.value == 0 {
			*field.value = field.def
		}
	}
	l.Burst = max(l.Burst, costAll) // or a whole list could never be read
	return l, nil
}

// clientKey names whom a request counts against: the address that connected, or,
// when that is a trusted proxy, the last address in X-Forwarded-For that is not
// one, which is what the proxy saw. An IPv6 client is counted by its /64, which
// is what one client is usually given.
func clientKey(r *http.Request, proxies []netip.Prefix) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	addr = addr.Unmap()
	trusted := func(a netip.Addr) bool {
		return slices.ContainsFunc(proxies, func(p netip.Prefix) bool { return p.Contains(a) })
	}
	if trusted(addr) {
		forwarded := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		for i := len(forwarded) - 1; i >= 0; i-- {
			a, err := netip.ParseAddr(strings.TrimSpace(forwarded[i]))
			if err != nil {
				break // nothing left of what is not an address can be believed
			}
			addr = a.Unmap()
			if !trusted(addr) {
				break
			}
		}
	}
	if addr.Is6() {
		if p, err := addr.Prefix(64); err == nil {
			return p.String()
		}
	}
	return addr.String()
}

// rateLimiter is a token bucket for each client: it holds burst units, refills at
// a steady rate, and a request takes its cost.
type rateLimiter struct {
	mu      sync.Mutex
	perSec  float64
	burst   float64
	now     func() time.Time
	clients map[string]bucket
	swept   time.Time
	max     int
}

type bucket struct {
	units float64
	at    time.Time
}

func newRateLimiter(perMinute, burst int, now func() time.Time) *rateLimiter {
	return &rateLimiter{
		perSec: float64(perMinute) / 60, burst: float64(burst), now: now,
		clients: map[string]bucket{}, max: maxClients,
	}
}

// take takes cost units of a client. When it has not that many, it takes none and
// says how long it is until it will.
func (l *rateLimiter) take(client string, cost int) (wait time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweep(now)

	b, known := l.clients[client]
	if !known {
		b = bucket{units: l.burst}
	} else {
		b.units = min(l.burst, b.units+now.Sub(b.at).Seconds()*l.perSec)
	}
	b.at = now
	if want := float64(cost); b.units >= want {
		b.units -= want
		ok = true
	} else {
		wait = time.Duration((want - b.units) / l.perSec * float64(time.Second))
	}
	l.clients[client] = b
	return wait, ok
}

// sweep forgets clients that have their whole burst again, which a new client
// has too, once a minute and whenever there are too many. If that is not enough
// it forgets others, at random.
func (l *rateLimiter) sweep(now time.Time) {
	if len(l.clients) < l.max && now.Sub(l.swept) < time.Minute {
		return
	}
	l.swept = now
	for client, b := range l.clients {
		if b.units+now.Sub(b.at).Seconds()*l.perSec >= l.burst {
			delete(l.clients, client)
		}
	}
	for client := range l.clients { // in an order of Go's choosing
		if len(l.clients) < l.max*9/10 {
			break
		}
		delete(l.clients, client)
	}
}

var (
	errTooManyOfAddress = errors.New("too many sockets of one address")
	errTooManySockets   = errors.New("too many sockets")
)

// socketLimiter counts the live feeds that are open.
type socketLimiter struct {
	mu        sync.Mutex
	perClient int
	max       int
	total     int
	clients   map[string]int
}

func newSocketLimiter(perClient, max int) *socketLimiter {
	return &socketLimiter{perClient: perClient, max: max, clients: map[string]int{}}
}

// acquire takes a socket for a client, which release gives back.
func (s *socketLimiter) acquire(client string) (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clients[client] >= s.perClient {
		return nil, errTooManyOfAddress
	}
	if s.total >= s.max {
		return nil, errTooManySockets
	}
	s.clients[client]++
	s.total++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.total--
			if s.clients[client]--; s.clients[client] <= 0 {
				delete(s.clients, client)
			}
		})
	}, nil
}

// retryAfter says in the reply's header when to ask again.
func retryAfter(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
}

// bufferedReply holds a reply until it is sent.
type bufferedReply struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *bufferedReply) Header() http.Header         { return b.header }
func (b *bufferedReply) WriteHeader(status int)      { b.status = status }
func (b *bufferedReply) Write(p []byte) (int, error) { return b.body.Write(p) }

// send writes the reply to w.
func (b *bufferedReply) send(w http.ResponseWriter) {
	for name, values := range b.header {
		w.Header()[name] = values
	}
	w.WriteHeader(b.status)
	_, _ = w.Write(b.body.Bytes()) // a client that left is not an error of ours
}
