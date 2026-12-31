// Package rediskey defines the Redis key naming conventions for gembo.
// All keys follow the pattern: gembo:<exchange>:<type>:<symbol>
package rediskey

import (
	"fmt"
	"strings"
)

const prefix = "gembo"

// Prefix is the common key prefix used by all gembo keys.
// Useful for SCAN-based bulk operations (e.g. flush).
const Prefix = prefix

// Market returns the hash key for a single market.
//
//	gembo:<exchange>:market:<symbol>
func Market(exchangeID, symbol string) string {
	return fmt.Sprintf("%s:%s:market:%s", prefix, exchangeID, symbol)
}

// Markets returns the set key that holds all symbols for an exchange's markets.
//
//	gembo:<exchange>:markets
func Markets(exchangeID string) string {
	return fmt.Sprintf("%s:%s:markets", prefix, exchangeID)
}

// Ticker returns the hash key for a single ticker.
//
//	gembo:<exchange>:ticker:<symbol>
func Ticker(exchangeID, symbol string) string {
	return fmt.Sprintf("%s:%s:ticker:%s", prefix, exchangeID, symbol)
}

// Tickers returns the set key that holds all symbols for an exchange's tickers.
//
//	gembo:<exchange>:tickers
func Tickers(exchangeID string) string {
	return fmt.Sprintf("%s:%s:tickers", prefix, exchangeID)
}

// TickerPubSub returns the Pub/Sub channel name for ticker updates on an exchange.
//
//	gembo:<exchange>:ticker:updates
func TickerPubSub(exchangeID string) string {
	return fmt.Sprintf("%s:%s:ticker:updates", prefix, exchangeID)
}

// TickerSymbolPubSub returns the Pub/Sub channel name for the updates of one
// symbol's ticker on an exchange (issue #248). Each ticker is published on it as
// well as on TickerPubSub, so that a reader of a few symbols (the spread monitor)
// need not decode every symbol of the venue. The symbol is the last segment, so
// the pattern of TickerPubSub, which ends in "ticker:updates", does not match it.
//
//	gembo:<exchange>:ticker:updates:<symbol>
func TickerSymbolPubSub(exchangeID, symbol string) string {
	return fmt.Sprintf("%s:%s:ticker:updates:%s", prefix, exchangeID, symbol)
}

// FundingRate returns the hash key for a single funding rate.
//
//	gembo:<exchange>:funding:<symbol>
func FundingRate(exchangeID, symbol string) string {
	return fmt.Sprintf("%s:%s:funding:%s", prefix, exchangeID, symbol)
}

// FundingRates returns the set key that holds all symbols with funding rates.
//
//	gembo:<exchange>:funding
func FundingRates(exchangeID string) string {
	return fmt.Sprintf("%s:%s:funding", prefix, exchangeID)
}

// FundingRatePubSub returns the Pub/Sub channel name for funding rate updates on an exchange.
//
//	gembo:<exchange>:funding:updates
func FundingRatePubSub(exchangeID string) string {
	return fmt.Sprintf("%s:%s:funding:updates", prefix, exchangeID)
}

// FundingHistory returns the sorted set that holds a contract's funding
// settlements of the rolling window, scored by settlement time.
//
//	gembo:<exchange>:funding_history:<symbol>
func FundingHistory(exchangeID, symbol string) string {
	return fmt.Sprintf("%s:%s:funding_history:%s", prefix, exchangeID, symbol)
}

// FundingHistoryCoverage returns the hash that says how much of a contract's
// funding history is stored. A contract without one has not been read.
//
//	gembo:<exchange>:funding_history_coverage:<symbol>
func FundingHistoryCoverage(exchangeID, symbol string) string {
	return fmt.Sprintf("%s:%s:funding_history_coverage:%s", prefix, exchangeID, symbol)
}

// FundingHistoryCoveragePattern matches the coverage keys of every contract.
func FundingHistoryCoveragePattern() string {
	return prefix + ":*:funding_history_coverage:*"
}

// FundingHistoryStatus returns the key under which market-data-collector keeps
// how far one venue's funding history has come. It expires: without one, no
// collector has reported lately.
//
//	gembo:<exchange>:funding_history_status
func FundingHistoryStatus(exchangeID string) string {
	return fmt.Sprintf("%s:%s:funding_history_status", prefix, exchangeID)
}

// FundingHistoryPubSub returns the Pub/Sub channel that names each contract of
// an exchange whose stored funding history changed. The payload is the symbol.
//
//	gembo:<exchange>:funding_history:updates
func FundingHistoryPubSub(exchangeID string) string {
	return fmt.Sprintf("%s:%s:funding_history:updates", prefix, exchangeID)
}

// Balance returns the key for a single balance by exchange and currency.
//
//	gembo:<exchange>:balance:<currency>
func Balance(exchangeID, currency string) string {
	return fmt.Sprintf("%s:%s:balance:%s", prefix, exchangeID, currency)
}

// UserBalance returns the key for what one credential of a user holds of one
// currency on an exchange.
//
//	gembo:users:<user_id>:<exchange>:balance:<credential_id>:<currency>
func UserBalance(userID, exchangeID, credentialID, currency string) string {
	return fmt.Sprintf("%s:users:%s:%s:balance:%s:%s", prefix, userID, exchangeID, credentialID, currency)
}

// Balances returns the set key that tracks all currencies with balances.
//
//	gembo:<exchange>:balances
func Balances(exchangeID string) string {
	return fmt.Sprintf("%s:%s:balances", prefix, exchangeID)
}

// UserBalances returns the set key that lists the UserBalance keys of a
// user+exchange.
//
//	gembo:users:<user_id>:<exchange>:balances
func UserBalances(userID, exchangeID string) string {
	return fmt.Sprintf("%s:users:%s:%s:balances", prefix, userID, exchangeID)
}

// BalancePubSub returns the Pub/Sub channel name for balance updates on an exchange.
//
//	gembo:<exchange>:balance:updates
func BalancePubSub(exchangeID string) string {
	return fmt.Sprintf("%s:%s:balance:updates", prefix, exchangeID)
}

// UserBalancePubSub returns the Pub/Sub channel for user-scoped balance updates.
//
//	gembo:users:<user_id>:<exchange>:balance:updates
func UserBalancePubSub(userID, exchangeID string) string {
	return fmt.Sprintf("%s:users:%s:%s:balance:updates", prefix, userID, exchangeID)
}

// ArbitragePairs returns the set key that tracks all arbitrage pair identifiers
// across all strategy types.
//
//	gembo:arbitrage:pairs
func ArbitragePairs() string {
	return fmt.Sprintf("%s:arbitrage:pairs", prefix)
}

// ArbitragePair returns the key for a single arbitrage opportunity.
// Exchange IDs are expected to be sorted alphabetically by the caller.
// The arbType is embedded in the pipe-delimited suffix so all arbitrage
// keys share the single namespace gembo:arbitrage:.
//
//	gembo:arbitrage:<symbol>|<type>|<exchangeA>|<exchangeB>
func ArbitragePair(arbType, symbol, exchangeA, exchangeB string) string {
	return fmt.Sprintf("%s:arbitrage:%s|%s|%s|%s", prefix, symbol, arbType, exchangeA, exchangeB)
}

// ArbitragePairPubSub returns the Pub/Sub channel of one pair's opportunities of
// one strategy (issue #250): every write of its row is published on it, and so is
// its removal. The exchanges are put in alphabetical order, as the key of the row
// has them, so that whoever names the pair in either order gets the same channel.
// There is no channel of all pairs: a reader of one pair does not decode the rest,
// and a reader of several subscribes to each.
//
//	gembo:arbitrage:updates:<type>:<symbol>:<exchangeA>:<exchangeB>
func ArbitragePairPubSub(arbType, symbol, exchangeA, exchangeB string) string {
	if exchangeB < exchangeA {
		exchangeA, exchangeB = exchangeB, exchangeA
	}
	return fmt.Sprintf("%s:arbitrage:updates:%s:%s:%s:%s", prefix, arbType, symbol, exchangeA, exchangeB)
}

// PositionPending returns the Pub/Sub channel for new position open requests.
//
//	gembo:positions:pending
func PositionPending() string {
	return fmt.Sprintf("%s:positions:pending", prefix)
}

// UserPositionPending returns user-scoped position open request channel.
//
//	gembo:users:<user_id>:positions:pending
func UserPositionPending(userID string) string {
	return fmt.Sprintf("%s:users:%s:positions:pending", prefix, userID)
}

// PositionClosing returns the Pub/Sub channel for position close requests.
//
//	gembo:positions:closing
func PositionClosing() string {
	return fmt.Sprintf("%s:positions:closing", prefix)
}

// UserPositionClosing returns user-scoped position close request channel.
//
//	gembo:users:<user_id>:positions:closing
func UserPositionClosing(userID string) string {
	return fmt.Sprintf("%s:users:%s:positions:closing", prefix, userID)
}

// UserPositionResize returns the user-scoped size change request channel. The
// payload is a domain.PositionSizeSignal.
//
//	gembo:users:<user_id>:positions:resize
func UserPositionResize(userID string) string {
	return fmt.Sprintf("%s:users:%s:positions:resize", prefix, userID)
}

// UserPositionResizePattern matches all user-scoped resize channels.
func UserPositionResizePattern() string {
	return fmt.Sprintf("%s:users:*:positions:resize", prefix)
}

// UserPositionMargin returns the user-scoped margin transfer request channel.
// The payload is a domain.PositionMarginSignal.
//
//	gembo:users:<user_id>:positions:margin
func UserPositionMargin(userID string) string {
	return fmt.Sprintf("%s:users:%s:positions:margin", prefix, userID)
}

// UserPositionMarginPattern matches all user-scoped margin channels.
func UserPositionMarginPattern() string {
	return fmt.Sprintf("%s:users:*:positions:margin", prefix)
}

// PositionUpdates returns the Pub/Sub channel for position state changes.
//
//	gembo:positions:updates
func PositionUpdates() string {
	return fmt.Sprintf("%s:positions:updates", prefix)
}

// UserPositionUpdates returns user-scoped position updates channel.
//
//	gembo:users:<user_id>:positions:updates
func UserPositionUpdates(userID string) string {
	return fmt.Sprintf("%s:users:%s:positions:updates", prefix, userID)
}

// UserPositionUpdatesPattern matches all user-scoped position update channels.
func UserPositionUpdatesPattern() string {
	return fmt.Sprintf("%s:users:*:positions:updates", prefix)
}

// PositionStatePubSub returns the Pub/Sub channel for exchange position state
// events published by the collector. Keyed per exchange so subscribers can
// filter by exchange.
//
//	gembo:<exchange>:position:updates
func PositionStatePubSub(exchangeID string) string {
	return fmt.Sprintf("%s:%s:position:updates", prefix, exchangeID)
}

// UserPositionStatePubSub returns user-scoped exchange position updates channel.
//
//	gembo:users:<user_id>:<exchange>:position:updates
func UserPositionStatePubSub(userID, exchangeID string) string {
	return fmt.Sprintf("%s:users:%s:%s:position:updates", prefix, userID, exchangeID)
}

// UserPositionPendingPattern matches all user-scoped pending channels.
func UserPositionPendingPattern() string {
	return fmt.Sprintf("%s:users:*:positions:pending", prefix)
}

// UserPositionClosingPattern matches all user-scoped closing channels.
func UserPositionClosingPattern() string {
	return fmt.Sprintf("%s:users:*:positions:closing", prefix)
}

// UserPositionStatePattern matches all user-scoped position state channels.
func UserPositionStatePattern() string {
	return fmt.Sprintf("%s:users:*:*:position:updates", prefix)
}

// UserPositionFeed returns the key under which account-data-collector keeps how
// recent one credential's position state is (issue #68). It is a plain key with
// an expiry, not a channel: a reader that finds none treats the feed as stale.
//
//	gembo:users:<user_id>:position:feed:<credential_id>
func UserPositionFeed(userID, credentialID string) string {
	return fmt.Sprintf("%s:users:%s:position:feed:%s", prefix, userID, credentialID)
}

// UserFundingPaymentPubSub returns user-scoped funding payment event channel.
//
//	gembo:users:<user_id>:<exchange>:funding:payments:updates
func UserFundingPaymentPubSub(userID, exchangeID string) string {
	return fmt.Sprintf("%s:users:%s:%s:funding:payments:updates", prefix, userID, exchangeID)
}

// UserFundingPaymentPattern matches all user-scoped funding payment channels.
func UserFundingPaymentPattern() string {
	return fmt.Sprintf("%s:users:*:*:funding:payments:updates", prefix)
}

// UserIDFromChannel extracts user_id from a user-scoped channel.
func UserIDFromChannel(channel string) string {
	parts := strings.Split(channel, ":")
	if len(parts) < 4 || parts[0] != prefix || parts[1] != "users" {
		return ""
	}
	return parts[2]
}

// PositionManagerListening is the channel position-manager subscribes to while it
// takes requests. Nothing is published to it: the api counts its subscribers.
//
//	gembo:position-manager:listening
func PositionManagerListening() string {
	return fmt.Sprintf("%s:position-manager:listening", prefix)
}

// UserPrefix is the prefix of what is kept for each user, such as balances and
// position feed heartbeats. They are not market data: a flush leaves them alone
// (issue #149).
const UserPrefix = prefix + ":users:"

// AuthPrefix is the prefix of the keys that hold what the API remembers about
// the tokens it issued. They are not market data: a flush leaves them alone, or
// every token that was logged out would work again (issue #112).
const AuthPrefix = prefix + ":auth:"

// RevokedToken returns the key that marks one token as ended before it expired.
// It lives until the token would have expired.
//
//	gembo:auth:revoked:<token_id>
func RevokedToken(tokenID string) string {
	return AuthPrefix + "revoked:" + tokenID
}

// TokensRevokedBefore returns the key that holds the second through which every
// token of a user was ended (issue #112), when the user logged out everywhere.
// It lives as long as a token does.
//
//	gembo:auth:revoked_before:<user_id>
func TokensRevokedBefore(userID string) string {
	return AuthPrefix + "revoked_before:" + userID
}

// AccountSnapshot returns the key for what was last read of one account at a
// venue: its wallets and addresses. It is under UserPrefix, which a flush keeps.
//
//	gembo:users:accounts:<account_id>:snapshot
func AccountSnapshot(accountID string) string {
	return fmt.Sprintf("%s:users:accounts:%s:snapshot", prefix, accountID)
}

// WantedCoins returns the key for the coins a user asked about moving, whose
// deposit addresses are read for a while (issue #382). It is under UserPrefix,
// which a flush keeps.
//
//	gembo:users:<user_id>:wanted_coins
func WantedCoins(userID string) string {
	return fmt.Sprintf("%s:users:%s:wanted_coins", prefix, userID)
}

// CoinNetworks returns the key for the networks a venue moves coins over.
//
//	gembo:<exchange>:coin_networks
func CoinNetworks(exchangeID string) string {
	return fmt.Sprintf("%s:%s:coin_networks", prefix, exchangeID)
}
