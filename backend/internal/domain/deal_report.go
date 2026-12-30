package domain

import "github.com/shopspring/decimal"

// The report over many deals (issue #212), as GET /v1/deals/report serves it;
// internal/pkg/dealreport has the rules.

// DealReportBy is what a report groups deals by.
type DealReportBy string

// The dimensions of a report.
const (
	DealsByVenue       DealReportBy = "venue"
	DealsByStrategy    DealReportBy = "strategy"
	DealsByCloseReason DealReportBy = "close_reason"
	DealsByActor       DealReportBy = "actor"
	DealsByAPRBand     DealReportBy = "apr_band"
	DealsByTopUSDBand  DealReportBy = "top_usd_band"
)

// DealReportDimensions are the dimensions a report can group by.
var DealReportDimensions = []DealReportBy{
	DealsByVenue, DealsByStrategy, DealsByCloseReason, DealsByActor, DealsByAPRBand, DealsByTopUSDBand,
}

// DealReport adds up deals, by the UTC days they were created in.
type DealReport struct {
	From     string        `json:"from,omitempty"` // first UTC day, inclusive
	To       string        `json:"to,omitempty"`   // last UTC day, inclusive
	By       DealReportBy  `json:"by"`
	Strategy ArbitrageType `json:"strategy,omitempty"`
	// Total is every deal once; a deal can be in several groups of a venue.
	Total  DealReportGroup   `json:"total"`
	Groups []DealReportGroup `json:"groups"`
	// LeftOut names each deal that is not in the edge figures, and why.
	LeftOut []DealLeftOut `json:"left_out"`
	// Rules lists each deal that ran by rules, with what they did.
	Rules []DealReportRules `json:"rules"`
}

// DealReportRules is one deal that ran by rules.
type DealReportRules struct {
	DealID     string `json:"deal_id"`
	PositionID string `json:"position_id,omitempty"`
	TraceRules
	// Gaps says why a figure that is null is not known.
	Gaps []string `json:"gaps"`
}

// DealReportGroup is the figures of the deals with one value of the dimension.
type DealReportGroup struct {
	Key   string `json:"key"`
	Deals int    `json:"deals"`
	// Closed counts the deals whose position is closed, and Complete those that
	// ended with a complete stored P&L.
	Closed   int               `json:"closed"`
	Complete int               `json:"complete"`
	Money    []DealReportMoney `json:"money"` // one per settle currency
	// EdgeDeals is how many have an edge captured, and EdgeMedian their median,
	// as a ratio.
	EdgeDeals  int                  `json:"edge_deals"`
	EdgeMedian decimal.NullDecimal  `json:"edge_median"`
	Slippage   []DealReportSlippage `json:"slippage"` // per venue
	HoldDeals  int                  `json:"hold_deals"`
	HoldP50    *int64               `json:"hold_p50_secs"`
	// CloseReasons counts the deals that ended, by why.
	CloseReasons []DealReportCount `json:"close_reasons"`
	// The median of the exit quality and of the offer drift, in percentage
	// points, and how many deals have each.
	ExitQualityDeals     int                 `json:"exit_quality_deals"`
	ExitQualityMedianPct decimal.NullDecimal `json:"exit_quality_median_pct"`
	NetAPRDriftDeals     int                 `json:"net_apr_drift_deals"`
	NetAPRDriftMedian    decimal.NullDecimal `json:"net_apr_drift_median"`
	NetSpreadDriftDeals  int                 `json:"net_spread_drift_deals"`
	NetSpreadDriftMedian decimal.NullDecimal `json:"net_spread_drift_median"`
}

// DealReportMoney is the amounts of a group in one settle currency.
type DealReportMoney struct {
	Currency string `json:"currency"`
	// RealizedNet adds up the deals that ended with a complete P&L.
	RealizedDeals int             `json:"realized_deals"`
	RealizedNet   decimal.Decimal `json:"realized_net"`
	// ExpectedNet and ComparedNet are what the offers promised and what was
	// realized over the same deals: those closed, complete and with an expected
	// net.
	ComparedDeals int             `json:"compared_deals"`
	ExpectedNet   decimal.Decimal `json:"expected_net"`
	ComparedNet   decimal.Decimal `json:"compared_net"`
	// EdgeWeighted is net over expected net, as a ratio, over the deals with an
	// edge captured: those expected above zero.
	EdgeWeighted decimal.NullDecimal `json:"edge_weighted"`
	// Funding compares, over funding deals closed with a complete P&L, what the
	// offer's rates would have paid with what was paid.
	FundingDeals    int             `json:"funding_deals"`
	FundingExpected decimal.Decimal `json:"funding_expected"`
	FundingPaid     decimal.Decimal `json:"funding_paid"`
	// Baseline is the same against what the pair had paid in the 7 days before
	// the offer, over the deals whose offer holds that.
	BaselineDeals    int             `json:"baseline_deals"`
	BaselineExpected decimal.Decimal `json:"baseline_expected"`
	BaselinePaid     decimal.Decimal `json:"baseline_paid"`
}

// DealReportSlippage is the entry slippage of the legs on one venue, in basis
// points against the offer's quotes; positive is worse.
type DealReportSlippage struct {
	Venue string          `json:"venue"`
	Legs  int             `json:"legs"`
	P50Bp decimal.Decimal `json:"p50_bp"`
	P90Bp decimal.Decimal `json:"p90_bp"`
}

// DealReportCount is how many deals ended for one reason.
type DealReportCount struct {
	Reason string `json:"reason"`
	Deals  int    `json:"deals"`
}

// DealLeftOut names a deal that is not in the edge figures, and why.
type DealLeftOut struct {
	DealID     string `json:"deal_id"`
	PositionID string `json:"position_id,omitempty"`
	Reason     string `json:"reason"` // one of the NoEdge constants
	Detail     string `json:"detail"`
}
