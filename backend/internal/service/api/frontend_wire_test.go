package api

// The browser reads this API's replies into the types of frontend/lib/wire.ts,
// and not into the backend's (issue #274, task 3 of epic #270). The two are
// checked against each other here, as the CLI's are (gembocli_wire_test.go): the
// compiler cannot, because the backend must not import the frontend and the
// frontend cannot import Go. It holds the part of the contract that nothing else
// does: a JSON name, a type, a nullable or optional field, or a value of a fixed
// set that the backend changes and that a screen reads on a path no browser test
// runs.
//
// wire.ts is TypeScript, and this reads the part of it that wire.ts's own header
// says it holds: interfaces, unions of strings and string constants. It does not
// run TypeScript. Anything else in the file is a failure, so that the check can
// never skip what it does not understand.
//
// This is the backend job's test, and a change to wire.ts runs that job (the
// path filter of .github/workflows/ci.yml): a change to the API that the browser
// does not follow, and the converse, fail in the pull request that makes them.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marketapi"
)

// ---- what wire.ts is paired with ------------------------------------------------

// wirePairs says what each declaration of wire.ts is read from. A declaration
// that is not here fails the check, so that a type cannot be added without
// saying what the backend writes it from, and a pairing whose declaration is
// gone fails too.
type wirePairs struct {
	// responses are the interfaces of what the API serves, each with the Go type
	// its JSON is written from. Presence is held to the backend's: a field that
	// the backend can leave out is optional, one that it writes as null says so.
	responses map[string]reflect.Type
	// requests are the interfaces of what the app sends, each with the struct the
	// API reads it into. A request has no presence to check: it names the fields
	// the API reads, with the types it reads them as.
	requests map[string]reflect.Type
	// unions are the fixed sets of values, and constants the strings the app
	// compares by value.
	unions    map[string]wireUnion
	constants map[string]string
}

// wireUnion is the set of values the backend writes for a union of wire.ts.
type wireUnion struct {
	// values are what the backend writes, spelled from its own constants, so
	// that renaming or removing one stops this compiling.
	values []string
	// domainType, when set, is the named type of internal/domain that these are
	// all the constants of: a constant added to it fails until the union has it.
	domainType string
}

func defaultWirePairs() wirePairs {
	return wirePairs{
		responses: map[string]reflect.Type{
			"ApiError":    reflect.TypeFor[errorPayload](),
			"ApiResponse": reflect.TypeFor[response](),

			"Ticker":      reflect.TypeFor[marketapi.TickerView](),
			"FundingRate": reflect.TypeFor[marketapi.FundingView](),

			"Arbitrage":        reflect.TypeFor[domain.Arbitrage](),
			"ArbitrageLeg":     reflect.TypeFor[domain.ArbitrageLeg](),
			"NextPaymentInfo":  reflect.TypeFor[domain.NextPaymentInfo](),
			"FullLoopInfo":     reflect.TypeFor[domain.FullLoopInfo](),
			"FundingArbitrage": reflect.TypeFor[domain.FundingArbitrage](),
			"FundingTiming":    reflect.TypeFor[domain.FundingTiming](),
			"FundingDue":       reflect.TypeFor[domain.FundingDue](),
			"FundingEntry":     reflect.TypeFor[domain.FundingEntry](),
			"FundingExit":      reflect.TypeFor[domain.FundingExit](),
			"FundingRecent":    reflect.TypeFor[domain.FundingRecent](),
			"PaidPayment":      reflect.TypeFor[domain.PaidPayment](),
			"FundingMissing":   reflect.TypeFor[domain.FundingMissing](),
			"SpreadArbitrage":  reflect.TypeFor[domain.SpreadArbitrage](),

			"SimulationEvent":  reflect.TypeFor[domain.SimulationEvent](),
			"SimulationRow":    reflect.TypeFor[domain.SimulationRow](),
			"LoopSimulation":   reflect.TypeFor[domain.LoopSimulation](),
			"SimulationResult": reflect.TypeFor[domain.SimulationResult](),

			"Position":         reflect.TypeFor[positionView](),
			"Deal":             reflect.TypeFor[domain.Deal](),
			"DealTrace":        reflect.TypeFor[domain.DealTrace](),
			"ExchangeOrder":    reflect.TypeFor[domain.ExchangeOrder](),
			"FundingPayment":   reflect.TypeFor[domain.FundingPayment](),
			"OpenPreflight":    reflect.TypeFor[openPreflightResponse](),
			"OpenPreflightLeg": reflect.TypeFor[legOpenPreflight](),
			// An error or a warning of the preflight, and the item of the details
			// of a refusal.
			"OpenPreflightIssue": reflect.TypeFor[openPreflightItem](),

			// The browser's session (issue #275): sign-in sets a cookie and says who
			// and where, and health says where.
			"Session":            reflect.TypeFor[sessionView](),
			"SessionUser":        reflect.TypeFor[sessionUser](),
			"Permission":         reflect.TypeFor[permission](),
			"SessionPermissions": reflect.TypeFor[sessionPermissions](),
			"Health":             reflect.TypeFor[healthView](),
			// What the bar and bands of every signed-in page read (issue #396): the
			// platform's halt and the user's own pause.
			"OrderGuardState": reflect.TypeFor[orderGuardState](),
			"KillSwitch":      reflect.TypeFor[domain.KillSwitch](),
			"HaltNotice":      reflect.TypeFor[domain.HaltNotice](),
			"TradingPause":    reflect.TypeFor[tradingPauseView](),
			// GET /v1/account serves the user itself.
			"Account": reflect.TypeFor[domain.User](),
			"Balance": reflect.TypeFor[domain.Balance](),
			// The credentials routes serve a view of their own, which never holds a
			// secret.
			"ExchangeCredential": reflect.TypeFor[exchangeCredentialView](),
			"RemoteWorkspace":    reflect.TypeFor[domain.ArbitrageWorkspace](),
		},
		requests: map[string]reflect.Type{
			"LoginRequest":                    reflect.TypeFor[loginRequest](),
			"SimulationRequest":               reflect.TypeFor[marketapi.SimulateRequest](),
			"CreatePositionRequest":           reflect.TypeFor[createPositionRequest](),
			"PreflightOpenRequest":            reflect.TypeFor[preflightOpenRequest](),
			"TransferMarginRequest":           reflect.TypeFor[transferMarginRequest](),
			"AdjustPositionSizeRequest":       reflect.TypeFor[adjustPositionSizeRequest](),
			"UpsertExchangeCredentialRequest": reflect.TypeFor[upsertExchangeCredentialRequest](),
			"SaveWorkspacesRequest":           reflect.TypeFor[saveWorkspacesRequest](),
		},
		unions: map[string]wireUnion{
			"ArbitrageType": {domainType: "ArbitrageType", values: []string{
				string(domain.ArbitrageTypeFunding), string(domain.ArbitrageTypeSpread),
			}},
			"FundingTimingUnknown": {domainType: "FundingTimingUnknown", values: []string{
				string(domain.FundingTimingNoRate), string(domain.FundingTimingNoInterval), string(domain.FundingTimingNoTime),
			}},
			"HaltKind": {domainType: "HaltKind", values: []string{
				string(domain.HaltMaintenance), string(domain.HaltIncident),
			}},
			"FundingEntryAdvice": {domainType: "FundingEntryAdvice", values: []string{
				string(domain.FundingEnterNow), string(domain.FundingEnterWait), string(domain.FundingEntryPays),
			}},
			"DealState": {domainType: "DealState", values: []string{
				string(domain.DealStateProposed), string(domain.DealStateArmed), string(domain.DealStateExpired),
				string(domain.DealStateEntering), string(domain.DealStateHeld), string(domain.DealStateExiting),
				string(domain.DealStateClosed), string(domain.DealStateCancelled), string(domain.DealStateFailed),
			}},
			"PositionStatus": {domainType: "PositionStatus", values: []string{
				string(domain.PositionStatusPending), string(domain.PositionStatusOpening),
				string(domain.PositionStatusOpen), string(domain.PositionStatusPartiallyOpen),
				string(domain.PositionStatusClosing), string(domain.PositionStatusClosed),
				string(domain.PositionStatusFailed),
			}},
			"CloseReason": {domainType: "CloseReason", values: []string{
				string(domain.CloseReasonNormal), string(domain.CloseReasonAutoClose),
				string(domain.CloseReasonLiquidated), string(domain.CloseReasonTargetReached),
				string(domain.CloseReasonStopLoss), string(domain.CloseReasonTimeout),
				string(domain.CloseReasonExitRule), string(domain.CloseReasonExitStopLoss),
				string(domain.CloseReasonExitMaxHold), string(domain.CloseReasonFailed),
				string(domain.CloseReasonLiquidationRisk),
			}},
			"SizeType": {domainType: "SizeType", values: []string{
				string(domain.SizeTypePrice), string(domain.SizeTypeQuantity),
			}},
			"StopReason": {domainType: "StopReason", values: []string{
				string(domain.StopReasonNone), string(domain.StopReasonPriceExceeded),
				string(domain.StopReasonDepth), string(domain.StopReasonStepFailed),
				string(domain.StopReasonOrderLimits), string(domain.StopReasonOrderGuard),
				string(domain.StopReasonConditions),
			}},
			"SimulationRowKind": {domainType: "SimulationRowKind", values: []string{
				string(domain.RowKindOpen), string(domain.RowKindFunding), string(domain.RowKindClose),
			}},
			// A leg is long or short: PositionSide also has the none of a closed
			// position, which a leg never is.
			"Leg": {values: []string{
				string(domain.PositionSideLong), string(domain.PositionSideShort),
			}},
			"SizeAction": {values: []string{domain.SizeActionIncrease, domain.SizeActionReduce}},
			// The API's own GEMBO_ENV: what a screen says of where it is signed in.
			"Env": {values: []string{string(config.EnvDev), string(config.EnvCI), string(config.EnvProd)}},
		},
		constants: map[string]string{
			"PreflightMissingMarginCapital": codeMissingMarginCapital,
			"PreflightIsolatedNoCapital":    codeIsolatedNoCapital,
		},
	}
}

// ---- reading wire.ts ------------------------------------------------------------

type tsToken struct {
	kind byte // 'i' name, 's' string, 'p' punctuation, 'e' end
	text string
	line int
}

// tokenizeTS splits the source into names, strings and punctuation, and drops
// comments. It knows no more of TypeScript than wire.ts holds.
func tokenizeTS(src string) ([]tsToken, error) {
	var toks []tsToken
	line := 1
	rs := []rune(src)
	for i := 0; i < len(rs); {
		r := rs[i]
		switch {
		case r == '\n':
			line++
			i++
		case unicode.IsSpace(r):
			i++
		case r == '/' && i+1 < len(rs) && rs[i+1] == '/':
			for i < len(rs) && rs[i] != '\n' {
				i++
			}
		case r == '/' && i+1 < len(rs) && rs[i+1] == '*':
			i += 2
			for i+1 < len(rs) && (rs[i] != '*' || rs[i+1] != '/') {
				if rs[i] == '\n' {
					line++
				}
				i++
			}
			if i+1 >= len(rs) {
				return nil, fmt.Errorf("line %d: a comment is never closed", line)
			}
			i += 2
		case r == '"':
			start := i + 1
			i++
			for i < len(rs) && rs[i] != '"' {
				if rs[i] == '\n' || rs[i] == '\\' {
					return nil, fmt.Errorf("line %d: a string holds a line break or an escape, which the check does not read", line)
				}
				i++
			}
			if i >= len(rs) {
				return nil, fmt.Errorf("line %d: a string is never closed", line)
			}
			toks = append(toks, tsToken{'s', string(rs[start:i]), line})
			i++
		case unicode.IsLetter(r) || r == '_' || r == '$':
			start := i
			for i < len(rs) && (unicode.IsLetter(rs[i]) || unicode.IsDigit(rs[i]) || rs[i] == '_' || rs[i] == '$') {
				i++
			}
			toks = append(toks, tsToken{'i', string(rs[start:i]), line})
		case strings.ContainsRune("{};:?|[]<>,=", r):
			toks = append(toks, tsToken{'p', string(r), line})
			i++
		default:
			return nil, fmt.Errorf("line %d: %q is not something wire.ts may hold (a number, a function, a template and the rest of TypeScript are not read)", line, r)
		}
	}
	return append(toks, tsToken{'e', "", line}), nil
}

// tsType is the type of a field: a name, a list of it, and whether it is also null.
type tsType struct {
	base     string // string, number, boolean, unknown, or the name of a declaration
	array    bool
	nullable bool
}

func (t tsType) String() string {
	s := t.base
	if t.array {
		s += "[]"
	}
	if t.nullable {
		s += " | null"
	}
	return s
}

type tsField struct {
	name     string
	optional bool
	typ      tsType
	line     int
}

type tsInterface struct {
	name      string
	typeParam string // "" for none
	fields    []tsField
	line      int
}

type tsUnion struct {
	name   string
	values []string
	line   int
}

type tsConst struct {
	name  string
	value string
	line  int
}

// tsModule is what wire.ts declares.
type tsModule struct {
	interfaces map[string]*tsInterface
	unions     map[string]*tsUnion
	consts     map[string]*tsConst
}

type tsParser struct {
	toks []tsToken
	pos  int
	mod  tsModule
}

func (p *tsParser) peek() tsToken { return p.toks[p.pos] }

func (p *tsParser) next() tsToken {
	t := p.toks[p.pos]
	if t.kind != 'e' {
		p.pos++
	}
	return t
}

func (p *tsParser) fail(t tsToken, format string, args ...any) error {
	return fmt.Errorf("line %d: %s", t.line, fmt.Sprintf(format, args...))
}

func (p *tsParser) punct(s string) (tsToken, error) {
	t := p.next()
	if t.kind != 'p' || t.text != s {
		return t, p.fail(t, "expected %q, found %q", s, t.text)
	}
	return t, nil
}

func (p *tsParser) name() (tsToken, error) {
	t := p.next()
	if t.kind != 'i' {
		return t, p.fail(t, "expected a name, found %q", t.text)
	}
	return t, nil
}

func (p *tsParser) isPunct(s string) bool {
	t := p.peek()
	return t.kind == 'p' && t.text == s
}

// parseTSModule reads wire.ts. It stops at the first thing it does not read.
func parseTSModule(src string) (tsModule, error) {
	toks, err := tokenizeTS(src)
	if err != nil {
		return tsModule{}, err
	}
	p := &tsParser{toks: toks, mod: tsModule{
		interfaces: map[string]*tsInterface{},
		unions:     map[string]*tsUnion{},
		consts:     map[string]*tsConst{},
	}}
	for p.peek().kind != 'e' {
		if err := p.declaration(); err != nil {
			return tsModule{}, err
		}
	}
	return p.mod, nil
}

func (p *tsParser) declare(t tsToken, name string) error {
	if p.mod.interfaces[name] != nil || p.mod.unions[name] != nil || p.mod.consts[name] != nil {
		return p.fail(t, "%s is declared twice", name)
	}
	return nil
}

func (p *tsParser) declaration() error {
	start := p.next()
	if start.kind != 'i' || start.text != "export" {
		return p.fail(start, "a declaration of wire.ts is exported: found %q", start.text)
	}
	kw := p.next()
	if kw.kind != 'i' {
		return p.fail(kw, "expected interface, type or const, found %q", kw.text)
	}
	switch kw.text {
	case "interface":
		return p.interfaceDecl()
	case "type":
		return p.unionDecl()
	case "const":
		return p.constDecl()
	}
	return p.fail(kw, "wire.ts holds interfaces, unions of strings and string constants, and not %q", kw.text)
}

func (p *tsParser) interfaceDecl() error {
	nameTok, err := p.name()
	if err != nil {
		return err
	}
	if err := p.declare(nameTok, nameTok.text); err != nil {
		return err
	}
	decl := &tsInterface{name: nameTok.text, line: nameTok.line}
	if p.isPunct("<") {
		p.next()
		param, err := p.name()
		if err != nil {
			return err
		}
		decl.typeParam = param.text
		if _, err := p.punct(">"); err != nil {
			return err
		}
	}
	if _, err := p.punct("{"); err != nil {
		return err
	}
	for !p.isPunct("}") {
		field, err := p.name()
		if err != nil {
			return err
		}
		f := tsField{name: field.text, line: field.line}
		if p.isPunct("?") {
			p.next()
			f.optional = true
		}
		if _, err := p.punct(":"); err != nil {
			return err
		}
		if f.typ, err = p.typeExpr(); err != nil {
			return err
		}
		if _, err := p.punct(";"); err != nil {
			return err
		}
		if slices.ContainsFunc(decl.fields, func(o tsField) bool { return o.name == f.name }) {
			return p.fail(field, "%s.%s is declared twice", decl.name, f.name)
		}
		decl.fields = append(decl.fields, f)
	}
	p.next() // }
	p.mod.interfaces[decl.name] = decl
	return nil
}

// typeExpr reads a type, or that type or null.
func (p *tsParser) typeExpr() (tsType, error) {
	var t tsType
	found := false
	for {
		first := p.peek()
		n, err := p.name()
		if err != nil {
			return t, err
		}
		if n.text == "null" {
			t.nullable = true
		} else {
			if found {
				return t, p.fail(first, "a field has one type, or that type or null: found a second, %q", n.text)
			}
			found = true
			t.base = n.text
			if p.isPunct("[") {
				p.next()
				if _, err := p.punct("]"); err != nil {
					return t, err
				}
				t.array = true
			}
		}
		if !p.isPunct("|") {
			break
		}
		p.next()
	}
	if !found {
		return t, p.fail(p.peek(), "a field of type null alone")
	}
	return t, nil
}

func (p *tsParser) unionDecl() error {
	nameTok, err := p.name()
	if err != nil {
		return err
	}
	if err := p.declare(nameTok, nameTok.text); err != nil {
		return err
	}
	if _, err := p.punct("="); err != nil {
		return err
	}
	decl := &tsUnion{name: nameTok.text, line: nameTok.line}
	if p.isPunct("|") { // a leading bar, as a formatter writes a long union
		p.next()
	}
	for {
		v := p.next()
		if v.kind != 's' {
			return p.fail(v, "a type of wire.ts is a union of strings, found %q", v.text)
		}
		if slices.Contains(decl.values, v.text) {
			return p.fail(v, "%s lists %q twice", decl.name, v.text)
		}
		decl.values = append(decl.values, v.text)
		if !p.isPunct("|") {
			break
		}
		p.next()
	}
	if _, err := p.punct(";"); err != nil {
		return err
	}
	p.mod.unions[decl.name] = decl
	return nil
}

func (p *tsParser) constDecl() error {
	nameTok, err := p.name()
	if err != nil {
		return err
	}
	if err := p.declare(nameTok, nameTok.text); err != nil {
		return err
	}
	if _, err := p.punct("="); err != nil {
		return err
	}
	v := p.next()
	if v.kind != 's' {
		return p.fail(v, "a constant of wire.ts is a string, found %q", v.text)
	}
	if _, err := p.punct(";"); err != nil {
		return err
	}
	p.mod.consts[nameTok.text] = &tsConst{name: nameTok.text, value: v.text, line: nameTok.line}
	return nil
}

// ---- what the backend writes ----------------------------------------------------

var (
	decimalType     = reflect.TypeFor[decimal.Decimal]()
	nullDecimalType = reflect.TypeFor[decimal.NullDecimal]()
	timeType        = reflect.TypeFor[time.Time]()
	plainString     = reflect.TypeFor[string]()
)

// goField is one key of a struct's JSON.
type goField struct {
	field reflect.StructField
	owner reflect.Type
}

// jsonFields are the keys encoding/json writes for a struct, by name. A struct
// embedded without a name of its own has its fields written as the struct's.
func jsonFields(t reflect.Type) map[string]goField {
	out := map[string]goField{}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		var embedded []reflect.Type
		for i := range t.NumField() {
			f := t.Field(i)
			name := jsonName(string(f.Tag))
			if f.Anonymous && name == "" && !strings.HasPrefix(f.Tag.Get("json"), "-") {
				et := f.Type
				if et.Kind() == reflect.Pointer {
					et = et.Elem()
				}
				if et.Kind() == reflect.Struct {
					embedded = append(embedded, et)
					continue
				}
			}
			if name == "" || !f.IsExported() {
				continue
			}
			if _, taken := out[name]; !taken {
				out[name] = goField{field: f, owner: t}
			}
		}
		for _, et := range embedded {
			walk(et)
		}
	}
	walk(t)
	return out
}

func jsonOptions(tag string) []string {
	_, rest, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ",")
	return strings.Split(rest, ",")
}

// presence says how encoding/json writes a field: optional when it can be left
// out, nullRequired when it is null for nothing, nullAllowed when it can be.
func presence(f reflect.StructField) (optional, nullRequired, nullAllowed bool) {
	opts := jsonOptions(string(f.Tag))
	kind := f.Type.Kind()
	canBeEmpty := false
	switch kind {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.String, reflect.Bool, reflect.Interface,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		canBeEmpty = true
	}
	optional = slices.Contains(opts, "omitzero") || (slices.Contains(opts, "omitempty") && canBeEmpty)
	if optional {
		return true, false, false
	}
	switch {
	case kind == reflect.Pointer || f.Type == nullDecimalType:
		return false, true, true
	case kind == reflect.Slice || kind == reflect.Map || kind == reflect.Interface:
		return false, false, true // nil is written as null
	}
	return false, false, false
}

// goName is how the problems name a Go type.
func goName(t reflect.Type) string {
	if t.Kind() == reflect.Pointer {
		return "*" + goName(t.Elem())
	}
	if t.Kind() == reflect.Slice {
		return "[]" + goName(t.Elem())
	}
	if t.PkgPath() == "" || t.Name() == "" {
		return t.String()
	}
	return t.Name()
}

// ---- the check ------------------------------------------------------------------

// frontendWireChecker holds what one check reads, and the problems it finds.
type frontendWireChecker struct {
	mod      tsModule
	pairs    wirePairs
	problems []string
}

func (c *frontendWireChecker) problem(line int, format string, args ...any) {
	c.problems = append(c.problems, fmt.Sprintf("wire.ts:%d: %s", line, fmt.Sprintf(format, args...)))
}

// frontendWireProblems says what is wrong with wire.ts, as source, against what
// the backend writes: one problem for each, each naming the line. It is a function
// of its two inputs so that the tests below can doctor either.
func frontendWireProblems(src string, pairs wirePairs) []string {
	return checkFrontendWire(src, pairs, true, true)
}

// checkFrontendWire is frontendWireProblems for the types and unions, the
// constants, or both: the two tests of them report apart.
func checkFrontendWire(src string, pairs wirePairs, types, constants bool) []string {
	mod, err := parseTSModule(src)
	if err != nil {
		return []string{"wire.ts: " + err.Error()}
	}
	c := &frontendWireChecker{mod: mod, pairs: pairs}
	if types {
		c.interfaces()
		c.unions()
	}
	if constants {
		c.constants()
	}
	sort.Strings(c.problems)
	return c.problems
}

func (c *frontendWireChecker) interfaces() {
	for _, name := range sortedKeys(c.mod.interfaces) {
		decl := c.mod.interfaces[name]
		goType, response := c.pairs.responses[name]
		if !response {
			var ok bool
			if goType, ok = c.pairs.requests[name]; !ok {
				c.problem(decl.line, "interface %s is not paired with a Go type in wirePairs: say what the backend writes it from", name)
				continue
			}
		}
		fields := jsonFields(goType)
		for _, f := range decl.fields {
			gf, ok := fields[f.name]
			if !ok {
				c.problem(f.line, "%s.%s is not a field of %s: the backend writes no %q there", name, f.name, goName(goType), f.name)
				continue
			}
			c.field(decl, f, gf, goType, response)
		}
	}
	for _, name := range sortedKeys(c.pairs.responses) {
		if c.mod.interfaces[name] == nil {
			c.problems = append(c.problems, fmt.Sprintf("wirePairs pairs interface %s, which wire.ts no longer declares", name))
		}
	}
	for _, name := range sortedKeys(c.pairs.requests) {
		if c.mod.interfaces[name] == nil {
			c.problems = append(c.problems, fmt.Sprintf("wirePairs pairs request %s, which wire.ts no longer declares", name))
		}
	}
}

// field compares one field of an interface with the Go field it is written from.
func (c *frontendWireChecker) field(decl *tsInterface, f tsField, gf goField, goType reflect.Type, response bool) {
	where := fmt.Sprintf("%s.%s", decl.name, f.name)
	of := fmt.Sprintf("%s.%s", goName(gf.owner), gf.field.Name)
	if why := c.typeMismatch(f.typ, gf.field.Type, decl.typeParam); why != "" {
		c.problem(f.line, "%s is %s, and %s is %s", where, f.typ, of, why)
		return
	}
	if !response {
		return
	}
	optional, nullRequired, nullAllowed := presence(gf.field)
	switch {
	case optional && !f.optional:
		c.problem(f.line, "%s is always there, and the backend leaves %s out when it is empty: write it %s?", where, of, f.name)
	case !optional && f.optional:
		c.problem(f.line, "%s is optional, and the backend always writes %s", where, of)
	}
	unknown := f.typ.base == "unknown" || f.typ.base == decl.typeParam && decl.typeParam != ""
	switch {
	case unknown:
	case optional && f.typ.nullable:
		c.problem(f.line, "%s says null, and the backend leaves %s out and never writes null for it", where, of)
	case nullRequired && !f.typ.nullable:
		c.problem(f.line, "%s is %s, and the backend writes null for %s when it has none: add | null", where, f.typ, of)
	case !nullAllowed && f.typ.nullable:
		c.problem(f.line, "%s says null, and the backend never writes null for %s", where, of)
	}
}

// typeMismatch is why a TypeScript type is not what a Go type is written as, or
// "" when it is. Presence is not looked at.
func (c *frontendWireChecker) typeMismatch(ts tsType, gt reflect.Type, typeParam string) string {
	for gt.Kind() == reflect.Pointer {
		gt = gt.Elem()
	}
	scalar := func(want, what string) string {
		if ts.base == want && !ts.array {
			return ""
		}
		return what
	}
	switch gt {
	case decimalType, nullDecimalType:
		return scalar("string", "string, as a decimal is written")
	case timeType:
		return scalar("string", "string, as a time is written")
	}
	switch gt.Kind() {
	case reflect.String:
		return c.stringMismatch(ts, gt)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return scalar("number", "number ("+goName(gt)+")")
	case reflect.Bool:
		return scalar("boolean", "boolean")
	case reflect.Interface:
		if typeParam != "" && ts.base == typeParam && !ts.array {
			return ""
		}
		return scalar("unknown", "unknown ("+goName(gt)+")")
	case reflect.Slice:
		if gt.Elem().Kind() == reflect.Uint8 { // json.RawMessage
			return scalar("unknown", "unknown ("+goName(gt)+")")
		}
		if !ts.array {
			return "a list: write " + ts.base + "[]"
		}
		return c.typeMismatch(tsType{base: ts.base}, gt.Elem(), typeParam)
	case reflect.Struct:
		if ts.array {
			return goName(gt) + ", not a list"
		}
		for _, m := range []map[string]reflect.Type{c.pairs.responses, c.pairs.requests} {
			if want, ok := m[ts.base]; ok {
				if want == gt {
					return ""
				}
				return goName(gt) + ", not " + goName(want) + " (which " + ts.base + " is paired with)"
			}
		}
		for name, want := range c.pairs.responses {
			if want == gt {
				return goName(gt) + ": write " + name
			}
		}
		return goName(gt) + ", which no interface of wire.ts is paired with"
	}
	return fmt.Sprintf("%s, which the check does not know how to read: extend frontend_wire_test.go", goName(gt))
}

// stringMismatch compares a string field with a name of wire.ts: string, or a
// union of strings. A field of a named string type takes the union of that name.
func (c *frontendWireChecker) stringMismatch(ts tsType, gt reflect.Type) string {
	if ts.array {
		return goName(gt) + ", not a list"
	}
	if ts.base == "string" {
		return ""
	}
	if c.mod.unions[ts.base] == nil {
		return "string" + namedSuffix(gt)
	}
	if gt == plainString || gt.Name() == ts.base {
		return ""
	}
	return goName(gt) + ", not " + ts.base
}

func namedSuffix(gt reflect.Type) string {
	if gt == plainString {
		return ""
	}
	return " (" + goName(gt) + ")"
}

func (c *frontendWireChecker) unions() {
	for _, name := range sortedKeys(c.mod.unions) {
		decl := c.mod.unions[name]
		pair, ok := c.pairs.unions[name]
		if !ok {
			c.problem(decl.line, "union %s is not paired with the backend's values in wirePairs: say where it gets them", name)
			continue
		}
		for _, v := range decl.values {
			if !slices.Contains(pair.values, v) {
				c.problem(decl.line, "union %s lists %q, which the backend does not write", name, v)
			}
		}
		for _, v := range pair.values {
			if !slices.Contains(decl.values, v) {
				c.problem(decl.line, "the backend writes %q for %s, which the union lacks", v, name)
			}
		}
		if pair.domainType != "" {
			c.exhaustive(decl, pair)
		}
	}
	for _, name := range sortedKeys(c.pairs.unions) {
		if c.mod.unions[name] == nil {
			c.problems = append(c.problems, fmt.Sprintf("wirePairs pairs union %s, which wire.ts no longer declares", name))
		}
	}
}

// exhaustive checks that a pairing lists every constant of its domain type, so
// that a value the backend adds is not left out of both.
func (c *frontendWireChecker) exhaustive(decl *tsUnion, pair wireUnion) {
	all, err := domainConstants(pair.domainType)
	if err != nil {
		c.problem(decl.line, "reading domain.%s: %v", pair.domainType, err)
		return
	}
	for _, v := range all {
		if !slices.Contains(pair.values, v) {
			c.problem(decl.line, "domain.%s has the constant %q, which wirePairs does not list for %s: add it there and to the union", pair.domainType, v, decl.name)
		}
	}
}

func (c *frontendWireChecker) constants() {
	for _, name := range sortedKeys(c.mod.consts) {
		decl := c.mod.consts[name]
		want, ok := c.pairs.constants[name]
		switch {
		case !ok:
			c.problem(decl.line, "constant %s is not paired with a backend value in wirePairs", name)
		case decl.value != want:
			c.problem(decl.line, "constant %s = %q, the backend writes %q", name, decl.value, want)
		}
	}
	for _, name := range sortedKeys(c.pairs.constants) {
		if c.mod.consts[name] == nil {
			c.problems = append(c.problems, fmt.Sprintf("wirePairs pairs constant %s, which wire.ts no longer declares", name))
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// The constants of a named string type of internal/domain, read from its source:
// the compiler has no list of them.
var (
	domainConstantsOnce   sync.Once
	domainConstantsByType map[string][]string
	domainConstantsErr    error
)

func domainConstants(typeName string) ([]string, error) {
	domainConstantsOnce.Do(func() {
		domainConstantsByType = map[string][]string{}
		files, err := filepath.Glob(filepath.Join("..", "..", "domain", "*.go"))
		if err != nil || len(files) == 0 {
			domainConstantsErr = fmt.Errorf("no source of internal/domain next to this package")
			return
		}
		fset := token.NewFileSet()
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				domainConstantsErr = err
				return
			}
			for _, decl := range file.Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || gen.Tok != token.CONST {
					continue
				}
				for _, spec := range gen.Specs {
					vs := spec.(*ast.ValueSpec)
					typ, ok := vs.Type.(*ast.Ident)
					if !ok {
						continue
					}
					for _, v := range vs.Values {
						if lit, ok := v.(*ast.BasicLit); ok && lit.Kind == token.STRING {
							s, _ := strconv.Unquote(lit.Value)
							domainConstantsByType[typ.Name] = append(domainConstantsByType[typ.Name], s)
						}
					}
				}
			}
		}
	})
	if domainConstantsErr != nil {
		return nil, domainConstantsErr
	}
	if len(domainConstantsByType[typeName]) == 0 {
		return nil, fmt.Errorf("no constant of that type in internal/domain")
	}
	return domainConstantsByType[typeName], nil
}

// ---- the tests ------------------------------------------------------------------

func readWireModule(t *testing.T) string {
	t.Helper()
	frontend, err := filepath.Abs(browserFrontend)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(frontend, "package.json")); os.IsNotExist(err) {
		t.Skip("there is no frontend at " + frontend)
	}
	src, err := os.ReadFile(filepath.Join(frontend, "lib", "wire.ts"))
	if err != nil {
		t.Fatal(err)
	}
	return string(src)
}

// The backend writes what the browser's types say it does: every field, its
// type, whether it can be left out or null, and every value of a fixed set, and
// nothing of the browser's has no counterpart.
func TestFrontendWireTypesMatchTheBackend(t *testing.T) {
	for _, problem := range checkFrontendWire(readWireModule(t), defaultWirePairs(), true, false) {
		t.Error(problem)
	}
}

// The strings the browser compares by value, the codes of two preflight warnings,
// are the ones the backend writes.
func TestFrontendWireConstantsMatchTheBackend(t *testing.T) {
	for _, problem := range checkFrontendWire(readWireModule(t), defaultWirePairs(), false, true) {
		t.Error(problem)
	}
}

// The check is only worth having if it fails: each case breaks one thing, in
// wire.ts or in what the backend writes, and expects the problem it names.
func TestFrontendWireCheckFailsOnDrift(t *testing.T) {
	src := readWireModule(t)

	// replace changes one line of wire.ts and says so when it is not there, so
	// that a case cannot pass because its edit found nothing to change.
	replace := func(t *testing.T, old, with string) string {
		t.Helper()
		if strings.Count(src, old) != 1 {
			t.Fatalf("the case edits %q, which is in wire.ts %d times and must be there once", old, strings.Count(src, old))
		}
		return strings.Replace(src, old, with, 1)
	}
	// without drops a pairing, as the backend's own change would: a value it no
	// longer writes, a struct that no longer has the field.
	type edit func(p *wirePairs)

	tests := []struct {
		name string
		src  func(t *testing.T) string // nil for wire.ts as it is
		pair edit
		want string // a substring of one problem
	}{
		{
			name: "a renamed field",
			src:  func(t *testing.T) string { return replace(t, "  funding_rate: string;", "  funding_rate_now: string;") },
			want: `ArbitrageLeg.funding_rate_now is not a field of ArbitrageLeg`,
		},
		{
			name: "a field the backend renamed",
			pair: func(p *wirePairs) { p.responses["Balance"] = reflect.TypeFor[renamedBalance]() },
			want: `Balance.currency is not a field of renamedBalance`,
		},
		{
			name: "a changed type: a decimal read as a number",
			src:  func(t *testing.T) string { return replace(t, "  long_leverage: string;", "  long_leverage: number;") },
			want: `Position.long_leverage is number, and Position.LongLeverage is string, as a decimal is written`,
		},
		{
			name: "a changed type: a number read as a string",
			src:  func(t *testing.T) string { return replace(t, "  steps_total: number;", "  steps_total: string;") },
			want: `Position.steps_total is string, and Position.StepsTotal is number`,
		},
		{
			name: "a changed type: a list read as one",
			src:  func(t *testing.T) string { return replace(t, "  rows: SimulationRow[];", "  rows: SimulationRow;") },
			want: `LoopSimulation.rows is SimulationRow, and LoopSimulation.Rows is a list`,
		},
		{
			name: "a changed type: a struct read as another",
			src: func(t *testing.T) string {
				return replace(t, "  next_payment: NextPaymentInfo;", "  next_payment: FullLoopInfo;")
			},
			want: `FundingArbitrage.next_payment is FullLoopInfo, and FundingArbitrage.NextPayment is NextPaymentInfo`,
		},
		{
			name: "a changed type: the backend's field became a number",
			pair: func(p *wirePairs) { p.responses["Balance"] = reflect.TypeFor[numericBalance]() },
			want: `Balance.total is string, and numericBalance.Total is number`,
		},
		{
			name: "a nullable decimal read as always there",
			src: func(t *testing.T) string {
				return replace(t, "  breakeven_hours: string | null;", "  breakeven_hours: string;")
			},
			want: `SimulationResult.breakeven_hours is string, and the backend writes null for SimulationResult.BreakevenHours`,
		},
		{
			name: "a field that is never null read as nullable",
			src: func(t *testing.T) string {
				return replace(t, "  funding_8h: string;", "  funding_8h: string | null;")
			},
			want: `SimulationResult.funding_8h says null, and the backend never writes null`,
		},
		{
			name: "a field the backend leaves out read as always there",
			src:  func(t *testing.T) string { return replace(t, "  opened_at?: string;", "  opened_at: string;") },
			want: `Position.opened_at is always there, and the backend leaves Position.OpenedAt out`,
		},
		{
			name: "a field the backend always writes read as optional",
			src: func(t *testing.T) string {
				return replace(t, "  stop_reason: StopReason;", "  stop_reason?: StopReason;")
			},
			want: `Position.stop_reason is optional, and the backend always writes Position.StopReason`,
		},
		{
			name: "a field the backend leaves out, read as null",
			src: func(t *testing.T) string {
				return replace(t, "  error_message?: string;", "  error_message?: string | null;")
			},
			want: `Position.error_message says null, and the backend leaves Position.ErrorMessage out`,
		},
		{
			name: "a removed constant: a value of a union the backend no longer writes",
			pair: func(p *wirePairs) {
				u := p.unions["PositionStatus"]
				u.values = slices.DeleteFunc(slices.Clone(u.values), func(v string) bool { return v == "partially_open" })
				p.unions["PositionStatus"] = u
			},
			want: `union PositionStatus lists "partially_open", which the backend does not write`,
		},
		{
			name: "an added constant: a value the backend writes and the union lacks",
			src:  func(t *testing.T) string { return replace(t, "  | \"timeout\"\n", "") },
			want: `the backend writes "timeout" for CloseReason, which the union lacks`,
		},
		{
			name: "a constant the backend added to its domain type",
			pair: func(p *wirePairs) {
				u := p.unions["CloseReason"]
				u.values = slices.DeleteFunc(slices.Clone(u.values), func(v string) bool { return v == "stop_loss" })
				p.unions["CloseReason"] = u
			},
			want: `domain.CloseReason has the constant "stop_loss"`,
		},
		{
			name: "an environment the backend writes and the union lacks",
			src: func(t *testing.T) string {
				return replace(t, `export type Env = "dev" | "ci" | "prod";`, `export type Env = "dev" | "prod";`)
			},
			want: `the backend writes "ci" for Env, which the union lacks`,
		},
		{
			name: "the session's user renamed in the API",
			src:  func(t *testing.T) string { return replace(t, "  user: SessionUser;", "  account: SessionUser;") },
			want: `Session.account is not a field of sessionView`,
		},
		{
			name: "a token in the session reply: a field the API does not write",
			src: func(t *testing.T) string {
				return replace(t, "  user: SessionUser;", "  user: SessionUser;\n  token: string;")
			},
			want: `Session.token is not a field of sessionView`,
		},
		{
			name: "a renamed value of a union",
			src:  func(t *testing.T) string { return replace(t, `  | "auto_close"`, `  | "autoclose"`) },
			want: `union CloseReason lists "autoclose", which the backend does not write`,
		},
		{
			name: "a changed string constant",
			src: func(t *testing.T) string {
				return replace(t, `PreflightIsolatedNoCapital = "isolated_no_capital"`, `PreflightIsolatedNoCapital = "isolated_without_capital"`)
			},
			want: `constant PreflightIsolatedNoCapital = "isolated_without_capital", the backend writes "isolated_no_capital"`,
		},
		{
			name: "a removed string constant",
			src: func(t *testing.T) string {
				return replace(t, `export const PreflightIsolatedNoCapital = "isolated_no_capital";`, "")
			},
			want: `wirePairs pairs constant PreflightIsolatedNoCapital, which wire.ts no longer declares`,
		},
		{
			name: "a request field the backend does not read",
			src: func(t *testing.T) string {
				return replace(t, "  margin_capital?: string;\n  target_spread_pct?", "  margin_capital?: string;\n  long_margin_mode?: string;\n  target_spread_pct?")
			},
			want: `CreatePositionRequest.long_margin_mode is not a field of createPositionRequest`,
		},
		{
			name: "a request field of another type",
			src: func(t *testing.T) string {
				return replace(t, "  max_hold_duration?: number;", "  max_hold_duration?: string;")
			},
			want: `CreatePositionRequest.max_hold_duration is string, and createPositionRequest.MaxHoldDuration is number`,
		},
		{
			name: "a type with no counterpart",
			src: func(t *testing.T) string {
				return src + "\nexport interface Invented {\n  id: string;\n}\n"
			},
			want: `interface Invented is not paired with a Go type`,
		},
		{
			name: "a pairing whose type is gone",
			src: func(t *testing.T) string {
				return replace(t, "export interface NextPaymentInfo {", "export interface NextPaymentGone {")
			},
			want: `wirePairs pairs interface NextPaymentInfo, which wire.ts no longer declares`,
		},
		{
			name: "a union with no counterpart",
			src:  func(t *testing.T) string { return src + "\nexport type Invented = \"a\" | \"b\";\n" },
			want: `union Invented is not paired with the backend's values`,
		},
		{
			name: "a union of another name over a named string type",
			src:  func(t *testing.T) string { return replace(t, "  status: PositionStatus;", "  status: SizeType;") },
			want: `Position.status is SizeType, and Position.Status is PositionStatus, not SizeType`,
		},
		{
			name: "something wire.ts may not hold: a function",
			src:  func(t *testing.T) string { return src + "\nexport function parse(x: string) { return x; }\n" },
			want: `is not something wire.ts may hold`,
		},
		{
			name: "something wire.ts may not hold: an enum",
			src:  func(t *testing.T) string { return src + "\nexport enum Kind { A }\n" },
			want: `wire.ts holds interfaces, unions of strings and string constants, and not "enum"`,
		},
		{
			name: "something wire.ts may not hold: a union of types in a field",
			src: func(t *testing.T) string {
				return replace(t, "  expires_at: string;", "  expires_at: string | number;")
			},
			want: `a field has one type, or that type or null`,
		},
	}

	// The control: with nothing changed there is nothing to find, so that every
	// case below fails for its own edit and not for something already wrong.
	if got := frontendWireProblems(src, defaultWirePairs()); len(got) > 0 {
		t.Fatalf("wire.ts as it is has problems, and no case below says anything: %v", got)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text := src
			if tt.src != nil {
				text = tt.src(t)
			}
			pairs := defaultWirePairs()
			if tt.pair != nil {
				tt.pair(&pairs)
			}
			problems := frontendWireProblems(text, pairs)
			for _, p := range problems {
				if strings.Contains(p, tt.want) {
					return
				}
			}
			t.Errorf("no problem says %q; the check found %d: %s", tt.want, len(problems), strings.Join(problems, "\n"))
		})
	}
}

// renamedBalance and numericBalance are what a backend change to domain.Balance
// would leave: a field renamed, a field of another type.
type renamedBalance struct {
	ExchangeID string          `json:"exchange_id"`
	Coin       string          `json:"coin"`
	Free       decimal.Decimal `json:"free"`
	Used       decimal.Decimal `json:"used"`
	Total      decimal.Decimal `json:"total"`
	UpdatedAt  time.Time       `json:"updated_at"`
}

type numericBalance struct {
	ExchangeID string          `json:"exchange_id"`
	Currency   string          `json:"currency"`
	Free       decimal.Decimal `json:"free"`
	Used       decimal.Decimal `json:"used"`
	Total      float64         `json:"total"`
	UpdatedAt  time.Time       `json:"updated_at"`
}
