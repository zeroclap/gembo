package ccxtutil

import (
	"encoding/json"
	"math"
	"slices"
	"strconv"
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
//	aster    symbolType      0 is crypto, 1 is TradFi, and underlyingSubType must agree: a TradFi contract lists
//	                         STOCK, ETF or Commodities, a crypto one none of them (observed 2026-12-18, issue #243)
//	htx      create_date     before htxFirstTradFi is crypto; later or missing is unknown. NOT observed: HTX
//	                         could not be reached (issue #244), and its documentation names no category field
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
	case "aster":
		return asterAssetClass(info)
	case "htx":
		return htxAssetClass(info)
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

// asterAssetClass reads Aster's two fields together. underlyingType says COIN for
// every contract, stocks included, so it tells nothing. symbolType is 0 for 498
// contracts and 1 for 156 (each of which also lists STOCK, ETF or Commodities in
// underlyingSubType), and the two agreed on every contract but one: POLYMARKETUSD1
// is symbolType 0 with STOCK and pre-launch, and a contract on which they disagree
// is unknown. So is a symbolType that is neither 0 nor 1, or a list that is missing.
// A TradFi contract of a kind the list does not name (it would be symbolType 1
// without a marker) is unknown too, but a crypto one that is really something
// else cannot be told.
func asterAssetClass(info map[string]any) domain.AssetClass {
	kind, ok := infoInteger(info, "symbolType")
	if !ok {
		return domain.AssetClassUnknown
	}
	subtypes, ok := infoStrings(info, "underlyingSubType")
	if !ok {
		return domain.AssetClassUnknown
	}
	tradfi := slices.ContainsFunc(subtypes, func(s string) bool {
		switch strings.ToLower(s) {
		case "stock", "etf", "commodities":
			return true
		}
		return false
	})
	switch {
	case kind == 0 && !tradfi:
		return domain.AssetClassCrypto
	case kind == 1 && tradfi:
		return domain.AssetClassTradFi
	}
	return domain.AssetClassUnknown
}

// htxFirstTradFi is a date, as HTX writes one, from before HTX listed its first
// perpetual on a stock, an index or a commodity. Those were announced in February
// 2026, and the tokenised stocks they resemble did not exist before the end of
// June 2025.
const htxFirstTradFi = 20250601

// htxAssetClass goes by the day a contract was listed. HTX lists stocks and
// commodities beside coins, under tickers that are coins elsewhere, and nothing
// in its documented contract list tells them apart. Taking them all as crypto
// would pair a stock with a coin, so a contract listed since is unknown, and
// pairs with nothing, until the field that tells is found: HTX's markets
// integration test prints every field that could be it.
func htxAssetClass(info map[string]any) domain.AssetClass {
	listed, ok := infoInteger(info, "create_date")
	// A date written another way, such as a time in milliseconds, is not read.
	if !ok || listed < 20130101 || listed >= htxFirstTradFi {
		return domain.AssetClassUnknown
	}
	return domain.AssetClassCrypto
}

// infoInteger returns info[key] as a whole number and whether the key holds one.
// CCXT keeps a JSON number of a live reply as an int64 and a recording holds it
// as a float64; a number the venue wrote as text is read too.
func infoInteger(info map[string]any, key string) (int64, bool) {
	switch v := info[key].(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case float64:
		if v != math.Trunc(v) {
			return 0, false
		}
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// infoStrings returns info[key] as a list of strings and whether the key holds
// one. An empty list is a real value.
func infoStrings(info map[string]any, key string) ([]string, bool) {
	switch v := info[key].(type) {
	case []string:
		return v, true
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			s, ok := e.(string)
			if !ok {
				return nil, false
			}
			out = append(out, strings.TrimSpace(s))
		}
		return out, true
	}
	return nil, false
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
