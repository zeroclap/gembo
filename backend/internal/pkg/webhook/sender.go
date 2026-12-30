package webhook

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/redact"
)

const (
	// bodyVersion is the version of the JSON body; a change that could break a
	// receiver raises it.
	bodyVersion = 1
	// minimalType is the type of a message that says only how urgent it is.
	minimalType = "notification"
	// maxRetryAfter is the longest a receiver may ask to be left: a misconfigured
	// one must not keep a critical notification back for a day.
	maxRetryAfter = time.Hour
	// maxReply is how much of a reply is read before it is closed. None of it is
	// kept.
	maxReply  = 64 << 10
	maxError  = 300
	userAgent = "Gembo-Webhook/1"
)

// Sender posts notifications to webhooks.
type Sender struct {
	policy Policy
	now    func() time.Time
}

// NewSender returns a sender that calls only what policy allows.
func NewSender(policy Policy) *Sender { return &Sender{policy: policy, now: time.Now} }

// Kind is webhook.
func (s *Sender) Kind() domain.ChannelKind { return domain.ChannelWebhook }

type message struct {
	Version   int    `json:"version"`
	ID        string `json:"id"`
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Data      any    `json:"data"`
}

type messageData struct {
	Severity   domain.Severity `json:"severity"`
	Title      string          `json:"title"`
	Body       string          `json:"body"`
	Symbol     string          `json:"symbol,omitempty"`
	Venue      string          `json:"venue,omitempty"`
	PositionID string          `json:"position_id,omitempty"`
	DealID     string          `json:"deal_id,omitempty"`
	GroupKey   string          `json:"group_key,omitempty"`
	Figures    json.RawMessage `json:"figures,omitempty"`
}

// Body is the JSON a notification is sent as. It never holds the detail, which
// stays in the inbox. A minimal one holds only how urgent it is and what to run.
func Body(n domain.Notification, minimal bool) ([]byte, error) {
	m := message{
		Version: bodyVersion, ID: n.ID, Type: string(n.Topic),
		Timestamp: n.OccurredAt.UTC().Format(time.RFC3339Nano),
	}
	if minimal {
		article := "a"
		if n.Severity == domain.SeverityInfo {
			article = "an"
		}
		m.Type = minimalType
		m.Data = messageData{
			Severity: n.Severity,
			Title:    fmt.Sprintf("Gembo: %s %s notification", article, n.Severity),
			Body:     "See it with: gembo notifications show " + n.ID,
		}
	} else {
		data := messageData{
			Severity: n.Severity, Title: n.Title, Body: n.Body, Symbol: n.Symbol, Venue: n.Venue,
			PositionID: n.PositionID, DealID: n.DealID, GroupKey: n.GroupKey,
		}
		if len(n.Data) > 0 && string(n.Data) != "{}" {
			data.Figures = n.Data
		}
		m.Data = data
	}
	return json.Marshal(m)
}

// refused is a connection that the policy did not let be made.
type refused struct{ addr netip.Addr }

func (r *refused) Error() string {
	return r.addr.String() + " is not a public address, and a webhook may not reach it"
}

// Send posts n to the webhook of settings.
func (s *Sender) Send(ctx context.Context, settings string, n domain.Notification, minimal bool) domain.SendOutcome {
	fail := func(result domain.SendResult, format string, args ...any) domain.SendOutcome {
		return domain.SendOutcome{Result: result, Error: redact.Text(fmt.Sprintf(format, args...), maxError)}
	}
	var to domain.WebhookSettings
	if err := json.Unmarshal([]byte(settings), &to); err != nil {
		return fail(domain.SendRefused, "the channel's settings cannot be read")
	}
	u, err := s.policy.CheckURL(to.URL)
	if err != nil {
		return fail(domain.SendRefused, "%s", err)
	}
	body, err := Body(n, minimal)
	if err != nil {
		return fail(domain.SendRefused, "the message cannot be written: %s", err)
	}
	timestamp := s.now().Unix()
	signature, err := Sign(to.Secret, n.ID, timestamp, body)
	if err != nil {
		return fail(domain.SendRefused, "%s", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(string(body)))
	if err != nil {
		return fail(domain.SendRefused, "the request cannot be made")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("webhook-id", n.ID)
	request.Header.Set("webhook-timestamp", strconv.FormatInt(timestamp, 10))
	request.Header.Set("webhook-signature", signature)

	// Each send makes its connection, so that each is checked; no proxy, which
	// would be what is checked instead of the receiver. A name with addresses of
	// both families is dialled twice at once.
	var allowed atomic.Bool
	var blocked atomic.Pointer[refused]
	local := isLocalName(u.Hostname())
	dialer := &net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		addr, err := netip.ParseAddr(host)
		if err != nil {
			return err
		}
		if !s.policy.allows(addr, local) {
			no := &refused{addr}
			blocked.Store(no)
			return no
		}
		allowed.Store(true)
		return nil
	}}
	transport := &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	reply, err := client.Do(request)
	if err != nil {
		no := blocked.Load()
		switch {
		case no != nil && !allowed.Load():
			return fail(domain.SendRefused, "%s", no)
		case errors.Is(err, context.DeadlineExceeded):
			return fail(domain.SendRetry, "no answer in time")
		}
		return fail(domain.SendRetry, "%s", reason(err))
	}
	defer func() { _ = reply.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(reply.Body, maxReply))

	switch code := reply.StatusCode; {
	case code >= 200 && code < 300:
		return domain.SendOutcome{Result: domain.SendDelivered}
	case code == http.StatusGone:
		return fail(domain.SendGone, "the receiver answered 410 Gone")
	default:
		out := fail(domain.SendRetry, "the receiver answered %d %s", code, http.StatusText(code))
		if code >= 300 && code < 400 {
			out = fail(domain.SendRetry, "the receiver answered %d: redirects are not followed", code)
		}
		out.RetryAfter = retryAfter(reply.Header.Get("Retry-After"), s.now())
		return out
	}
}

// reason is what went wrong with a call, in words of its own. Go's errors can
// hold what must not be kept: the address, which may carry a secret, Gembo's
// own addresses and its resolver's, and bytes of a reply that is not HTTP. So
// only what is known to hold none of these is passed on.
func reason(err error) string {
	var dns *net.DNSError
	if errors.As(err, &dns) {
		switch {
		case dns.IsNotFound:
			return "the name could not be resolved: no such host"
		case dns.IsTimeout:
			return "the name could not be resolved: the resolver did not answer in time"
		}
		return "the name could not be resolved"
	}
	// What is wrong with the receiver's certificate.
	var certificate *tls.CertificateVerificationError
	if errors.As(err, &certificate) {
		return certificate.Error()
	}
	// A network operation: "dial: connect: connection refused". Its Err holds
	// no address.
	var op *net.OpError
	if errors.As(err, &op) {
		return op.Op + ": " + op.Err.Error()
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "the receiver closed the connection without an answer"
	}
	return "the call failed: no HTTP answer that can be read"
}

// retryAfter is what a Retry-After header asks, in seconds or as a date, and 0
// when it asks nothing.
func retryAfter(value string, now time.Time) time.Duration {
	if value == "" {
		return 0
	}
	var wait time.Duration
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		wait = time.Duration(min(max(seconds, 0), int64(maxRetryAfter/time.Second))) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		wait = at.Sub(now)
	}
	return min(max(wait, 0), maxRetryAfter)
}
