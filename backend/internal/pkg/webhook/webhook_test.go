package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// The example of the Standard Webhooks specification's libraries, so that a
// receiver built on one checks what Gembo signs.
func TestSignMatchesStandardWebhooks(t *testing.T) {
	got, err := Sign("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", "msg_p5jXN8AQM9LWM0D4loKWxJek", 1614265330,
		[]byte(`{"test": 2432232314}`))
	if err != nil || got != "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=" {
		t.Errorf("signed %q, %v", got, err)
	}
	for _, secret := range []string{"", "MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", "whsec_", "whsec_!!"} {
		if _, err := Sign(secret, "id", 1, nil); err == nil {
			t.Errorf("signed with %q", secret)
		}
	}
	first, err := NewSecret()
	second, _ := NewSecret()
	if err != nil || first == second {
		t.Fatalf("secrets %q, %q, %v", first, second, err)
	}
	if _, err := Sign(first, "id", 1, nil); err != nil {
		t.Errorf("a new secret does not sign: %v", err)
	}
}

func TestOnlyPublicAddressesAreAllowed(t *testing.T) {
	for _, s := range []string{
		"0.0.0.0", "0.1.2.3", "10.0.0.1", "100.64.0.1", "127.0.0.1", "127.9.9.9", "169.254.169.254", "172.16.0.1",
		"172.31.255.255", "192.0.0.1", "192.0.2.1", "192.88.99.1", "192.168.1.1", "198.18.0.1", "198.51.100.1",
		"203.0.113.1", "224.0.0.1", "240.0.0.1", "255.255.255.255",
		"::", "::1", "::ffff:10.0.0.1", "::ffff:169.254.169.254", "fe80::1", "fc00::1", "fd00:ec2::254", "ff02::1",
		"64:ff9b::a9fe:a9fe", "100::1", "2001::1", "2001:db8::1", "2002:a9fe:a9fe::1", "3fff::1",
	} {
		addr := netip.MustParseAddr(s)
		if (Policy{}).allows(addr, false) || (Policy{AllowLoopback: true}).allows(addr, false) {
			t.Errorf("%s is allowed", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "8.8.8.8", "93.184.216.34", "2606:4700:4700::1111", "2a00:1450:4001::200e"} {
		if !(Policy{}).allows(netip.MustParseAddr(s), false) {
			t.Errorf("%s is refused", s)
		}
	}
}

func TestCheckURL(t *testing.T) {
	ten, err := ParseNetworks([]string{" 10.20.0.0/16 ", "", "192.168.1.5"})
	if err != nil || len(ten) != 2 {
		t.Fatalf("networks %v, %v", ten, err)
	}
	if _, err := ParseNetworks([]string{"10.0.0.0/8", "everything"}); err == nil {
		t.Error("a list that is not one was read")
	}
	prod, dev, lan := Policy{}, Policy{AllowLoopback: true}, Policy{Allowed: ten}
	for _, tt := range []struct {
		policy Policy
		url    string
		ok     bool
	}{
		{prod, "https://hooks.example.com/services/x?token=1", true},
		{prod, "https://93.184.216.34:8443/x", true},
		{prod, "http://hooks.example.com/x", false},
		{prod, "http://93.184.216.34/x", false},
		{prod, "ftp://example.com/x", false},
		{prod, "example.com/x", false},
		{prod, "https:///x", false},
		{prod, "https://user@example.com/x", false},
		{prod, "https://example.com/x#part", false},
		{prod, "https://example.com/" + strings.Repeat("x", maxURL), false},
		{prod, "https://localhost/x", false},
		{prod, "https://LocalHost:9000/x", false},
		{prod, "http://127.0.0.1:9000/x", false},
		{prod, "https://[::1]/x", false},
		{prod, "https://169.254.169.254/latest/meta-data", false},
		{prod, "https://[::ffff:127.0.0.1]/x", false},
		{dev, "http://localhost:9000/x", true},
		{dev, "http://127.0.0.1:9000/x", true},
		{dev, "http://[::1]:9000/x", true},
		{dev, "http://hooks.example.com/x", false},
		{dev, "https://10.20.0.1/x", false},
		{lan, "https://10.20.0.1/x", true},
		{lan, "https://192.168.1.5/x", true},
		{lan, "https://192.168.1.6/x", false},
		{lan, "http://10.20.0.1/x", false},
	} {
		_, err := tt.policy.CheckURL(tt.url)
		if (err == nil) != tt.ok {
			t.Errorf("%+v %s: %v", tt.policy, tt.url, err)
		}
		if err != nil && strings.Contains(err.Error(), "token=1") {
			t.Errorf("an error repeats the address: %v", err)
		}
	}
}

func TestHintShowsTheHostAndTheLastCharacters(t *testing.T) {
	for raw, want := range map[string]string{
		"https://hooks.example.com/services/T000/abcdefgh1234": "hooks.example.com/…1234",
		"https://example.com:8443/x?token=abcdefgh5678":        "example.com:8443/…5678",
		"https://example.com/short":                            "example.com",
		"https://example.com":                                  "example.com",
	} {
		u, err := (Policy{}).CheckURL(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := Hint(u); got != want {
			t.Errorf("%s: %q, want %q", raw, got, want)
		}
	}
}

func note() domain.Notification {
	return domain.Notification{
		ID: "n-1", Topic: "position.close_failed", Severity: domain.SeverityCritical, Title: "Close failed",
		Body: "Still held.", Detail: "venue said a secret thing", Symbol: "BTC/USDT:USDT", Venue: "bybit",
		PositionID: "p-1", DealID: "d-1", GroupKey: "g-1", Data: json.RawMessage(`{"leg":"long"}`),
		OccurredAt: time.Date(2027, 1, 5, 10, 0, 0, 0, time.FixedZone("x", 3600)),
	}
}

func TestBody(t *testing.T) {
	full, err := Body(note(), false)
	want := `{"version":1,"id":"n-1","type":"position.close_failed","timestamp":"2027-01-05T09:00:00Z",` +
		`"data":{"severity":"critical","title":"Close failed","body":"Still held.","symbol":"BTC/USDT:USDT",` +
		`"venue":"bybit","position_id":"p-1","deal_id":"d-1","group_key":"g-1","figures":{"leg":"long"}}}`
	if err != nil || string(full) != want {
		t.Errorf("full body %s, %v", full, err)
	}
	minimal, err := Body(note(), true)
	want = `{"version":1,"id":"n-1","type":"notification","timestamp":"2027-01-05T09:00:00Z",` +
		`"data":{"severity":"critical","title":"Gembo: a critical notification","body":"See it with: gembo notifications show n-1"}}`
	if err != nil || string(minimal) != want {
		t.Errorf("minimal body %s, %v", minimal, err)
	}
	info := note()
	info.Severity, info.Data = domain.SeverityInfo, json.RawMessage(`{}`)
	if body, _ := Body(info, true); !strings.Contains(string(body), "Gembo: an info notification") {
		t.Errorf("minimal body %s", body)
	}
	if body, _ := Body(info, false); strings.Contains(string(body), "figures") {
		t.Errorf("no figures, and the body says %s", body)
	}
}

// receiver is a webhook on this machine that answers as it is told.
type receiver struct {
	*httptest.Server
	mu     sync.Mutex
	got    []*http.Request
	bodies []string
}

func newReceiver(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) *receiver {
	t.Helper()
	out := &receiver{}
	out.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		out.mu.Lock()
		out.got, out.bodies = append(out.got, r), append(out.bodies, string(body))
		out.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(out.Close)
	return out
}

func (r *receiver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

const secret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"

// token is the part of an address that must not reach an error.
const token = "TOKEN-abcdefgh"

func settings(t *testing.T, url string) string {
	t.Helper()
	out, err := domain.WebhookSettings{URL: url, Secret: secret}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func send(t *testing.T, policy Policy, url string) domain.SendOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out := NewSender(policy).Send(ctx, settings(t, url), note(), false)
	if strings.Contains(out.Error, token) {
		t.Errorf("the error holds the address: %s", out.Error)
	}
	return out
}

var dev = Policy{AllowLoopback: true}

func TestSendPostsASignedMessage(t *testing.T) {
	r := newReceiver(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	if out := send(t, dev, r.URL+"/"+token); out.Result != domain.SendDelivered || out.Error != "" {
		t.Fatalf("sent %+v", out)
	}
	req, body := r.got[0], r.bodies[0]
	want, _ := Body(note(), false)
	if req.Method != http.MethodPost || req.URL.Path != "/"+token || body != string(want) ||
		req.Header.Get("Content-Type") != "application/json" || req.Header.Get("User-Agent") != userAgent {
		t.Errorf("got %s %s %q with %v", req.Method, req.URL, body, req.Header)
	}
	at, err := strconv.ParseInt(req.Header.Get("webhook-timestamp"), 10, 64)
	if err != nil || time.Since(time.Unix(at, 0)) > time.Minute || req.Header.Get("webhook-id") != "n-1" {
		t.Errorf("headers %v", req.Header)
	}
	signature, _ := Sign(secret, "n-1", at, []byte(body))
	if req.Header.Get("webhook-signature") != signature {
		t.Errorf("signature %q, want %q", req.Header.Get("webhook-signature"), signature)
	}
}

func TestWhatAReceiversAnswerMeans(t *testing.T) {
	for _, tt := range []struct {
		status     int
		retryAfter string
		result     domain.SendResult
		wait       time.Duration
		says       string
	}{
		{200, "", domain.SendDelivered, 0, ""},
		{204, "", domain.SendDelivered, 0, ""},
		{400, "", domain.SendRetry, 0, "400 Bad Request"},
		{404, "", domain.SendRetry, 0, "404"},
		{410, "", domain.SendGone, 0, "410 Gone"},
		{429, "120", domain.SendRetry, 2 * time.Minute, "429"},
		{503, "86400", domain.SendRetry, time.Hour, "503"},
		{503, "99999999999999999999", domain.SendRetry, 0, "503"},
		{503, "-5", domain.SendRetry, 0, "503"},
		{503, "soon", domain.SendRetry, 0, "503"},
		{500, "", domain.SendRetry, 0, "500"},
	} {
		r := newReceiver(t, func(w http.ResponseWriter, _ *http.Request) {
			if tt.retryAfter != "" {
				w.Header().Set("Retry-After", tt.retryAfter)
			}
			w.WriteHeader(tt.status)
			_, _ = w.Write([]byte("a reply that is not kept"))
		})
		out := send(t, dev, r.URL+"/"+token)
		if out.Result != tt.result || out.RetryAfter != tt.wait || !strings.Contains(out.Error, tt.says) ||
			strings.Contains(out.Error, "not kept") {
			t.Errorf("%d %q: %+v", tt.status, tt.retryAfter, out)
		}
	}
	now := time.Date(2027, 1, 5, 10, 0, 0, 0, time.UTC)
	if got := retryAfter(now.Add(3*time.Minute).Format(http.TimeFormat), now); got != 3*time.Minute {
		t.Errorf("a date: %s", got)
	}
}

func TestSendFollowsNoRedirect(t *testing.T) {
	elsewhere := newReceiver(t, func(http.ResponseWriter, *http.Request) {})
	r := newReceiver(t, func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, elsewhere.URL, http.StatusTemporaryRedirect)
	})
	out := send(t, dev, r.URL+"/"+token)
	if out.Result != domain.SendRetry || !strings.Contains(out.Error, "redirects are not followed") || elsewhere.count() != 0 {
		t.Errorf("sent %+v, elsewhere got %d", out, elsewhere.count())
	}
}

func TestSendThatGetsNoAnswerIsTriedAgain(t *testing.T) {
	release := make(chan struct{})
	slow := newReceiver(t, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	out := NewSender(dev).Send(ctx, settings(t, slow.URL+"/"+token), note(), false)
	if out.Result != domain.SendRetry || out.Error != "no answer in time" {
		t.Errorf("slow: %+v", out)
	}

	down := newReceiver(t, func(http.ResponseWriter, *http.Request) {})
	url := down.URL + "/" + token
	down.Close()
	out = send(t, dev, url)
	if out.Result != domain.SendRetry || !strings.HasPrefix(out.Error, "dial: ") || strings.Contains(out.Error, "127.0.0.1") {
		t.Errorf("down: %+v", out)
	}
}

// What is kept of a failed call holds no address, neither the receiver's nor
// one of Gembo's own, and nothing of what was answered.
func TestTheReasonOfAFailedCallHoldsNoAddressAndNoReply(t *testing.T) {
	call := func(err error) string {
		return reason(&url.Error{Op: "Post", URL: "https://example.com/" + token, Err: err})
	}
	resolver := &net.DNSError{Err: "read udp 172.17.0.2:41234->192.168.65.7:53: i/o timeout", Server: "192.168.65.7:53", IsTimeout: true}
	for _, tt := range []struct {
		err  error
		want string
	}{
		{&net.OpError{Op: "dial", Err: resolver}, "the name could not be resolved: the resolver did not answer in time"},
		{&net.DNSError{Err: "no such host", IsNotFound: true}, "the name could not be resolved: no such host"},
		{&net.DNSError{Err: "server misbehaving", Server: "192.168.65.7:53"}, "the name could not be resolved"},
		{&net.OpError{Op: "read", Net: "tcp", Source: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5)}, Err: errors.New("connection reset by peer")}, "read: connection reset by peer"},
		{io.EOF, "the receiver closed the connection without an answer"},
		{errors.New(`net/http: HTTP/1.x transport connection broken: malformed HTTP response "SSH-2.0-OpenSSH_9.6"`), "the call failed: no HTTP answer that can be read"},
	} {
		if got := call(tt.err); got != tt.want {
			t.Errorf("%v: %q, want %q", tt.err, got, tt.want)
		}
	}
}

// An address inside the server's network is refused when it is written so, and
// when it is what a name resolves to.
func TestSendRefusesAnInternalAddress(t *testing.T) {
	r := newReceiver(t, func(http.ResponseWriter, *http.Request) {})
	port := r.URL[strings.LastIndex(r.URL, ":"):]
	for _, tt := range []struct {
		policy Policy
		url    string
	}{
		{Policy{}, r.URL + "/" + token},
		{Policy{}, "https://10.0.0.1/" + token},
		{Policy{}, "https://169.254.169.254/" + token},
		// A name that only the resolver knows to be this machine: the check is
		// made when the connection is, after it was resolved.
		{Policy{}, "https://localhost." + port + "/" + token},
		{dev, "https://localhost." + port + "/" + token},
	} {
		if _, err := tt.policy.CheckURL(tt.url); strings.Contains(tt.url, "localhost.") && err != nil {
			t.Fatalf("%s was refused before it was resolved: %v", tt.url, err)
		}
		out := send(t, tt.policy, tt.url)
		if out.Result != domain.SendRefused || !strings.Contains(out.Error, "public address") && !strings.Contains(out.Error, "https") {
			t.Errorf("%s: %+v", tt.url, out)
		}
	}
	if r.count() != 0 {
		t.Errorf("the receiver was reached %d times", r.count())
	}
}

func TestSendRefusesSettingsItCannotRead(t *testing.T) {
	sender := NewSender(dev)
	for _, s := range []string{"", "not json", `{"url":"http://127.0.0.1:1/x","secret":"nope"}`, `{"secret":"` + secret + `"}`} {
		if out := sender.Send(context.Background(), s, note(), false); out.Result != domain.SendRefused || out.Error == "" {
			t.Errorf("%q: %+v", s, out)
		}
	}
	if sender.Kind() != domain.ChannelWebhook {
		t.Errorf("kind %s", sender.Kind())
	}
}
