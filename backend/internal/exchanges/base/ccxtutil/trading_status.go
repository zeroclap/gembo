package ccxtutil

import (
	"slices"
	"strconv"
	"strings"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
)

// TradingStatusOf reads whether a contract is an ordinary trading one from the
// venue's own contract metadata (CCXT keeps it in Market.Info), and returns the
// venue's own status value alongside for logs. It does not use CCXT's Active
// flag: CCXT sets that from the trading status alone, so it is true for a
// pre-market contract on Binance, Gate and OKX (issue #50).
//
// A contract is TradingStatusNotTrading when its status says so, whatever else
// it carries; TradingStatusPreMarket when it trades but the venue marks it
// pre-market or pre-launch; TradingStatusTrading when it does neither. A venue
// it has no rule for, a field that is missing, and a value it does not
// recognise give domain.TradingStatusUnknown, so a venue that adds a state is
// excluded from opportunities until someone maps it.
//
// The fields and values are exchange behaviour, observed on 2026-12-01 on the
// public REST endpoints of each venue (issue #50), not documented guarantees:
//
//	bybit    status          Trading; PreLaunch (pre-market); Delivering and Closed (not trading).
//	                         isPreListing true marks a pre-market contract that is already Trading.
//	binance  status          TRADING; PENDING_TRADING, PRE_DELIVERING, DELIVERING, DELIVERED,
//	                         PRE_SETTLE, SETTLING, CLOSE (not trading).
//	                         underlyingType PREMARKET marks a pre-market contract, whose status is TRADING.
//	gate     status          trading; prelaunch (pre-market); delisting, delisted, circuit_breaker (not trading).
//	                         in_delisting true marks a delisting contract that is still "trading";
//	                         is_pre_market true marks a pre-market contract, whose status is "trading".
//	okx      state           live; preopen, suspend, test (not trading).
//	                         ruleType pre_market marks a pre-market contract, whose state is "live";
//	                         normal marks an ordinary one.
//	kucoin   status          Open; Init, BeingSettled, Settled, Paused, Closed, CancelOnly (not trading).
//	                         marketStage PRE_MARKET marks a pre-market contract, whose status is Open;
//	                         NORMAL marks an ordinary one (issue #242).
//	aster    status          TRADING; PENDING_TRADING, PRE_SETTLE, SETTLING, CLOSE (not trading).
//	                         "pre-launch" among underlyingSubType marks a pre-market contract, whose status
//	                         is TRADING; the list is there on every contract, and empty on most (issue #243).
//	htx     contract_status  1; 0 and 2 to 9 (not trading): delisting, pending listing, suspension, suspending
//	                         of listing, in settlement, delivering, settlement completed, delivered,
//	                         suspending of trade (documented; 1 and 3 observed 2026-12-27, issue #244).
//	                         HTX states no pre-market field: a contract whose funding rate it has fixed
//	                         (funding_rate_floor at least funding_rate_cap, which the adapter adds from
//	                         swap_query_elements) is taken as one.
//	hyperliquid  isDelisted   true (not trading); sent only when true. The venue states no status and no
//	                         pre-market marker that is read here, so a contract of its list that is not marked
//	                         delisted is trading (observed 2026-12-27: 58 of 235 delisted, issue #246)
//	bitget   symbolStatus    normal; listed, maintain, limit_open, limit_close, off, offline, restrictedAPI
//	                         (not trading). Its contract list marks no pre-market contract: one whose index
//	                         has no source outside Bitget (IndexExchangesField, which the adapter adds from
//	                         index-components) is taken as one (observed 2026-12-28, issue #247).
//	whitebit tradesEnabled   true with delistedAt null is trading; delistedAt set (an announced delisting, during
//	         and delistedAt  which the contract stays tradeable) or tradesEnabled false (not trading). No field
//	                         and no product marks a pre-market contract (observed 2026-12-29, issue #337)
//
// The pre-market marker is required on a trading contract: when the field is
// missing the contract cannot be told from a pre-market one, so it is unknown.
// Hyperliquid and WhiteBIT, which state no marker at all, are the exceptions.
//
// What was seen on 2026-12-01: Bybit Trading and PreLaunch; Binance TRADING,
// SETTLING and PENDING_TRADING; Gate "trading" with in_delisting false; OKX
// live; KuCoin (2026-12-18) Open with marketStage NORMAL and PRE_MARKET; Aster
// (2026-12-18) TRADING with and without pre-launch, SETTLING and PENDING_TRADING
// (the documented statuses; its underlyingSubType is not documented). The other
// values above come from the venues' API documentation, as all of Bitget's do,
// and the markets integration tests report any value outside these lists.
func TradingStatusOf(exchangeID string, m ccxt.MarketInterface) (domain.TradingStatus, string) {
	info, ok := m.Info.(map[string]any)
	if !ok {
		return domain.TradingStatusUnknown, ""
	}
	switch exchangeID {
	case "bybit":
		return bybitTradingStatus(info)
	case "binance":
		return binanceTradingStatus(info)
	case "okx":
		return okxTradingStatus(info)
	case "gate":
		return gateTradingStatus(info)
	case "kucoin":
		return kucoinTradingStatus(info)
	case "aster":
		return asterTradingStatus(info)
	case "htx":
		return htxTradingStatus(info)
	case "hyperliquid":
		return hyperliquidTradingStatus(info)
	case "bitget":
		return bitgetTradingStatus(info)
	case "whitebit":
		return whitebitTradingStatus(info)
	default:
		return domain.TradingStatusUnknown, ""
	}
}

// statusValues are the values, lower-cased, that a venue's status field takes,
// grouped by what Gembo does with them.
type statusValues struct {
	trading    []string // the contract trades; the pre-market marker decides the rest
	preMarket  []string // the status itself says pre-market or pre-launch
	notTrading []string
}

// read reports what a status field says: TradingStatusTrading means the contract
// trades and the caller must still look at the pre-market marker. It returns the
// field's value as the venue sent it, and TradingStatusUnknown for a missing
// field or a value in none of the groups.
func (v statusValues) read(info map[string]any, key string) (domain.TradingStatus, string) {
	native, ok := infoRaw(info, key)
	if !ok {
		return domain.TradingStatusUnknown, ""
	}
	switch s := strings.ToLower(native); {
	case slices.Contains(v.trading, s):
		return domain.TradingStatusTrading, native
	case slices.Contains(v.preMarket, s):
		return domain.TradingStatusPreMarket, native
	case slices.Contains(v.notTrading, s):
		return domain.TradingStatusNotTrading, native
	}
	return domain.TradingStatusUnknown, native
}

var (
	bybitStatuses = statusValues{
		trading:    []string{"trading"},
		preMarket:  []string{"prelaunch"},
		notTrading: []string{"delivering", "closed"},
	}
	binanceStatuses = statusValues{
		trading: []string{"trading"},
		notTrading: []string{
			"pending_trading", "pre_delivering", "delivering", "delivered",
			"pre_settle", "settling", "close",
		},
	}
	gateStatuses = statusValues{
		trading:    []string{"trading"},
		preMarket:  []string{"prelaunch"},
		notTrading: []string{"delisting", "delisted", "circuit_breaker"},
	}
	bitgetStatuses = statusValues{
		trading:    []string{"normal"},
		notTrading: []string{"listed", "maintain", "limit_open", "limit_close", "off", "offline", "restrictedapi"},
	}
	asterStatuses = statusValues{
		trading:    []string{"trading"},
		notTrading: []string{"pending_trading", "pre_settle", "settling", "close"},
	}
	kucoinStatuses = statusValues{
		trading:    []string{"open"},
		notTrading: []string{"init", "beingsettled", "settled", "paused", "closed", "cancelonly"},
	}
	okxStatuses = statusValues{
		trading:    []string{"live"},
		notTrading: []string{"preopen", "suspend", "test"},
	}
)

func bybitTradingStatus(info map[string]any) (domain.TradingStatus, string) {
	st, native := bybitStatuses.read(info, "status")
	if st != domain.TradingStatusTrading {
		return st, native
	}
	pre, ok := infoBool(info, "isPreListing")
	return preMarketFlag(pre, ok), native
}

func binanceTradingStatus(info map[string]any) (domain.TradingStatus, string) {
	st, native := binanceStatuses.read(info, "status")
	if st != domain.TradingStatusTrading {
		return st, native
	}
	underlying, ok := infoString(info, "underlyingType")
	return preMarketFlag(underlying == "premarket", ok), native
}

func gateTradingStatus(info map[string]any) (domain.TradingStatus, string) {
	st, native := gateStatuses.read(info, "status")
	if st != domain.TradingStatusTrading {
		return st, native
	}
	// A contract in delisting keeps the status "trading" and takes only
	// orders that reduce a position.
	delisting, ok := infoBool(info, "in_delisting")
	if !ok {
		return domain.TradingStatusUnknown, native
	}
	if delisting {
		return domain.TradingStatusNotTrading, native
	}
	pre, ok := infoBool(info, "is_pre_market")
	return preMarketFlag(pre, ok), native
}

func okxTradingStatus(info map[string]any) (domain.TradingStatus, string) {
	st, native := okxStatuses.read(info, "state")
	if st != domain.TradingStatusTrading {
		return st, native
	}
	// Unlike the other venues, OKX names both kinds, so a value other than the
	// two it has is unknown rather than ordinary.
	switch rule, _ := infoString(info, "ruleType"); rule {
	case "normal":
		return domain.TradingStatusTrading, native
	case "pre_market":
		return domain.TradingStatusPreMarket, native
	}
	return domain.TradingStatusUnknown, native
}

func kucoinTradingStatus(info map[string]any) (domain.TradingStatus, string) {
	st, native := kucoinStatuses.read(info, "status")
	if st != domain.TradingStatusTrading {
		return st, native
	}
	// Like OKX, KuCoin names both kinds.
	switch stage, _ := infoString(info, "marketStage"); stage {
	case "normal":
		return domain.TradingStatusTrading, native
	case "pre_market":
		return domain.TradingStatusPreMarket, native
	}
	return domain.TradingStatusUnknown, native
}

func asterTradingStatus(info map[string]any) (domain.TradingStatus, string) {
	st, native := asterStatuses.read(info, "status")
	if st != domain.TradingStatusTrading {
		return st, native
	}
	// The marker is a tag among others. A contract that lists none is ordinary,
	// and one whose list is missing cannot be told from a pre-market one.
	tags, ok := infoStrings(info, "underlyingSubType")
	preMarket := slices.ContainsFunc(tags, func(tag string) bool { return strings.EqualFold(tag, "pre-launch") })
	return preMarketFlag(preMarket, ok), native
}

// htxTradingStatus reads the contract's status and, since HTX marks no
// pre-market contract, the bounds of its funding rate. Where there is no market
// behind a contract yet (a company before its IPO), HTX holds the rate at one
// value. On 2026-12-27 five of 440 contracts were held so: the five that some
// other venue listed as pre-market, and no other (issue #244).
func htxTradingStatus(info map[string]any) (domain.TradingStatus, string) {
	status, ok := infoInteger(info, "contract_status")
	if !ok {
		return domain.TradingStatusUnknown, ""
	}
	native := strconv.FormatInt(status, 10)
	switch {
	case status == 1:
		floor, floorErr := decimalFromAny(info["funding_rate_floor"])
		ceiling, ceilingErr := decimalFromAny(info["funding_rate_cap"])
		known := floorErr == nil && ceilingErr == nil
		return preMarketFlag(known && floor.GreaterThanOrEqual(ceiling), known), native
	case status >= 0 && status <= 9:
		return domain.TradingStatusNotTrading, native
	}
	return domain.TradingStatusUnknown, native
}

// hyperliquidTradingStatus reads isDelisted, which the venue sends on a delisted
// contract only. A contract that does not carry it is listed, provided it is an
// entry of the venue's list at all, which every one states a size precision in.
func hyperliquidTradingStatus(info map[string]any) (domain.TradingStatus, string) {
	if _, present := info["isDelisted"]; present {
		delisted, ok := infoBool(info, "isDelisted")
		if !ok {
			return domain.TradingStatusUnknown, ""
		}
		if delisted {
			return domain.TradingStatusNotTrading, "isDelisted"
		}
	}
	if _, ok := infoInteger(info, "szDecimals"); !ok {
		return domain.TradingStatusUnknown, ""
	}
	return domain.TradingStatusTrading, ""
}

// IndexExchangesField is where the Bitget adapter puts, in a contract's raw
// reply, the exchanges of its index components (internal/exchanges/bitget).
const IndexExchangesField = "indexExchanges"

// bitgetTradingStatus reads the contract's status and, since Bitget marks no
// pre-market contract, the sources of its index. With no market outside Bitget
// behind a contract (a company before its IPO), the index is Bitget's own,
// "BITGET_CROSS" or its own futures; "BITGET", its spot market, is a market.
// On 2026-12-28 six of 927 contracts had no other source: OpenAI, Moonshot AI,
// Oura, Polymarket and two GPU rental price indices (issue #247).
func bitgetTradingStatus(info map[string]any) (domain.TradingStatus, string) {
	st, native := bitgetStatuses.read(info, "symbolStatus")
	if st != domain.TradingStatusTrading {
		return st, native
	}
	sources, ok := infoStrings(info, IndexExchangesField)
	own := !slices.ContainsFunc(sources, func(s string) bool { return !strings.HasPrefix(s, "BITGET_") })
	return preMarketFlag(own, ok && len(sources) > 0), native
}

// whitebitTradingStatus reads tradesEnabled and delistedAt, which every row of
// WhiteBIT's market list holds. An announced delisting sets delistedAt while the
// contract stays listed and tradeable, so it is taken as not trading from then
// on. WhiteBIT marks no pre-market contract. The status it returns is the field
// that decided.
func whitebitTradingStatus(info map[string]any) (domain.TradingStatus, string) {
	enabled, ok := infoBool(info, "tradesEnabled")
	delisted, present := info["delistedAt"]
	switch {
	case !ok || !present:
		return domain.TradingStatusUnknown, ""
	case delisted != nil:
		return domain.TradingStatusNotTrading, "delistedAt"
	case !enabled:
		return domain.TradingStatusNotTrading, "tradesEnabled false"
	}
	return domain.TradingStatusTrading, "tradesEnabled"
}

// preMarketFlag turns a venue's pre-market marker into the status of a contract
// that trades. A missing marker is unknown, not "not pre-market".
func preMarketFlag(preMarket, present bool) domain.TradingStatus {
	switch {
	case !present:
		return domain.TradingStatusUnknown
	case preMarket:
		return domain.TradingStatusPreMarket
	default:
		return domain.TradingStatusTrading
	}
}

// infoRaw returns info[key] trimmed, as the venue sent it, and whether the key
// holds a string.
func infoRaw(info map[string]any, key string) (string, bool) {
	s, ok := info[key].(string)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(s), true
}

// infoBool returns info[key] and whether the key holds a bool. A missing key and
// a value of another type both report false, which callers must treat as
// unknown rather than as "not set".
func infoBool(info map[string]any, key string) (value, ok bool) {
	value, ok = info[key].(bool)
	return value, ok
}
