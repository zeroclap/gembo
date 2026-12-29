package domain

// VenueSettleAsset is the coin that every perpetual Gembo collects on a venue is
// margined and settled in, for a venue whose symbols need not name it.
// Hyperliquid's are settled in USDC whatever they are priced in, and Gembo names
// most of them after the price, USDT (issue #339). ok is false for every other
// venue: its symbol names the coin.
func VenueSettleAsset(exchangeID string) (asset string, ok bool) {
	if exchangeID == "hyperliquid" {
		return "USDC", true
	}
	return "", false
}

// Linear reports whether the contract is sized in its base asset and pays in
// money: it settles in what it is quoted in, or in its venue's own settle coin
// (VenueSettleAsset), which counts one for one with the quote.
func (m Market) Linear() bool {
	if m.SettleAsset == m.QuoteAsset {
		return true
	}
	asset, own := VenueSettleAsset(m.ExchangeID)
	return own && m.SettleAsset == asset
}
