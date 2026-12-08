package positionmanager

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/pkg/rediskey"
)

// subscriptions is a stand-in for Redis that notes what is subscribed to.
type subscriptions struct {
	mu       sync.Mutex
	commands []string
}

// serve answers one connection: it refuses HELLO, so that the client speaks the
// older protocol, and takes the rest without a word.
func (s *subscriptions) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	line := func() (string, bool) {
		l, err := r.ReadString('\n')
		return strings.TrimSuffix(l, "\r\n"), err == nil
	}
	for {
		head, ok := line()
		if !ok || !strings.HasPrefix(head, "*") {
			return
		}
		n, err := strconv.Atoi(head[1:])
		if err != nil {
			return
		}
		args := make([]string, 0, n)
		for range n {
			if _, ok := line(); !ok { // the length
				return
			}
			arg, ok := line()
			if !ok {
				return
			}
			args = append(args, arg)
		}
		switch strings.ToLower(args[0]) {
		case "subscribe", "psubscribe":
			s.mu.Lock()
			for _, name := range args[1:] {
				s.commands = append(s.commands, strings.ToLower(args[0])+" "+name)
			}
			s.mu.Unlock()
		case "hello", "client":
			_, _ = io.WriteString(conn, "-ERR unknown command\r\n")
		default:
			_, _ = io.WriteString(conn, "+OK\r\n")
		}
	}
}

func (s *subscriptions) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.commands)
}

// The api asks Redis how many subscribe to the listening channel, which Redis
// counts for a channel and not for a pattern. It must come after the requests are
// subscribed to, so that "listening" means they are taken.
func TestExecutorSaysThatItIsListening(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	subs := &subscriptions{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go subs.serve(conn)
		}
	}()

	rc := goredis.NewClient(&goredis.Options{Addr: ln.Addr().String(), DisableIdentity: true})
	defer func() { _ = rc.Close() }()
	trader := &Trader{redis: rc, logger: slog.New(slog.DiscardHandler)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = trader.runExecutor(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	want := "subscribe " + rediskey.PositionManagerListening()
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Contains(subs.seen(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("subscribed %q, want %q among them", subs.seen(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := subs.seen()
	closing := slices.Index(got, "psubscribe "+rediskey.UserPositionClosingPattern())
	if closing < 0 || closing > slices.Index(got, want) {
		t.Errorf("subscribed %q, want the requests before %q", got, want)
	}
}
