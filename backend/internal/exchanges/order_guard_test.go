package exchanges

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// These tests are for issue #66: no client that can send an order or a margin
// call leaves the factory without the order guard around it.

// privateVenues is every venue the factory builds a private client for.
var privateVenues = []string{"aster", "binance", "bybit", "hyperliquid", "okx", "whitebit"}

func TestFactoryReturnsOnlyGuardedClients(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	for _, venue := range privateVenues {
		t.Run(venue, func(t *testing.T) {
			ex, err := NewPrivateExchangeFromCredential(logger, domain.ExchangeCredential{
				ID: "c1", ExchangeID: venue, APIKey: "test-key", APISecret: "test-secret", Passphrase: "test-phrase",
			}, nil)
			if err != nil {
				t.Fatalf("NewPrivateExchangeFromCredential: %v", err)
			}
			if _, ok := ex.(*orderguard.Client); !ok {
				t.Fatalf("the factory returned %T, not a guarded client", ex)
			}
			// The guard matches an approval to a client by this.
			if ex.ID() != venue {
				t.Errorf("ID() = %q, want %q", ex.ID(), venue)
			}
			wantNothingSent(t, ex)
		})
	}
}

// wantNothingSent calls everything that sends something. The context is already
// cancelled, so that a client that did try would not reach a venue.
func wantNothingSent(t *testing.T, ex base.PrivateExchange) {
	t.Helper()
	ctx, cancel := context.WithCancel(orderguard.WithPath(context.Background(), orderguard.PathOperator))
	cancel()
	const symbol = "BTC/USDT:USDT"
	calls := map[string]func() error{
		"CreateMarketOrder": func() error {
			_, err := ex.CreateMarketOrder(ctx, symbol, domain.OrderSideBuy, 1, "g00000000000000000000000000000001")
			return err
		},
		"CloseMarketOrder": func() error {
			_, err := ex.CloseMarketOrder(ctx, symbol, domain.OrderSideSell, 1, "g00000000000000000000000000000002")
			return err
		},
		"SetMarginMode": func() error { return ex.SetMarginMode(ctx, symbol, "isolated", 1) },
		"TransferIsolatedMargin": func() error {
			return ex.TransferIsolatedMargin(ctx, symbol, domain.PositionSideLong, 1)
		},
	}
	for name, call := range calls {
		refusal, ok := orderguard.AsRefusal(call())
		if !ok || refusal.Rule != orderguard.RuleReadOnly {
			t.Errorf("%s was not refused as read-only: %v", name, refusal)
		}
	}
}

// A venue added to the factory has to be added to the test above.
func TestEveryPrivateVenueIsCovered(t *testing.T) {
	file := parseGoFile(t, "factory.go")
	var cases []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "newPrivateAdapter" {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			if clause, ok := n.(*ast.CaseClause); ok {
				for _, expr := range clause.List {
					if lit, ok := expr.(*ast.BasicLit); ok {
						v, err := strconv.Unquote(lit.Value)
						if err != nil {
							t.Fatalf("unquote %s: %v", lit.Value, err)
						}
						cases = append(cases, v)
					}
				}
			}
			return true
		})
	}
	slices.Sort(cases)
	if !slices.Equal(cases, privateVenues) {
		t.Errorf("the factory builds private clients for %v, the guard test covers %v", cases, privateVenues)
	}
}

// The unguarded adapter has one way out of this package, and API keys are handed
// to an adapter in two places only: the factory, and exchange-probe, which wraps
// what it checks in a read-only guard.
func TestNothingElseBuildsAClientWithKeys(t *testing.T) {
	var adapterCalls, withKey []string
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		for _, decl := range parseGoFile(t, path).Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch f := call.Fun.(type) {
				case *ast.Ident:
					if f.Name == "newPrivateAdapter" {
						adapterCalls = append(adapterCalls, rel+" "+fn.Name.Name)
					}
				case *ast.SelectorExpr:
					if f.Sel.Name == "WithAPIKey" && !slices.Contains(withKey, rel) {
						withKey = append(withKey, rel)
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the module: %v", err)
	}

	// NewAccountReader and NewInternalMover hide the adapter: see
	// TestAnAccountReaderIsNoTradingClient and TestAnInternalMoverIsNoTradingClient.
	want := []string{
		"internal/exchanges/account_reader.go NewAccountReader",
		"internal/exchanges/factory.go NewPrivateExchangeFromCredential",
		"internal/exchanges/internal_mover.go NewInternalMover",
	}
	slices.Sort(adapterCalls)
	if !slices.Equal(adapterCalls, want) {
		t.Errorf("newPrivateAdapter is called from %v, want %v", adapterCalls, want)
	}
	slices.Sort(withKey)
	want = []string{"cmd/exchange-probe/main.go", "internal/exchanges/factory.go"}
	if !slices.Equal(withKey, want) {
		t.Errorf("API keys are given to an adapter in %v, want %v: anything new must go through the factory", withKey, want)
	}
}

func parseGoFile(t *testing.T, path string) *ast.File {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return file
}
