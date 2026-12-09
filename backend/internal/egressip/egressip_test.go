package egressip

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

const expected = "203.0.113.7"

// fast checks with pauses short enough for a test.
func fast(url string) Check {
	return Check{URL: url, Want: net.ParseIP(expected), Attempt: time.Second, Pause: 5 * time.Millisecond}
}

func TestWaitAcceptsOnlyTheExpectedAddress(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		{"match", http.StatusOK, expected + "\n", true},
		{"another address", http.StatusOK, "203.0.113.8\n", false},
		{"not an address", http.StatusOK, "<html>busy</html>", false},
		{"empty", http.StatusOK, "", false},
		{"error status", http.StatusTooManyRequests, expected, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			if err := Wait(ctx, fast(srv.URL)); (err == nil) != tc.ok {
				t.Errorf("Wait: %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

// A job's network can come up after the job has started, so Wait keeps asking: a
// request that hangs, an error and another address are all passed over.
func TestWaitKeepsAskingUntilTheExpectedAddressIsSeen(t *testing.T) {
	release := make(chan struct{})
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch asked.Add(1) {
		case 1:
			<-release
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		case 3:
			_, _ = io.WriteString(w, "203.0.113.8")
		default:
			_, _ = io.WriteString(w, expected)
		}
	}))
	defer srv.Close()
	defer close(release) // before Close, which waits for the hanging request

	c := fast(srv.URL)
	c.Attempt = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := Wait(ctx, c); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if n := asked.Load(); n != 4 {
		t.Errorf("asked %d times, want 4", n)
	}
}

func TestWaitStopsWhenTheContextEnds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "203.0.113.8")
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := Wait(ctx, fast(srv.URL))
	if err == nil {
		t.Fatal("another address passed")
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("Wait took %v after its context ended", time.Since(start))
	}
}

func TestWithDefaults(t *testing.T) {
	c := Check{}.WithDefaults()
	if c.URL != DefaultURL || c.Attempt != DefaultAttempt || c.Pause != DefaultPause {
		t.Errorf("got %+v", c)
	}
	c = Check{URL: "u", Attempt: time.Second, Pause: time.Minute}.WithDefaults()
	if c.URL != "u" || c.Attempt != time.Second || c.Pause != time.Minute {
		t.Errorf("a value that was set changed: %+v", c)
	}
}

func TestParse(t *testing.T) {
	if ip, err := Parse(expected); err != nil || !ip.Equal(net.ParseIP(expected)) {
		t.Errorf("Parse(%q) = %v, %v", expected, ip, err)
	}
	for _, bad := range []string{"", "gembo.example", "203.0.113", " 203.0.113.7"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) was accepted", bad)
		}
	}
}
