package ccxtutil

// SettleAssetOf is the asset the venue's linear perpetuals that Gembo collects
// are quoted and settled in: USDT, except on Hyperliquid, which lists only USDC
// ones (issue #246). Contracts are paired by symbol, so a contract settled in
// another asset pairs with none of the USDT venues'.
func SettleAssetOf(exchangeID string) string {
	if exchangeID == "hyperliquid" {
		return "USDC"
	}
	return "USDT"
}

// PerpetualSymbol is the unified symbol of base's linear perpetual on a venue.
func PerpetualSymbol(exchangeID, base string) string {
	asset := SettleAssetOf(exchangeID)
	return base + "/" + asset + ":" + asset
}
