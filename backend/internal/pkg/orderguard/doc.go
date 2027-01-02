// Package orderguard is the one check that every order and margin call passes
// before anything is sent to a venue (issue #66).
//
// An order reaches a venue only through a *Client, which the exchanges factory
// puts around every private adapter. What a Client sends:
//
//   - Nothing, when it has no Guard. That is every process that only reads.
//   - Nothing, unless the mode is live, and every automatic path that the call
//     came from is switched on. The caller names its path with WithPath; a call
//     that names none is refused.
//   - A reduce-only close, or an addition of margin, on that alone. The kill
//     switch, a user's pause and the caps never hold back a close.
//   - An order that opens or increases exposure, and the margin mode and
//     leverage that go with it, only if Guard.Approve approved it. Approve
//     checks the kill switch, the pause of the user whose request it is (issue
//     #398) and the caps for all the calls of one request before any of them is
//     sent, so that a pair is approved whole or not at all. Each approval is
//     used once.
//
// Removal of margin is always refused: it raises a leg's leverage, and the
// guard cannot check that against the leverage cap.
//
// In dry_run Approve and AllowReduce run the same checks and then refuse with
// RuleDryRun, so a caller records what it would have sent. Reads (positions,
// balances, order status) are not held back in any mode.
//
// What the caps measure:
//
//   - Notional is contracts x contract size x the price of the venue's ticker in
//     the market store, as internal/pkg/ordersize judges it. A new order is
//     refused when that ticker is missing or stale.
//   - Money is counted one for one across coins: a contract priced in USDC (HYPE
//     on Hyperliquid) is held against the same caps as a USDT one.
//   - Exposure already open is what Gembo's position records say, not what the
//     venue says, valued at the ticker price, else at the entry price. A failed
//     position is not counted.
//   - The daily realized loss is the price P&L of the reduce-only fills that
//     Gembo sent, gains netted, per UTC day. Fees, funding, liquidations and
//     closes made outside Gembo are not in it (issue #69).
//
// A refusal is read by the user whose request it is. What a cap counts over all
// users (the day's loss, a venue's notional, the open positions, the exposure
// that cannot be priced) is not in it: the figures go to the log, and staff read
// what is in use through the admin API (issue #398).
//
// What it does not do:
//
//   - An approval reserves nothing against the caps. position-manager decides
//     and sends one request at a time, on one goroutine; a second sender would
//     need reservations.
//   - The kill switch and the pause are read when a request is approved, not
//     again when each call of it is sent.
//   - The leverage cap bounds the leverage Gembo asks for. It does not read back
//     what the venue applied.
package orderguard
