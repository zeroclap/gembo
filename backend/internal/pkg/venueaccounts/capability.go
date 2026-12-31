package venueaccounts

import (
	"slices"

	"github.com/zeroclap/gembo/internal/domain"
)

// Capability is one thing that can be done with an account. Available says
// whether Gembo does it now; KeyAllows whether a stored key could, and is null
// where the venue does not say or no key was checked. The two differ for what
// moves money, which Gembo does inside a venue with a transfer key alone.
type Capability struct {
	Name      string `json:"name"`
	Available bool   `json:"available"`
	KeyAllows *bool  `json:"key_allows"`
	// Reason is why it is not available, or how it is limited, and Enable what
	// would make it so.
	Reason string `json:"reason,omitempty"`
	Enable string `json:"enable,omitempty"`
}

// The capabilities, in the order they are served.
const (
	SeeBalances    = "see_balances"
	SeeHistory     = "see_history"
	Trade          = "trade"
	MoveWallets    = "move_between_wallets"
	MoveToMaster   = "move_to_master"
	MoveFromMaster = "move_from_master"
	Withdraw       = "withdraw"
)

// Keys are the checks of what is stored for an account. A nil one is a key that
// has never been checked.
type Keys struct {
	Trading []*domain.KeyCheck
	Read    []*domain.KeyCheck
	// Master are those of the keys of the account's master account.
	Master []*domain.KeyCheck
	// Transfer is that of the account's transfer key, the one that moves money
	// (issue #384), and MasterTransfer that of its master account's.
	Transfer, MasterTransfer *domain.KeyCheck
}

// Covered are the venues whose wallets Gembo reads.
var Covered = []string{"aster", "binance", "bybit", "hyperliquid", "okx"}

// any reports whether one of the keys allows something: yes if one does, no if
// each is known not to, and null otherwise.
func anyAllows(keys []*domain.KeyCheck, permission func(domain.KeyCheck) *bool) *bool {
	known := len(keys) > 0
	for _, k := range keys {
		if k == nil || k.Status != domain.KeyCheckOK || permission(*k) == nil {
			known = false
			continue
		}
		if is(permission(*k)) {
			yes := true
			return &yes
		}
	}
	if !known {
		return nil
	}
	no := false
	return &no
}

const (
	atVenue = "Gembo does not move money out of a venue yet: make the move on the venue's own site."
	later   = "A later phase of issue #344 adds it."
	byHand  = "Gembo does not move money here: make the move on the venue's own site."
)

// Movers are the venues Gembo moves money within (exchanges.MoveVenues).
var Movers = []string{"binance", "bybit", "okx"}

// Capabilities says what can be done with an account that has these keys.
func Capabilities(a domain.VenueAccount, keys Keys) []Capability {
	own := append(append([]*domain.KeyCheck{}, keys.Trading...), keys.Read...)
	read := anyAllows(own, func(c domain.KeyCheck) *bool { return c.Read })
	trade := anyAllows(keys.Trading, func(c domain.KeyCheck) *bool { return c.Trade })
	wallets := anyAllows(own, func(c domain.KeyCheck) *bool { return c.MoveWallets })
	accounts := func(c domain.KeyCheck) *bool { return c.MoveAccounts }
	withdraw := func(c domain.KeyCheck) *bool { return c.Withdraw }

	sees := func(name string) Capability {
		c := Capability{Name: name, Available: is(read), KeyAllows: read}
		switch {
		case len(own) == 0:
			c.Reason, c.Enable = "No key of this account is stored.", "Add a read-only key of it (gembo accounts keys add)."
		case not(read):
			c.Reason, c.Enable = "The key may not read.", "Give the key leave to read at the venue, or add a read-only key."
		case read == nil:
			c.Reason, c.Enable = "No key of this account has passed its check.", "Check the key (gembo credentials check)."
		}
		return c
	}
	history := sees(SeeHistory)
	if history.Available && a.ExchangeID == "bybit" && a.Kind == domain.VenueAccountSub {
		history.Reason = "Bybit lists withdrawals to a master account's key only, and a sub-account has none."
	}

	trading := Capability{Name: Trade, Available: is(trade), KeyAllows: trade}
	switch {
	case len(keys.Trading) == 0:
		trading.Reason, trading.Enable = "No trading credential of this account is stored.", "Add one (gembo credentials add)."
	case not(trade):
		trading.Reason, trading.Enable = "The key may not trade.", "Replace it with a key that may."
	case trade == nil:
		trading.Reason = "The venue has not said whether the key may trade; Gembo uses it all the same."
	}

	// sends says what Gembo does with a transfer key that the venue passed.
	sends := func(name string, allows *bool, key *domain.KeyCheck, whose string) Capability {
		c := Capability{Name: name, KeyAllows: allows}
		switch {
		case !slices.Contains(Movers, a.ExchangeID):
			c.Reason = byHand
		case key == nil:
			c.Reason, c.Enable = "No transfer key of "+whose+" is stored.", "Add one (gembo accounts transfer-keys add)."
		default:
			c.Available = true
		}
		return c
	}
	moves := sends(MoveWallets, wallets, keys.Transfer, "this account")
	out := []Capability{sees(SeeBalances), history, trading, moves}
	if a.Kind == domain.VenueAccountSub {
		// A sub-account's own key is only ever let send towards the master account.
		both := append(append([]*domain.KeyCheck{}, own...), keys.Master...)
		// Binance moves money between accounts by the master's key alone; the
		// other two let a sub-account's own key send towards the master.
		to := keys.Transfer
		if to == nil || a.ExchangeID == "binance" {
			to = keys.MasterTransfer
		}
		whose := "this account or its master account"
		if a.ExchangeID == "binance" {
			whose = "its master account"
		}
		out = append(out,
			sends(MoveToMaster, anyAllows(both, accounts), to, whose),
			sends(MoveFromMaster, anyAllows(keys.Master, accounts), keys.MasterTransfer, "its master account"))
	}
	w := Capability{Name: Withdraw, KeyAllows: anyAllows(append(own, keys.Master...), withdraw), Reason: atVenue, Enable: later}
	if a.Kind == domain.VenueAccountSub && len(keys.Master) == 0 && not(w.KeyAllows) {
		w.Reason = "A withdrawal leaves from the master account, of which no key is stored. " + atVenue
	}
	return append(out, w)
}
