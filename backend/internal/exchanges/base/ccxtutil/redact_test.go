package ccxtutil

import (
	"strings"
	"testing"
)

func TestRedactURLsKeepsTheHostAndDropsTheRest(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{
			"a listen key in a stream URL",
			"Connection to wss://fstream.binance.com/ws/pqia91ma19a5s61cv6a81va65sdf19v8a65a1a5s61cv6a81va65sdf19v8a65a1 timed out due to a ping-pong keepalive missing on time",
			"Connection to wss://fstream.binance.com/<redacted> timed out due to a ping-pong keepalive missing on time",
		},
		{
			"a signature in a query",
			`binance GET https://fapi.binance.com/fapi/v2/positionRisk?timestamp=1&signature=deadbeef request timed out (10000 ms)`,
			`binance GET https://fapi.binance.com/<redacted> request timed out (10000 ms)`,
		},
		{
			"two URLs",
			"wss://a.example/x?k=1 then https://b.example/y",
			"wss://a.example/<redacted> then https://b.example/<redacted>",
		},
		{"no URL", "websocket: bad handshake", "websocket: bad handshake"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RedactURLs(tt.in); got != tt.want {
				t.Errorf("got  %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestRedactURLsLeavesNoQueryBehind(t *testing.T) {
	got := RedactURLs("failed on https://api.example.com/v5/position/list?apiKey=SECRET&sign=abc")
	for _, secret := range []string{"SECRET", "sign=", "apiKey"} {
		if strings.Contains(got, secret) {
			t.Errorf("%q still contains %q", got, secret)
		}
	}
}
