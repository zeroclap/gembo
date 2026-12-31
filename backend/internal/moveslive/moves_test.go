//go:build private_moves

package moveslive

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/moveplan"
	"github.com/zeroclap/gembo/internal/pkg/moves"
	"github.com/zeroclap/gembo/internal/pkg/transferguard"
	"github.com/zeroclap/gembo/internal/pkg/transferkey"
	"github.com/zeroclap/gembo/internal/pkg/transferkey/unseal"
	walletmanager "github.com/zeroclap/gembo/internal/service/wallet-manager"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

const (
	coin = "USDT"
	// most is the cap of every move of the test, under the ci ceilings.
	most  = "5"
	owner = "private-moves"
	// arrival bounds how long a move may take to be seen as arrived.
	arrival = 2 * time.Minute
)

type venues struct{}

func (venues) Mover(key domain.CredentialKey, g *transferguard.Guard) (base.InternalMover, error) {
	return exchanges.NewInternalMover(slog.Default(), key, g)
}

func (venues) Reader(key domain.CredentialKey) (base.AccountReader, error) {
	return exchanges.NewAccountReader(slog.Default(), key)
}

// TestPrivateMoves moves a small amount of USDT from the wallet money lands in to
// the trading wallet and back, and from a sub-account to its master account and
// back when one is configured, through the plan, the transfer guard and
// wallet-manager, with real keys (issue #384). See README.md.
func TestPrivateMoves(t *testing.T) {
	named := strings.FieldsFunc(os.Getenv("MOVES_VENUES"), func(r rune) bool { return r == ',' || r == ' ' })
	if len(named) == 0 {
		t.Fatalf("MOVES_VENUES names no venue (of %s)", strings.Join(exchanges.MoveVenues, ", "))
	}
	amount := decimal.RequireFromString("1")
	if v := os.Getenv("MOVES_AMOUNT"); v != "" {
		var err error
		if amount, err = decimal.NewFromString(v); err != nil || !amount.IsPositive() || amount.GreaterThan(decimal.RequireFromString(most)) {
			t.Fatalf("MOVES_AMOUNT is a positive amount of %s of %s at most", most, coin)
		}
	}
	for _, venue := range named {
		t.Run(venue, func(t *testing.T) { roundTrips(t, venue, amount) })
	}
}

type account struct {
	domain.VenueAccount
	key    domain.CredentialKey
	reader base.AccountReader
}

// connect asks the venue whose key the variables with prefix hold.
func connect(t *testing.T, venue, prefix string, required bool) *account {
	t.Helper()
	key := domain.CredentialKey{
		ExchangeID: venue, APIKey: os.Getenv(prefix + "_API_KEY"), APISecret: os.Getenv(prefix + "_API_SECRET"),
		Passphrase: os.Getenv(prefix + "_PASSPHRASE"),
	}
	if key.APIKey == "" || key.APISecret == "" {
		if required {
			t.Fatalf("%s_API_KEY and %s_API_SECRET are not set", prefix, prefix)
		}
		return nil
	}
	reader, err := exchanges.NewAccountReader(slog.Default(), key)
	if err != nil {
		t.Fatal(err)
	}
	info, err := reader.InspectKey(context.Background())
	if err != nil {
		t.Fatalf("%s: %s", prefix, base.ReadProblem(err))
	}
	if info.Withdraw == nil || *info.Withdraw {
		t.Fatalf("%s: a transfer key must be one that cannot withdraw", prefix)
	}
	a := &account{VenueAccount: domain.VenueAccount{
		UserID: owner, ExchangeID: venue, VenueUID: info.AccountUID, Kind: info.Kind, ParentUID: info.ParentUID,
		VenueName: os.Getenv(prefix + "_NAME"), Label: prefix,
	}, key: key, reader: reader}
	t.Logf("%s: kind %q, permissions %v, ip restricted %v", prefix, info.Kind, info.Permissions, info.IPRestricted != nil && *info.IPRestricted)
	return a
}

func roundTrips(t *testing.T, venue string, amount decimal.Decimal) {
	prefix := "MOVES_" + strings.ToUpper(venue)
	main := connect(t, venue, prefix, true)
	sub := connect(t, venue, prefix+"_SUB", false)

	public, private, err := transferkey.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := transferkey.NewSealer(public)
	if err != nil {
		t.Fatal(err)
	}
	opener, err := unseal.New(private)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s := storetest.NewMoves()
	s.Users[owner] = domain.User{ID: owner, CanMoveFunds: true}
	accounts := []*account{main}
	if sub != nil {
		accounts = append(accounts, sub)
	}
	for i, a := range accounts {
		saved, err := s.SaveVenueAccount(ctx, a.VenueAccount)
		if err != nil {
			t.Fatal(err)
		}
		saved.VenueName = a.VenueName
		a.VenueAccount = *saved
		id := []string{"key-main", "key-sub"}[i]
		sealed, err := sealer.Seal(transferkey.Binding{ID: id, UserID: owner, AccountID: a.ID, ExchangeID: venue},
			transferkey.Secrets{APIKey: a.key.APIKey, APISecret: a.key.APISecret, Passphrase: a.key.Passphrase})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CreateTransferKey(ctx, &domain.TransferKey{
			ID: id, UserID: owner, AccountID: a.ID, ExchangeID: venue, VenueUID: a.VenueUID, Sealed: sealed,
		}); err != nil {
			t.Fatal(err)
		}
	}
	cap := decimal.RequireFromString(most)
	day := cap.Mul(decimal.NewFromInt(4))
	if err := s.SetTransferLimits(ctx, owner, domain.TransferLimits{
		Coin: coin, PerTransfer: cap, PerDay: day, PerDestinationPerDay: day, InTransit: cap,
	}); err != nil {
		t.Fatal(err)
	}
	guard := transferguard.New(transferguard.Settings{
		Env: config.EnvCI, Mode: transferguard.ModeLive, InternalMoves: true,
		Ceilings: map[string]config.TransferCaps{coin: {PerTransfer: cap, PerDay: day, PerDestinationPerDay: day, InTransit: cap}},
	})
	manager := walletmanager.New(s, opener, venues{}, guard, slog.Default())

	// The wallet money lands in, where each round trip starts and ends.
	landing := domain.WalletFunding
	if venue == "binance" {
		landing = domain.WalletSpot
	}
	move := func(from, to *account, fromWallet, toWallet string) {
		t.Helper()
		snapshot := func(a *account) domain.AccountSnapshot {
			return domain.AccountSnapshot{AccountID: a.ID, Wallets: a.reader.Wallets(ctx)}
		}
		planned := []moveplan.Account{{VenueAccount: from.VenueAccount, Name: from.Label, Snapshot: snapshot(from)}}
		if to.ID != from.ID {
			planned = append(planned, moveplan.Account{VenueAccount: to.VenueAccount, Name: to.Label, Snapshot: snapshot(to)})
		}
		plan := moveplan.Make(moveplan.Input{
			Coin: coin, Amount: amount, FromID: from.ID, FromWallet: fromWallet, ToID: to.ID, ToWallet: toWallet,
			Send: true, Accounts: planned, Now: time.Now(),
		})
		if !plan.Possible {
			t.Fatalf("no plan from %s %s to %s %s: %v", from.Label, fromWallet, to.Label, toWallet, plan.Blockers)
		}
		byID := map[string]domain.VenueAccount{from.ID: from.VenueAccount, to.ID: to.VenueAccount}
		if main.ID != from.ID && main.ID != to.ID {
			byID[main.ID] = main.VenueAccount
		}
		steps, err := moves.SendSteps(plan.Steps, byID, func(id string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		stored, err := s.ChangeTransfers(ctx, owner, func([]domain.Transfer) ([]domain.Transfer, error) {
			tr := domain.Transfer{
				Coin: coin, Amount: amount, Status: domain.TransferWaiting, CreatedAt: now, Steps: plan.Steps,
				From: domain.TransferEnd{AccountID: from.ID, ExchangeID: venue, Wallet: fromWallet},
				To:   domain.TransferEnd{AccountID: to.ID, ExchangeID: venue, Wallet: plan.To.Wallet},
				Send: &domain.Send{Steps: steps},
			}
			moves.Approve(&tr, now)
			return []domain.Transfer{tr}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		id := stored[0].ID
		for deadline := now.Add(arrival); ; time.Sleep(time.Second) {
			if err := manager.Advance(ctx, owner); err != nil {
				t.Log(err)
			}
			got, err := s.GetTransfer(ctx, owner, id)
			if err != nil || got == nil {
				t.Fatal(got, err)
			}
			if got.Status == domain.TransferCredited {
				t.Logf("moved %s %s from %s %s to %s %s in %d step(s)", amount, coin, from.Label, fromWallet, to.Label, toWallet, len(got.Send.Steps))
				return
			}
			if got.Send.State == domain.SendStopped || time.Now().After(deadline) {
				for _, e := range got.Send.Events {
					t.Logf("step %d %s %s", e.Step, e.Kind, e.Detail)
				}
				t.Fatalf("the move did not arrive: %s %s. Look at the venue: %s may have left %s %s",
					got.Send.State, got.Send.Reason, amount, from.Label, fromWallet)
			}
		}
	}

	move(main, main, landing, domain.WalletTrading)
	move(main, main, domain.WalletTrading, landing)
	if sub != nil {
		move(sub, main, landing, landing)
		move(main, sub, landing, landing)
	}
}
