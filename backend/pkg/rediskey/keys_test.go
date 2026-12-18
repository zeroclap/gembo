package rediskey

import (
	"strings"
	"testing"
)

func TestPositionKeys(t *testing.T) {
	tests := []struct {
		name     string
		fn       func() string
		expected string
	}{
		{
			name:     "PositionPending",
			fn:       PositionPending,
			expected: "gembo:positions:pending",
		},
		{
			name:     "PositionClosing",
			fn:       PositionClosing,
			expected: "gembo:positions:closing",
		},
		{
			name:     "PositionUpdates",
			fn:       PositionUpdates,
			expected: "gembo:positions:updates",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.fn()
			if got != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, got)
			}
		})
	}
}

func TestArbitrageKeys(t *testing.T) {
	got := ArbitragePairs()
	expected := "gembo:arbitrage:pairs"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}

}

func TestArbitragePairPubSub(t *testing.T) {
	got := ArbitragePairPubSub("funding", "BTC/USDT:USDT", "bybit", "okx")
	expected := "gembo:arbitrage:updates:funding:BTC/USDT:USDT:bybit:okx"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}

	// The same pair, named the other way round, is the same channel.
	if other := ArbitragePairPubSub("funding", "BTC/USDT:USDT", "okx", "bybit"); other != got {
		t.Errorf("the pair the other way round is %q, want %q", other, got)
	}

	// Each strategy, symbol and pair has a channel of its own.
	seen := map[string]bool{got: true}
	for _, ch := range []string{
		ArbitragePairPubSub("spread", "BTC/USDT:USDT", "bybit", "okx"),
		ArbitragePairPubSub("funding", "ETH/USDT:USDT", "bybit", "okx"),
		ArbitragePairPubSub("funding", "BTC/USDT:USDT", "bybit", "gate"),
	} {
		if seen[ch] {
			t.Errorf("channel %q is shared", ch)
		}
		seen[ch] = true
	}
}

func TestArbitragePairKey(t *testing.T) {
	got := ArbitragePair("funding", "BTC/USDT:USDT", "bybit", "okx")
	expected := "gembo:arbitrage:BTC/USDT:USDT|funding|bybit|okx"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}

	got = ArbitragePair("spread", "ETH/USDT:USDT", "binance", "okx")
	expected = "gembo:arbitrage:ETH/USDT:USDT|spread|binance|okx"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}
}

func TestMarketKeys(t *testing.T) {
	got := Market("bybit", "BTC/USDT:USDT")
	expected := "gembo:bybit:market:BTC/USDT:USDT"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}

	got = Markets("bybit")
	expected = "gembo:bybit:markets"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}
}

func TestTickerKeys(t *testing.T) {
	got := Ticker("okx", "ETH/USDT:USDT")
	expected := "gembo:okx:ticker:ETH/USDT:USDT"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}

	got = Tickers("okx")
	expected = "gembo:okx:tickers"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}

	got = TickerPubSub("okx")
	expected = "gembo:okx:ticker:updates"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}

	got = TickerSymbolPubSub("okx", "ETH/USDT:USDT")
	expected = "gembo:okx:ticker:updates:ETH/USDT:USDT"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}
}

func TestFundingRateKeys(t *testing.T) {
	got := FundingRate("gate", "SOL/USDT:USDT")
	expected := "gembo:gate:funding:SOL/USDT:USDT"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}

	got = FundingRates("gate")
	expected = "gembo:gate:funding"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}

	got = FundingRatePubSub("gate")
	expected = "gembo:gate:funding:updates"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}
}

func TestBalanceKeys(t *testing.T) {
	got := Balance("bybit", "USDT")
	expected := "gembo:bybit:balance:USDT"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}

	got = Balances("bybit")
	expected = "gembo:bybit:balances"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}

	got = BalancePubSub("bybit")
	expected = "gembo:bybit:balance:updates"
	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}
}

func TestUserPositionFeed(t *testing.T) {
	got := UserPositionFeed("u1", "c1")
	if want := "gembo:users:u1:position:feed:c1"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// Neither the state channels nor their pattern may match it.
	for _, other := range []string{UserPositionStatePubSub("u1", "bybit"), UserPositionStatePattern()} {
		if got == other {
			t.Errorf("%q collides with %q", got, other)
		}
	}
}

func TestRevokedTokenKeyIsUnderTheAuthPrefix(t *testing.T) {
	got := RevokedToken("abc123")
	if got != "gembo:auth:revoked:abc123" {
		t.Errorf("RevokedToken = %q, want gembo:auth:revoked:abc123", got)
	}
	if !strings.HasPrefix(got, AuthPrefix) {
		t.Errorf("%q is not under AuthPrefix %q, so a flush would not know to keep it", got, AuthPrefix)
	}
	if !strings.HasPrefix(AuthPrefix, Prefix+":") {
		t.Errorf("AuthPrefix %q is outside the gembo namespace", AuthPrefix)
	}
}

func TestTokensRevokedBeforeKeyIsUnderTheAuthPrefix(t *testing.T) {
	got := TokensRevokedBefore("user-1")
	if got != "gembo:auth:revoked_before:user-1" {
		t.Errorf("TokensRevokedBefore = %q, want gembo:auth:revoked_before:user-1", got)
	}
	if !strings.HasPrefix(got, AuthPrefix) {
		t.Errorf("%q is not under AuthPrefix %q, so a flush would not know to keep it", got, AuthPrefix)
	}
	// One user's cutoff is never another token's entry.
	if got == RevokedToken("user-1") {
		t.Errorf("a user's cutoff and a token's entry share the key %q", got)
	}
}

func TestFundingHistoryKeys(t *testing.T) {
	symbol := "BTC/USDT:USDT"
	for got, want := range map[string]string{
		FundingHistory("bybit", symbol):         "gembo:bybit:funding_history:BTC/USDT:USDT",
		FundingHistoryCoverage("bybit", symbol): "gembo:bybit:funding_history_coverage:BTC/USDT:USDT",
		FundingHistoryStatus("bybit"):           "gembo:bybit:funding_history_status",
		FundingHistoryPubSub("bybit"):           "gembo:bybit:funding_history:updates",
		FundingHistoryCoveragePattern():         "gembo:*:funding_history_coverage:*",
	} {
		if got != want {
			t.Errorf("key = %q, want %q", got, want)
		}
		// A flush must delete them: they are market data, read again from the venues.
		if strings.HasPrefix(got, AuthPrefix) || strings.HasPrefix(got, UserPrefix) {
			t.Errorf("%q would survive a flush", got)
		}
	}
}
