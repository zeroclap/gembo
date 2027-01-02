package api

// The CLI reads this API's replies into types of its own, in
// cli/internal/gembocli/wire.go, and not into internal/domain's (issue #114).
// The two are checked against each other here: the compiler cannot, because the
// backend must not import the CLI and the CLI must not import the backend. This
// holds the part of the contract that no command run covers: a JSON name, a
// type or a status value that the backend changes and that a command reads only
// on a path the real handlers do not exercise in a test, such as the P&L
// commands.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marketapi"
	"github.com/zeroclap/gembo/internal/pkg/moveplan"
	"github.com/zeroclap/gembo/internal/pkg/networks"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/rebalance"
	"github.com/zeroclap/gembo/internal/pkg/transferguard"
	"github.com/zeroclap/gembo/internal/pkg/venueaccounts"
	"github.com/zeroclap/gembo/internal/service/adminapi"
)

// wireTypes pairs each struct of wire.go with the domain type the API writes it
// from. A struct that is not here fails the test, so that a new wire type
// cannot be added without saying what it is read from.
var wireTypes = map[string]reflect.Type{
	"KeyCheck":          reflect.TypeFor[domain.KeyCheck](),
	"TradingPause":      reflect.TypeFor[tradingPauseView](),
	"VenueAccount":      reflect.TypeFor[venueAccountView](),
	"AccountCredential": reflect.TypeFor[accountCredentialView](),
	"VenueKey":          reflect.TypeFor[venueKeyView](),
	"Capability":        reflect.TypeFor[venueaccounts.Capability](),
	"Wallets":           reflect.TypeFor[walletsView](),
	"AccountWallets":    reflect.TypeFor[accountWalletsView](),
	"Wallet":            reflect.TypeFor[domain.Wallet](),
	"WalletView":        reflect.TypeFor[walletView](),
	"WalletAmount":      reflect.TypeFor[domain.WalletAmount](),
	"CoinTotal":         reflect.TypeFor[coinTotalView](),
	"ActivityList":      reflect.TypeFor[activityView](),
	"Activity":          reflect.TypeFor[domain.Activity](),
	"ActivityEnd":       reflect.TypeFor[domain.ActivityEnd](),
	"ActivityGap":       reflect.TypeFor[domain.ActivityGap](),
	"TradingDay":        reflect.TypeFor[domain.TradingDay](),
	"Movement":          reflect.TypeFor[domain.Movement](),
	// Planning and following moves made by hand, and the rebalance (issue #382).
	"TransferEnd":       reflect.TypeFor[domain.TransferEnd](),
	"TransferStep":      reflect.TypeFor[domain.TransferStep](),
	"Transfer":          reflect.TypeFor[domain.Transfer](),
	"TransferView":      reflect.TypeFor[transferView](),
	"PlanEnd":           reflect.TypeFor[moveplan.End](),
	"AccountAfter":      reflect.TypeFor[moveplan.AccountAfter](),
	"Plan":              reflect.TypeFor[moveplan.Plan](),
	"RebalanceSettings": reflect.TypeFor[domain.RebalanceSettings](),
	"RebalanceVenue":    reflect.TypeFor[rebalance.Venue](),
	"Report":            reflect.TypeFor[rebalance.Report](),
	"RebalanceEnd":      reflect.TypeFor[rebalance.End](),
	"Move":              reflect.TypeFor[rebalance.Move](),
	"SuggestedMove":     reflect.TypeFor[suggestedMoveView](),
	"RebalanceReport":   reflect.TypeFor[rebalanceReportView](),
	// Moves Gembo sends (issue #384).
	"Send":         reflect.TypeFor[domain.Send](),
	"MoveCall":     reflect.TypeFor[moveCallView](),
	"MovePlan":     reflect.TypeFor[movePlanView](),
	"MoveCaps":     reflect.TypeFor[capsView](),
	"TransferCaps": reflect.TypeFor[config.TransferCaps](),
	"MoveUsage":    reflect.TypeFor[transferguard.Usage](),
	"MoveSending":  reflect.TypeFor[sendingView](),
	"UserLimits":   reflect.TypeFor[domain.TransferLimits](),
	"CoinLimit":    reflect.TypeFor[coinLimitView](),
	"MoveLimits":   reflect.TypeFor[moveLimitsView](),
	"TransferKey":  reflect.TypeFor[transferKeyView](),

	"Networks":         reflect.TypeFor[networksView](),
	"Route":            reflect.TypeFor[networks.Route](),
	"VenueNetworks":    reflect.TypeFor[venueNetworksView](),
	"CoinNetwork":      reflect.TypeFor[domain.CoinNetwork](),
	"VenueNetwork":     reflect.TypeFor[networkView](),
	"AccountAddresses": reflect.TypeFor[accountAddressesView](),
	"DepositAddress":   reflect.TypeFor[domain.DepositAddress](),
	"AddressView":      reflect.TypeFor[addressView](),
	"MovedEntry":       reflect.TypeFor[domain.MovedEntry](),
	"Position":         reflect.TypeFor[domain.Position](),
	"PositionView":     reflect.TypeFor[positionView](),
	"LegRisk":          reflect.TypeFor[domain.LegRisk](),
	"LegLiquidation":   reflect.TypeFor[domain.LegLiquidation](),
	"Offer":            reflect.TypeFor[domain.Offer](),
	"Actor":            reflect.TypeFor[domain.Actor](),
	"Deal":             reflect.TypeFor[domain.Deal](),
	"DealEvent":        reflect.TypeFor[domain.DealEvent](),
	"DealTrace":        reflect.TypeFor[domain.DealTrace](),
	"TraceGap":         reflect.TypeFor[domain.TraceGap](),
	"OfferDrift":       reflect.TypeFor[domain.OfferDrift](),
	"DealBounds":       reflect.TypeFor[domain.DealBounds](),
	"TraceOffer":       reflect.TypeFor[domain.TraceOffer](),
	"StepEvent":        reflect.TypeFor[domain.StepEvent](),
	"NotSentEvent":     reflect.TypeFor[domain.NotSentEvent](),
	"TraceLeg":         reflect.TypeFor[domain.TraceLeg](),
	"TraceEntry":       reflect.TypeFor[domain.TraceEntry](),
	"MarginEvent":      reflect.TypeFor[domain.MarginEvent](),
	"MarginFigures":    reflect.TypeFor[domain.MarginFigures](),
	"MarginPreview":    reflect.TypeFor[domain.MarginPreview](),
	"MarginTransfer":   reflect.TypeFor[domain.MarginTransfer](),
	// Automatic margin top-up (issue #377).
	"MarginTopUpSettings": reflect.TypeFor[domain.MarginTopUpSettings](),
	"MarginTopUpLeg":      reflect.TypeFor[domain.MarginTopUpLeg](),
	// Closing a pair before a leg is liquidated (issue #379).
	"MarginCloseSettings": reflect.TypeFor[domain.MarginCloseSettings](),
	"SizeEvent":           reflect.TypeFor[domain.SizeEvent](),
	"RebalancedEvent":     reflect.TypeFor[domain.RebalancedEvent](),
	"TraceFeedHold":       reflect.TypeFor[domain.TraceFeedHold](),
	"TraceHeld":           reflect.TypeFor[domain.TraceHeld](),
	"TraceFunding":        reflect.TypeFor[domain.TraceFunding](),
	"ExitTrigger":         reflect.TypeFor[domain.ExitTrigger](),
	"TraceExit":           reflect.TypeFor[domain.TraceExit](),
	"DealNoEdge":          reflect.TypeFor[domain.DealNoEdge](),
	"TraceResult":         reflect.TypeFor[domain.TraceResult](),
	"TraceOrder":          reflect.TypeFor[domain.TraceOrder](),
	"DealSummary":         reflect.TypeFor[domain.DealSummary](),
	"DealReport":          reflect.TypeFor[domain.DealReport](),
	"DealReportGroup":     reflect.TypeFor[domain.DealReportGroup](),
	"DealReportMoney":     reflect.TypeFor[domain.DealReportMoney](),
	"DealReportSlippage":  reflect.TypeFor[domain.DealReportSlippage](),
	"DealReportCount":     reflect.TypeFor[domain.DealReportCount](),
	"DealLeftOut":         reflect.TypeFor[domain.DealLeftOut](),
	// Health serves a view of its own, which adds the age of the newest
	// settlement to what the collector reported.
	"Health":                 reflect.TypeFor[healthView](),
	"FundingHistoryReport":   reflect.TypeFor[fundingHistoryView](),
	"FundingHistoryStatus":   reflect.TypeFor[domain.FundingHistoryStatus](),
	"ExchangeOrder":          reflect.TypeFor[domain.ExchangeOrder](),
	"Fill":                   reflect.TypeFor[domain.Fill](),
	"LegPnL":                 reflect.TypeFor[domain.LegPnL](),
	"LegSlippage":            reflect.TypeFor[domain.LegSlippage](),
	"ExpectedPnL":            reflect.TypeFor[domain.ExpectedPnL](),
	"PositionPnL":            reflect.TypeFor[domain.PositionPnL](),
	"LegPrediction":          reflect.TypeFor[domain.LegPrediction](),
	"FillPrediction":         reflect.TypeFor[domain.FillPrediction](),
	"PnLTotal":               reflect.TypeFor[domain.PnLTotal](),
	"PnLSummary":             reflect.TypeFor[domain.PnLSummary](),
	"VenueSlippage":          reflect.TypeFor[domain.VenueSlippage](),
	"EntrySpread":            reflect.TypeFor[domain.EntrySpread](),
	"HoldTime":               reflect.TypeFor[domain.HoldTime](),
	"PnLLeftOut":             reflect.TypeFor[domain.PnLLeftOut](),
	"ReconcilePart":          reflect.TypeFor[domain.ReconcilePart](),
	"LedgerEntry":            reflect.TypeFor[domain.LedgerEntry](),
	"MatchedEntry":           reflect.TypeFor[domain.MatchedEntry](),
	"LegReconciliation":      reflect.TypeFor[domain.LegReconciliation](),
	"PositionReconciliation": reflect.TypeFor[domain.PositionReconciliation](),
	"EquitySnapshot":         reflect.TypeFor[domain.EquitySnapshot](),
	"AccountReconciliation":  reflect.TypeFor[domain.AccountReconciliation](),
	"LedgerReconciliation":   reflect.TypeFor[domain.LedgerReconciliation](),
	// The credentials route serves a view of its own, which never holds a secret.
	"Credential":             reflect.TypeFor[exchangeCredentialView](),
	"Balance":                reflect.TypeFor[domain.Balance](),
	"FundingPayment":         reflect.TypeFor[domain.FundingPayment](),
	"QuoteTimes":             reflect.TypeFor[domain.QuoteTimes](),
	"ArbitrageLeg":           reflect.TypeFor[domain.ArbitrageLeg](),
	"ArbitrageFees":          reflect.TypeFor[domain.ArbitrageFees](),
	"NextPaymentInfo":        reflect.TypeFor[domain.NextPaymentInfo](),
	"FundingArbitrage":       reflect.TypeFor[domain.FundingArbitrage](),
	"FundingPaid":            reflect.TypeFor[domain.FundingPaid](),
	"FundingTiming":          reflect.TypeFor[domain.FundingTiming](),
	"FundingDue":             reflect.TypeFor[domain.FundingDue](),
	"FundingEntry":           reflect.TypeFor[domain.FundingEntry](),
	"FundingExit":            reflect.TypeFor[domain.FundingExit](),
	"FundingRecent":          reflect.TypeFor[domain.FundingRecent](),
	"PaidPayment":            reflect.TypeFor[domain.PaidPayment](),
	"FundingWindow":          reflect.TypeFor[domain.FundingWindow](),
	"FundingMissing":         reflect.TypeFor[domain.FundingMissing](),
	"FundingRange24h":        reflect.TypeFor[domain.FundingRange24h](),
	"SpreadArbitrageFees":    reflect.TypeFor[domain.SpreadArbitrageFees](),
	"SpreadArbitrage":        reflect.TypeFor[domain.SpreadArbitrage](),
	"Arbitrage":              reflect.TypeFor[domain.Arbitrage](),
	"Market":                 reflect.TypeFor[domain.Market](),
	"Ticker":                 reflect.TypeFor[domain.Ticker](),
	"FundingRate":            reflect.TypeFor[domain.FundingRate](),
	"DepthFill":              reflect.TypeFor[domain.DepthFill](),
	"LegDepth":               reflect.TypeFor[domain.LegDepth](),
	"PairDepth":              reflect.TypeFor[domain.PairDepth](),
	"DepthIssue":             reflect.TypeFor[domain.DepthIssue](),
	"SimulationEvent":        reflect.TypeFor[domain.SimulationEvent](),
	"SimulationRow":          reflect.TypeFor[domain.SimulationRow](),
	"LoopSimulation":         reflect.TypeFor[domain.LoopSimulation](),
	"SimulationResult":       reflect.TypeFor[domain.SimulationResult](),
	"SpreadSimulationResult": reflect.TypeFor[domain.SpreadSimulationResult](),
	// The inbox (issue #356).
	"Notification":      reflect.TypeFor[domain.Notification](),
	"NotificationList":  reflect.TypeFor[notificationList](),
	"NotificationsRead": reflect.TypeFor[notificationsRead](),
	// Entry and exit by rules (issue #362).
	"Condition":        reflect.TypeFor[domain.Condition](),
	"Rule":             reflect.TypeFor[domain.Rule](),
	"EntryTerms":       reflect.TypeFor[domain.EntryTerms](),
	"ExitTerms":        reflect.TypeFor[domain.ExitTerms](),
	"WorkProgress":     reflect.TypeFor[domain.WorkProgress](),
	"WorkOrder":        reflect.TypeFor[domain.WorkOrder](),
	"WorkConditionNow": reflect.TypeFor[workConditionNow](),
	"WorkRuleNow":      reflect.TypeFor[workRuleNow](),
	"WorkNow":          reflect.TypeFor[workNow](),
	"WorkOrderView":    reflect.TypeFor[workOrderView](),
	"WorkWarnings":     reflect.TypeFor[workOrderReply](),
	"ArmedRules":       reflect.TypeFor[armedRulesView](),
	"TraceRules":       reflect.TypeFor[domain.TraceRules](),
	"TraceRuleSide":    reflect.TypeFor[domain.TraceRuleSide](),
	"DealReportRules":  reflect.TypeFor[domain.DealReportRules](),
	// Liquidation warnings (issue #360).
	"LiquidationLevels":        reflect.TypeFor[domain.LiquidationLevels](),
	"LiquidationLevelSettings": reflect.TypeFor[domain.LiquidationLevelSettings](),
	// The distances at which a rule is close (issue #371).
	"RuleWarningDistances": reflect.TypeFor[domain.RuleWarningDistances](),
	// Where it is pushed (issue #358).
	"Delivery":         reflect.TypeFor[domain.Delivery](),
	"Destination":      reflect.TypeFor[domain.Destination](),
	"DestinationReply": reflect.TypeFor[destinationReply](),
	"TestReply":        reflect.TypeFor[testReply](),
	// The platform halt and the health of the admin API, which gembo-admin reads,
	// and what a user is told of a halt (issues #398, #401).
	"AdminHealth":  reflect.TypeFor[adminapi.HealthView](),
	"HaltNotice":   reflect.TypeFor[domain.HaltNotice](),
	"PlatformHalt": reflect.TypeFor[domain.PlatformHalt](),
	"HaltWaiting":  reflect.TypeFor[adminapi.WaitingView](),
	"HaltStatus":   reflect.TypeFor[adminapi.HaltStatus](),
	"HaltReply":    reflect.TypeFor[adminapi.HaltReply](),
	"ResumeReply":  reflect.TypeFor[adminapi.ResumeReply](),
	// The market data routes serve views that add the API's judgement of a reading.
	"TickerView":      reflect.TypeFor[marketapi.TickerView](),
	"TickerRow":       reflect.TypeFor[marketapi.TickerRow](),
	"FundingRateView": reflect.TypeFor[marketapi.FundingView](),
}

// wireConstants pairs each constant of wire.go with the value the backend writes.
var wireConstants = map[string]string{
	"ActivityDeposit":             string(domain.ActivityDeposit),
	"ActivityWithdrawal":          string(domain.ActivityWithdrawal),
	"ActivityWallet":              string(domain.ActivityWallet),
	"ActivityAccount":             string(domain.ActivityAccount),
	"ActivityTrading":             string(domain.ActivityTrading),
	"OriginExchange":              string(domain.OriginExchange),
	"SendApproved":                string(domain.SendApproved),
	"SendSending":                 string(domain.SendSending),
	"SendStopped":                 string(domain.SendStopped),
	"SendDone":                    string(domain.SendDone),
	"SendCancelled":               string(domain.SendCancelled),
	"SendSubmitting":              string(domain.SendSubmitting),
	"SendSubmitted":               string(domain.SendSubmitted),
	"SendUnknown":                 string(domain.SendUnknown),
	"KeyCheckOK":                  string(domain.KeyCheckOK),
	"KeyCheckNotStated":           string(domain.KeyCheckNotStated),
	"FactStated":                  string(domain.FactStated),
	"adminAPIName":                adminapi.Name,
	"CloseNotSentNote":            domain.CloseNotSentNote,
	"SizeChangeNote":              domain.SizeChangeNote,
	"LegRiskNeverRead":            string(domain.LegRiskNeverRead),
	"LegRiskStale":                string(domain.LegRiskStale),
	"LegRiskNoLiquidationPrice":   string(domain.LegRiskNoLiquidationPrice),
	"LegRiskNoPrice":              string(domain.LegRiskNoPrice),
	"FundingTimingNoRate":         string(domain.FundingTimingNoRate),
	"FundingTimingNoInterval":     string(domain.FundingTimingNoInterval),
	"FundingTimingNoTime":         string(domain.FundingTimingNoTime),
	"FundingEnterNow":             string(domain.FundingEnterNow),
	"FundingEnterWait":            string(domain.FundingEnterWait),
	"FundingEntryPays":            string(domain.FundingEntryPays),
	"MarginTransferRequested":     string(domain.MarginTransferRequested),
	"MarginTransferSending":       string(domain.MarginTransferSending),
	"MarginTransferDone":          string(domain.MarginTransferDone),
	"MarginTransferFailed":        string(domain.MarginTransferFailed),
	"MarginTransferUnknown":       string(domain.MarginTransferUnknown),
	"MarginByAutoTopUp":           string(domain.MarginByAutoTopUp),
	"ChangeFailedNote":            domain.ChangeFailedNote,
	"ChangeNotSentNote":           domain.ChangeNotSentNote,
	"PositionStatusPending":       string(domain.PositionStatusPending),
	"PositionStatusOpening":       string(domain.PositionStatusOpening),
	"PositionStatusOpen":          string(domain.PositionStatusOpen),
	"PositionStatusPartiallyOpen": string(domain.PositionStatusPartiallyOpen),
	"PositionStatusClosing":       string(domain.PositionStatusClosing),
	"PositionStatusClosed":        string(domain.PositionStatusClosed),
	"PositionStatusFailed":        string(domain.PositionStatusFailed),
	"CloseReasonFailed":           string(domain.CloseReasonFailed),
	"SizeTypePrice":               string(domain.SizeTypePrice),
	"SizeTypeQuantity":            string(domain.SizeTypeQuantity),
	"StopReasonNone":              string(domain.StopReasonNone),
	"EnterWhen":                   domain.EnterWhen,
	"dealArmed":                   string(domain.DealStateArmed),
	"dealProposed":                string(domain.DealStateProposed),
	"guardPathArmedEntry":         string(orderguard.PathArmedEntry),
	"guardPathExitOrder":          string(orderguard.PathExitOrder),
	"guardPathMarginClose":        string(orderguard.PathMarginClose),
	"workPhaseEntry":              string(domain.WorkEntry),
	"workPhaseExit":               string(domain.WorkExit),
	"workEnded":                   string(domain.WorkEnded),
	"ArbitrageTypeFunding":        string(domain.ArbitrageTypeFunding),
	"ArbitrageTypeSpread":         string(domain.ArbitrageTypeSpread),
	"ReconcileMatches":            string(domain.ReconcileMatches),
	"ReconcileDiffers":            string(domain.ReconcileDiffers),
	"ReconcileIncomplete":         string(domain.ReconcileIncomplete),
	"TradingStatusTrading":        string(domain.TradingStatusTrading),
	"RowKindFunding":              string(domain.RowKindFunding),
	"WarningThinDepth":            domain.WarningThinDepth,
	"WarningDepthExhausted":       domain.WarningDepthExhausted,
	"CodeOfferGone":               domain.CodeOfferGone,
	"CodeOfferUnavailable":        domain.CodeOfferUnavailable,
	"CodeOfferStale":              domain.CodeOfferStale,
	"CodeEdgeBelowMinimum":        domain.CodeEdgeBelowMinimum,
	"EnterNow":                    domain.EnterNow,

	"SeverityCritical": string(domain.SeverityCritical),
	"SeverityWarning":  string(domain.SeverityWarning),
	"SeverityInfo":     string(domain.SeverityInfo),

	"DeliveryDelivered": string(domain.DeliveryDelivered),
	"DeliveryFailed":    string(domain.DeliveryFailed),

	"HaltMaintenance": string(domain.HaltMaintenance),
	"HaltIncident":    string(domain.HaltIncident),
	"HaltByGuard":     string(domain.HaltByGuard),

	"FundingNoHistory":              string(domain.FundingNoHistory),
	"FundingListedAfterWindowStart": string(domain.FundingListedAfterWindowStart),
	"FundingGap":                    string(domain.FundingGap),
	"FundingNotYetBackfilled":       string(domain.FundingNotYetBackfilled),
}

// wireSource parses wire.go, or skips the test when the checkout has no CLI.
func wireSource(t *testing.T) *ast.File {
	t.Helper()
	module, err := filepath.Abs(gemboCLIModule)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(module, "internal", "gembocli", "wire.go")
	if _, err := os.Stat(path); err != nil {
		if _, modErr := os.Stat(filepath.Join(module, "go.mod")); os.IsNotExist(modErr) {
			t.Skip("there is no cli module at " + module)
		}
		t.Fatal(err)
	}
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

// jsonName is the key of a struct tag's json option, "" for none or "-".
func jsonName(tag string) string {
	name, _, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ",")
	if name == "-" {
		return ""
	}
	return name
}

// sameType compares the type a wire field is declared with, as written in
// wire.go, with the domain field's. The CLI names a type as the backend does
// without its package, and reads a named string, such as an order side, as a
// plain string where it never compares it with a value.
func sameType(wire string, domainType reflect.Type) bool {
	// A list of a type that has a wire struct of its own, such as a view of this
	// package, which the CLI names differently.
	if elem, ok := strings.CutPrefix(wire, "[]"); ok && domainType.Kind() == reflect.Slice && wireTypes[elem] == domainType.Elem() {
		return true
	}
	// The same view alone, or by pointer.
	if name, ok := strings.CutPrefix(wire, "*"); ok && domainType.Kind() == reflect.Pointer && wireTypes[name] == domainType.Elem() {
		return true
	}
	if wireTypes[wire] == domainType {
		return true
	}
	if wire == strings.ReplaceAll(domainType.String(), "domain.", "") {
		return true
	}
	return wire == "string" && domainType.Kind() == reflect.String
}

func TestGemboCLIWireTypesMatchTheDomain(t *testing.T) {
	file := wireSource(t)
	seen := map[string]bool{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts := spec.(*ast.TypeSpec)
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				continue
			}
			name := ts.Name.Name
			seen[name] = true
			dt, ok := wireTypes[name]
			if !ok {
				t.Errorf("wire.go declares struct %s, which is not paired with a domain type in wireTypes", name)
				continue
			}
			byJSON := map[string]reflect.StructField{}
			embedded := map[string]bool{}
			for i := range dt.NumField() {
				f := dt.Field(i)
				if f.Anonymous {
					embedded[f.Type.Name()] = true
				}
				if n := jsonName(string(f.Tag)); n != "" {
					byJSON[n] = f
				}
			}
			for _, field := range st.Fields.List {
				wireType := types.ExprString(field.Type)
				if len(field.Names) == 0 {
					if !embedded[wireType] {
						t.Errorf("%s embeds %s, and domain.%s does not", name, wireType, dt.Name())
					}
					continue
				}
				if field.Tag == nil {
					t.Errorf("%s.%s has no json tag", name, field.Names[0].Name)
					continue
				}
				tag, _ := strconv.Unquote(field.Tag.Value)
				key := jsonName(tag)
				df, ok := byJSON[key]
				switch {
				case key == "":
					t.Errorf("%s.%s has no json name", name, field.Names[0].Name)
				case !ok:
					t.Errorf("%s.%s reads %q, which domain.%s does not write", name, field.Names[0].Name, key, dt.Name())
				case !sameType(wireType, df.Type):
					t.Errorf("%s.%s (%q) is %s, and domain.%s.%s is %s", name, field.Names[0].Name, key, wireType, dt.Name(), df.Name, df.Type)
				}
			}
		}
	}
	for name := range wireTypes {
		if !seen[name] {
			t.Errorf("wireTypes pairs %s, which wire.go no longer declares", name)
		}
	}
}

func TestGemboCLIWireConstantsMatchTheDomain(t *testing.T) {
	file := wireSource(t)
	seen := map[string]bool{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, id := range vs.Names {
				seen[id.Name] = true
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Errorf("wire.go constant %s is not a string literal", id.Name)
					continue
				}
				got, _ := strconv.Unquote(lit.Value)
				want, ok := wireConstants[id.Name]
				switch {
				case !ok:
					t.Errorf("wire.go declares constant %s, which is not paired with a domain value in wireConstants", id.Name)
				case got != want:
					t.Errorf("wire.go constant %s = %q, the backend writes %q", id.Name, got, want)
				}
			}
		}
	}
	var missing []string
	for name := range wireConstants {
		if !seen[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("wireConstants pairs %v, which wire.go no longer declares", missing)
	}
}
