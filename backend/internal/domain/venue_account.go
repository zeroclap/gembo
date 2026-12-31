package domain

import (
	"encoding/json"
	"time"

	"github.com/shopspring/decimal"
)

// Accounts at the venues, the keys of each, and what they hold and moved (issue
// #374, phase 1 of #344). An account is what a venue calls one: it stays the same
// while its keys are replaced.

// VenueAccountKind is what kind of account the venue says one is.
type VenueAccountKind string

const (
	VenueAccountUnknown VenueAccountKind = "unknown" // the venue does not say
	VenueAccountMaster  VenueAccountKind = "master"
	VenueAccountSub     VenueAccountKind = "sub"
	VenueAccountWallet  VenueAccountKind = "wallet" // an on-chain wallet: Aster, Hyperliquid
)

// FactSource says where a fact about an account comes from.
type FactSource string

const (
	FactFromVenue FactSource = "venue"  // the venue said so
	FactStated    FactSource = "stated" // the user said so, and no venue confirmed it
)

// VenueAccount is one account of a user at a venue. VenueUID is the venue's own
// id of it: account data, never logged, and masked wherever it is shown.
type VenueAccount struct {
	ID         string
	UserID     string
	ExchangeID string
	VenueUID   string
	Kind       VenueAccountKind
	KindSource FactSource // empty while the kind is unknown
	// ParentUID is the venue's id of the master account of a sub-account.
	ParentUID    string
	ParentSource FactSource
	Label        string
	// VenueName is how the venue names the account where its transfers go by name
	// (a Binance sub-account's email, an OKX one's name), as the user states it.
	// Account data: never logged, masked where it is shown.
	VenueName string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// KeyInfo is what a venue says about a key. A nil permission is one the venue
// does not state: it is never taken for a yes or a no.
type KeyInfo struct {
	AccountUID string
	Kind       VenueAccountKind // empty when the venue does not say
	ParentUID  string

	Read         *bool
	Trade        *bool // orders on the contracts Gembo trades
	MoveWallets  *bool // between the account's own wallets
	MoveAccounts *bool // between a master account and its sub-accounts
	Withdraw     *bool
	Permissions  []string // the venue's own names of what it allows

	IPRestricted *bool
	ExpiresAt    *time.Time
}

// KeyCheckStatus is how a check of a key ended.
type KeyCheckStatus string

const (
	KeyCheckOK        KeyCheckStatus = "ok"
	KeyCheckFailed    KeyCheckStatus = "failed"    // the venue refused the key, or did not answer
	KeyCheckUnchecked KeyCheckStatus = "unchecked" // nobody has asked yet
	KeyCheckNotStated KeyCheckStatus = "not_stated"
)

// KeyCheck is the stored result of asking a venue about a key. It holds neither
// the key nor the venue's id of the account.
type KeyCheck struct {
	Status    KeyCheckStatus `json:"status"`
	Reason    string         `json:"reason,omitempty"` // why it is not ok
	CheckedAt time.Time      `json:"checked_at"`

	Read         *bool    `json:"read"`
	Trade        *bool    `json:"trade"`
	MoveWallets  *bool    `json:"move_wallets"`
	MoveAccounts *bool    `json:"move_accounts"`
	Withdraw     *bool    `json:"withdraw"`
	Permissions  []string `json:"permissions"`

	IPRestricted *bool      `json:"ip_restricted"`
	ExpiresAt    *time.Time `json:"expires_at"`
	Warnings     []string   `json:"warnings"`
}

// VenueAccountKey is a read-only key of an account, kept apart from the trading
// credentials so that no trading process can take one. Like a credential's, its
// secrets are never encoded to JSON.
type VenueAccountKey struct {
	ID         string
	UserID     string
	AccountID  string
	ExchangeID string
	Title      string
	APIKey     string
	APISecret  string
	Passphrase string
	Check      *KeyCheck
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Key returns what a venue client for k is built from.
func (k VenueAccountKey) Key() CredentialKey {
	return CredentialKey{ExchangeID: k.ExchangeID, APIKey: k.APIKey, APISecret: k.APISecret, Passphrase: k.Passphrase}
}

// WalletAmount is what a wallet holds of one coin. Free is null where the venue
// does not say how much of it may be moved.
type WalletAmount struct {
	Coin  string              `json:"coin"`
	Total decimal.Decimal     `json:"total"`
	Free  decimal.NullDecimal `json:"free"`
}

// The wallets Gembo names. A venue has some of them.
const (
	WalletFunding = "funding"
	WalletSpot    = "spot"
	WalletTrading = "trading" // what the perpetuals are margined from
)

// Wallet is one wallet of an account as it was last read. A wallet that has not
// been read has no amounts and says why: it is never one that holds nothing.
type Wallet struct {
	Name    string         `json:"name"`
	Amounts []WalletAmount `json:"amounts"`
	ReadAt  *time.Time     `json:"read_at"`
	// Problem is why the last read of it failed; empty when it did not.
	Problem string `json:"problem,omitempty"`
}

// WalletFreshFor is how old a reading of a wallet may be. One that is older
// counts as unknown.
const WalletFreshFor = 3 * time.Minute

// Known reports whether the wallet's amounts can be relied on at now.
func (w Wallet) Known(now time.Time) bool {
	return w.ReadAt != nil && now.Sub(*w.ReadAt) <= WalletFreshFor
}

// DepositAddress is an address of an account at which a coin arrives. Chain is
// the venue's own name of the network, and Contract its token contract, whole or
// its ending, where the venue states one.
type DepositAddress struct {
	Coin     string `json:"coin"`
	Chain    string `json:"chain"`
	Contract string `json:"contract,omitempty"`
	Address  string `json:"address"`
	Tag      string `json:"tag,omitempty"`
}

// AccountSnapshot is what account-data-collector last read of an account. It is
// kept in Redis: the venue is the system of record.
type AccountSnapshot struct {
	AccountID  string   `json:"account_id"`
	ExchangeID string   `json:"exchange_id"`
	Wallets    []Wallet `json:"wallets"`

	Addresses        []DepositAddress `json:"addresses"`
	AddressesReadAt  *time.Time       `json:"addresses_read_at"`
	AddressesProblem string           `json:"addresses_problem,omitempty"`

	// MovementProblems says, by kind, why the last read of movements failed.
	MovementProblems map[MovementKind]string `json:"movement_problems,omitempty"`
}

// CoinNetwork is one network a venue moves a coin over, as the venue states it.
type CoinNetwork struct {
	Coin     string `json:"coin"`
	Chain    string `json:"chain"`              // the venue's own name
	Contract string `json:"contract,omitempty"` // whole, or its ending
	Deposit  bool   `json:"deposit"`
	Withdraw bool   `json:"withdraw"`
	// WithdrawFee is the fixed fee in the coin and WithdrawFeeRate the part of the
	// amount taken on top of it. Null where the venue states none.
	WithdrawFee     decimal.NullDecimal `json:"withdraw_fee"`
	WithdrawFeeRate decimal.NullDecimal `json:"withdraw_fee_rate"`
	WithdrawMin     decimal.NullDecimal `json:"withdraw_min"`
	WithdrawMax     decimal.NullDecimal `json:"withdraw_max"`
	DepositMin      decimal.NullDecimal `json:"deposit_min"`
	NeedsTag        bool                `json:"needs_tag"`
}

// VenueNetworks is every network of the coins Gembo follows on one venue.
type VenueNetworks struct {
	ExchangeID string        `json:"exchange_id"`
	Networks   []CoinNetwork `json:"networks"`
	ReadAt     time.Time     `json:"read_at"`
}

// MovementKind says what a movement is. Each kind is read, and its coverage kept,
// on its own: a key may be allowed to read one and not another.
type MovementKind string

const (
	MovementDeposit    MovementKind = "deposit"
	MovementWithdrawal MovementKind = "withdrawal"
	MovementWallet     MovementKind = "wallet"  // between two wallets of the account
	MovementAccount    MovementKind = "account" // to or from another account at the venue
)

// MovementKinds is every kind, in the order they are read and shown.
var MovementKinds = []MovementKind{MovementDeposit, MovementWithdrawal, MovementWallet, MovementAccount}

// MovementStatus is how far a movement has come, in Gembo's words.
type MovementStatus string

const (
	MovementPending MovementStatus = "pending"
	MovementDone    MovementStatus = "done"
	MovementFailed  MovementStatus = "failed"
)

// Final reports whether the status can no longer change.
func (s MovementStatus) Final() bool { return s == MovementDone || s == MovementFailed }

// Movement is money that went into, out of or around an account, as the venue
// lists it, whoever made it.
type Movement struct {
	ID         string       `json:"id"`
	UserID     string       `json:"-"`
	AccountID  string       `json:"account_id"`
	ExchangeID string       `json:"exchange_id"`
	Kind       MovementKind `json:"kind"`
	VenueID    string       `json:"venue_id"`
	Coin       string       `json:"coin"`
	// Amount is what moved, never negative; FromWallet and ToWallet say where. An
	// empty one is outside the account, or not stated.
	Amount     decimal.Decimal     `json:"amount"`
	FromWallet string              `json:"from_wallet,omitempty"`
	ToWallet   string              `json:"to_wallet,omitempty"`
	Fee        decimal.NullDecimal `json:"fee"` // null when the venue states none
	FeeCoin    string              `json:"fee_coin,omitempty"`

	Chain   string `json:"chain,omitempty"` // the venue's own name of the network
	Address string `json:"address,omitempty"`
	Tag     string `json:"tag,omitempty"`
	TxID    string `json:"tx_id,omitempty"`

	Status      MovementStatus `json:"status"`
	VenueStatus string         `json:"venue_status,omitempty"`
	At          time.Time      `json:"at"`
	// Purpose is what the operator said the move was for. No venue knows it, and
	// reading the movement again leaves it.
	Purpose string          `json:"purpose,omitempty"`
	Raw     json.RawMessage `json:"-"`
}

// TradingChange is what the movement did to the wallet the perpetuals are
// margined from, and false when it did not touch it.
func (m Movement) TradingChange() (decimal.Decimal, bool) {
	switch {
	case m.ToWallet == WalletTrading && m.FromWallet != WalletTrading:
		return m.Amount, true
	case m.FromWallet == WalletTrading && m.ToWallet != WalletTrading:
		return m.Amount.Neg(), true
	}
	return decimal.Zero, false
}

// MovementSpan is a span of one kind of an account's movements that was read
// whole. An account has several when something was missed between them.
type MovementSpan struct {
	AccountID string       `json:"account_id"`
	Kind      MovementKind `json:"kind"`
	From      time.Time    `json:"from"`
	To        time.Time    `json:"to"`
}

// MovementFilter narrows a list of movements. Zero fields do not.
type MovementFilter struct {
	AccountID string
	Kind      MovementKind
	Coin      string
	From, To  time.Time // From <= at < To
	Limit     int
}
