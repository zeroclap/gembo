package ccxtutil

import "github.com/zeroclap/gembo/internal/domain"

// SettleAssetOf is the asset the venue's linear perpetuals that Gembo collects
// are margined and settled in: USDT, except on Hyperliquid, which lists USDC
// ones (issue #246). It is not always the asset their symbol names, which is
// what they are priced in (see SharedSymbol).
func SettleAssetOf(exchangeID string) string {
	if asset, ok := domain.VenueSettleAsset(exchangeID); ok {
		return asset
	}
	return "USDT"
}

// PerpetualSymbol is the symbol Gembo gives base's linear perpetual on a venue:
// BASE/USDT:USDT, also on Hyperliquid, but for the contracts it prices in USDC.
func PerpetualSymbol(exchangeID, base string) string {
	asset := "USDT"
	if exchangeID == hyperliquid && hyperliquidUSDCPriced[base] {
		asset = "USDC"
	}
	return base + "/" + asset + ":" + asset
}
