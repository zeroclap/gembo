package ccxtutil

import (
	"strings"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
)

// AssetClassOf reads the asset class of a market from the venue's own contract
// metadata (CCXT keeps it in Market.Info). It returns domain.AssetClassUnknown
// for a venue it has no rule for and for any value it does not recognise, so a
// venue that adds a category is excluded from pairing until someone maps it.
//
// The fields and values are exchange behaviour, observed on 2026-12-01 on the
// public REST endpoints of each venue (issue #29), not documented guarantees:
//
//	bybit    symbolType      "" and innovation are crypto; stock, ETF, commodity, forex are TradFi
//	binance  underlyingType  COIN, INDEX crypto; EQUITY, HK_EQUITY, KR_EQUITY, CN_EQUITY, TW_EQUITY, COMMODITY, FX TradFi;
//	                         PREMARKET is split by contractType (PERPETUAL crypto, TRADIFI_PERPETUAL TradFi)
//	okx      instCategory    1 crypto; 3 (stocks) and 4 (commodities) TradFi; the meaning of 3 and 4 is inferred
//	                         from the instruments that carry them, not from OKX documentation
//	gate     contract_type   "" is crypto; stocks, indices, metals, commodities, forex are TradFi
//	kucoin   assetClass      CRYPTO is crypto; STOCK, METAL, COMMODITY are TradFi (observed 2026-12-18, issue #242)
//
// Bybit and Gate mark crypto with an empty string, so a field that is absent
// is unknown, not crypto: the two cases are told apart by whether the key is
// present in Info.
func AssetClassOf(exchangeID string, m ccxt.MarketInterface) domain.AssetClass {
	info, ok := m.Info.(map[string]any)
	if !ok {
		return domain.AssetClassUnknown
	}
	switch exchangeID {
	case "bybit":
		return bybitAssetClass(info)
	case "binance":
		return binanceAssetClass(info)
	case "okx":
		return okxAssetClass(info)
	case "gate":
		return gateAssetClass(info)
	case "kucoin":
		return kucoinAssetClass(info)
	default:
		return domain.AssetClassUnknown
	}
}

func bybitAssetClass(info map[string]any) domain.AssetClass {
	v, ok := infoString(info, "symbolType")
	if !ok {
		return domain.AssetClassUnknown
	}
	switch v {
	case "", "innovation":
		return domain.AssetClassCrypto
	case "stock", "etf", "commodity", "forex":
		return domain.AssetClassTradFi
	}
	return domain.AssetClassUnknown
}

func binanceAssetClass(info map[string]any) domain.AssetClass {
	v, ok := infoString(info, "underlyingType")
	if !ok {
		return domain.AssetClassUnknown
	}
	switch v {
	case "coin", "index":
		return domain.AssetClassCrypto
	case "equity", "hk_equity", "kr_equity", "cn_equity", "tw_equity", "commodity", "fx":
		return domain.AssetClassTradFi
	case "premarket":
		// A pre-market contract can list either kind of asset; contractType
		// says which.
		switch ct, _ := infoString(info, "contractType"); ct {
		case "perpetual":
			return domain.AssetClassCrypto
		case "tradifi_perpetual":
			return domain.AssetClassTradFi
		}
	}
	return domain.AssetClassUnknown
}

func okxAssetClass(info map[string]any) domain.AssetClass {
	// "category" is not used: it reads "1" even for the ON stock.
	v, ok := infoString(info, "instCategory")
	if !ok {
		return domain.AssetClassUnknown
	}
	switch v {
	case "1":
		return domain.AssetClassCrypto
	case "3", "4":
		return domain.AssetClassTradFi
	}
	return domain.AssetClassUnknown
}

func gateAssetClass(info map[string]any) domain.AssetClass {
	v, ok := infoString(info, "contract_type")
	if !ok {
		return domain.AssetClassUnknown
	}
	switch v {
	case "":
		return domain.AssetClassCrypto
	case "stocks", "indices", "metals", "commodities", "forex":
		return domain.AssetClassTradFi
	}
	return domain.AssetClassUnknown
}

func kucoinAssetClass(info map[string]any) domain.AssetClass {
	v, ok := infoString(info, "assetClass")
	if !ok {
		return domain.AssetClassUnknown
	}
	switch v {
	case "crypto":
		return domain.AssetClassCrypto
	case "stock", "metal", "commodity":
		return domain.AssetClassTradFi
	}
	return domain.AssetClassUnknown
}

// infoString returns info[key] lower-cased and whether the key holds a string.
// A missing key and a non-string value both report false, which callers must
// treat as unknown: an empty string is a real value on Bybit and Gate.
func infoString(info map[string]any, key string) (string, bool) {
	s, ok := info[key].(string)
	if !ok {
		return "", false
	}
	return strings.ToLower(strings.TrimSpace(s)), true
}
