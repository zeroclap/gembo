package main

import (
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// proxy is a local HTTPS (CONNECT) proxy that can cut every tunnel and refuse
// new ones for a while.
type proxy struct {
	listener net.Listener
	server   *http.Server

	mu      sync.Mutex
	until   time.Time // refusing until then
	tunnels map[*tunnel]struct{}
}

type tunnel struct{ client, target net.Conn }

func (t *tunnel) close() {
	_ = t.client.Close()
	_ = t.target.Close()
}

func startProxy() (*proxy, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &proxy{listener: listener, tunnels: make(map[*tunnel]struct{})}
	p.server = &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = p.server.Serve(listener) }()
	return p, nil
}

func (p *proxy) url() string { return "http://" + p.listener.Addr().String() }

func (p *proxy) close() {
	_ = p.server.Close()
	p.cut()
}

// outage cuts every tunnel, refuses new ones for d and returns how many it cut.
func (p *proxy) outage(d time.Duration) int {
	p.mu.Lock()
	p.until = time.Now().Add(d)
	p.mu.Unlock()
	return p.cut()
}

func (p *proxy) cut() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.tunnels)
	for t := range p.tunnels {
		t.close()
		delete(p.tunnels, t)
	}
	return n
}

func (p *proxy) refusing() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Now().Before(p.until)
}

// add tracks t unless an outage began while it was being opened.
func (p *proxy) add(t *tunnel) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Now().Before(p.until) {
		return false
	}
	p.tunnels[t] = struct{}{}
	return true
}

func (p *proxy) remove(t *tunnel) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.tunnels, t)
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
		return
	}
	if p.refusing() {
		http.Error(w, "outage", http.StatusServiceUnavailable)
		return
	}
	target, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(r.Context(), "tcp", r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = target.Close()
		http.Error(w, "cannot hijack", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		_ = target.Close()
		return
	}
	t := &tunnel{client: client, target: target}
	if !p.add(t) {
		t.close()
		return
	}
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		p.remove(t)
		t.close()
		return
	}
	go func() {
		_, _ = io.Copy(target, buffered.Reader)
		p.remove(t)
		t.close()
	}()
	go func() {
		_, _ = io.Copy(client, target)
		p.remove(t)
		t.close()
	}()
}
