// The wire types of the browser (issue #274, task 3 of epic #270): what the
// API's replies and requests look like, as the app reads them. The app is a
// client of the API and links none of the backend's code, so each type holds
// only the fields a screen reads, under the JSON name and with the type that
// the backend's internal/domain (or the API's own view of it) gives it.
//
// Nothing here is checked by the compiler against the backend. The backend's own
// tests do it, in internal/service/api (frontend_wire_test.go), which reads this
// file and fails on a field name, a type, an optional or nullable field or a
// value of a union or constant that the backend does not write, and on a type,
// union or constant that has no counterpart there. They run in the backend job,
// so a backend change that breaks the browser fails there, and a change to this
// file runs that job. Add a field here only with the name and type the backend
// writes, and do not rename one without changing the API.
//
// What the test can read is a small part of TypeScript, so this file holds
// nothing else, and anything it does not understand is a failure and not a
// skip:
//
//   - `export interface Name { field: type; field?: type; }`, with at most one
//     type parameter (the envelope's);
//   - `export type Name = "a" | "b";`, a union of strings, for a value the
//     backend draws from a fixed set;
//   - `export const Name = "value";`, a string the app compares by value;
//   - a type is string, number, boolean, unknown, a name declared here, or `T[]`
//     of one of those, alone or in a union with `null`.
//
// Not here yet: the messages of the live feed (/v1/arbitrage/ws), which
// hooks/use-arbitrage-websocket.ts reads and #278 rebuilds. They join this file
// with that task, so that what the app subscribes with is checked too.
//
// How a Go field reads here: a decimal is a string, as the backend writes it
// (never a number, which would round it), and a decimal that may be null is
// `string | null`. A time is an RFC 3339 string. A pointer, a nullable decimal
// or an interface without `omitempty` is `| null`; with `omitempty` the field is
// absent and is written `field?:` with no null. A list is `T[]`.
//
// The app shows what the API serves. It does no arithmetic on figures and does
// not decide what one means (sizing, edges, permissions and the order guard are
// the API's and position-manager's), so a figure it needs is a field the API
// serves, and a missing one is a change to the API. A figure the API cannot say
// is null in its reply, and the app shows it as a dash and never as 0.
//
// Exceptions to that rule, as of this change, are the code that still computes
// with figures. Each is named with what it computes, and the task of #270 that
// replaces it with what the API serves:
//
//   components/pair-command.tsx: scales the funding rates and spreads of an
//     opportunity to percent, makes a row for each direction by negating them,
//     and sorts the rows by them. The API serves a row for a pair, not a
//     direction, and ranks it its own way. #277 rebuilds the list on the API's
//     pages and one rule for ranking.
//   components/arbitrage/arbitrage-top-bar.tsx: normalises each leg's funding
//     rate to 8 h and subtracts them, takes a price spread from the two tickers
//     when the opportunity is not there, and signs the spread by direction. The
//     opportunity serves net_rate_8h and the spread. #277.
//   components/arbitrage/metric-cards.tsx: reads a leg's rate as a number for its
//     sign and colour. #277.
//   components/arbitrage/open-position-panel.tsx: the number of steps, the
//     margin a size needs and the least size, while the operator types, and the
//     breakeven of a simulation shown in hours. The preflight serves steps,
//     required_base_qty and the limits, and the simulation breakeven_hours. #280.
//   components/arbitrage/simulation-dialog.tsx: scales a simulation's percent
//     and reads the sign of its payments. #280.
//   components/arbitrage/active-position.tsx, position-history.tsx,
//     activity-timeline.tsx: add up a position's P&L from its legs, fees and
//     funding, and read its margin ratio as a number. The API serves a position's P&L (GET /v1/positions/{id}/pnl). #279
//     and #283.
//   components/arbitrage/shared.tsx, lib/format.ts: format a decimal string for
//     display by way of a JavaScript number, which rounds it, and read its sign
//     the same way. A formatter that keeps the string whole replaces them. #277.
//   components/dashboard/pnl-section.tsx, ongoing-activities.tsx: add up and sign
//     the sample figures of the dashboard's mock, which are no API figure. They
//     go with the mock, when the dashboard shows the API's P&L. #283.

// ---------------------------------------------------------------------------
// The envelope
// ---------------------------------------------------------------------------

// The one place where the module holds more than a screen reads: the envelope is
// kept whole, as served. An error keeps its code and its details and is never
// flattened to its message, the time of the reply is the API's, and the cursor
// of a page is passed back as it came (the CLI does the same). The screens that
// tell a refusal from a failure, and read a list by pages, are #277 and #281.

/** A refusal or failure as the API serves it: a code to act on and a message. */
export interface ApiError {
  code: string;
  message: string;
  /** What failed, item by item, in the shape the preflight uses. */
  details?: OpenPreflightIssue[];
}

/** Every reply, as served: data or error, and the time the API answered. */
export interface ApiResponse<T> {
  data: T;
  error: ApiError | null;
  ts: string;
  /** Where the page after this one starts: the cursor of a list read by pages. */
  next?: string;
}

// ---------------------------------------------------------------------------
// Values the backend draws from a fixed set
// ---------------------------------------------------------------------------

export type ArbitrageType = "funding" | "spread";

export type PositionStatus =
  | "pending"
  | "opening"
  | "open"
  | "partially_open"
  | "closing"
  | "closed"
  | "failed";

export type CloseReason =
  | "normal"
  | "auto_close"
  | "liquidated"
  | "target_reached"
  | "stop_loss"
  | "timeout"
  | "exit_rule"
  | "exit_stop_loss"
  | "exit_max_hold"
  | "liquidation_risk"
  | "close_failed";

export type SizeType = "price" | "quantity";

/** Why an open stopped before all of it was sent; "" is that it did not. */
export type StopReason =
  | ""
  | "price_exceeded"
  | "depth"
  | "step_failed"
  | "order_limits"
  | "order_guard"
  | "conditions";

export type SimulationRowKind = "open" | "funding" | "close";

/** A leg of a position. */
export type Leg = "long" | "short";

export type SizeAction = "increase" | "reduce";

// Warnings of the preflight that the open form leaves out of its list, because
// it asks for the margin on a field of its own.
export const PreflightMissingMarginCapital = "missing_margin_capital";
export const PreflightIsolatedNoCapital = "isolated_no_capital";

// ---------------------------------------------------------------------------
// Market data
// ---------------------------------------------------------------------------

/** GET /v1/exchanges/{exchange}/tickers/{symbol}. */
export interface Ticker {
  price: string;
  bid: string;
  ask: string;
  volume_24h: string;
}

/** GET /v1/exchanges/{exchange}/funding-rates/{symbol}. */
export interface FundingRate {
  rate: string;
  next_funding_time: string;
  interval_hours: number;
}

// ---------------------------------------------------------------------------
// Opportunities
// ---------------------------------------------------------------------------

/** One stored opportunity: exactly one of funding and spread, by type. */
export interface Arbitrage {
  type: ArbitrageType;
  symbol: string;
  exchange_a: string;
  exchange_b: string;
  funding?: FundingArbitrage;
  spread?: SpreadArbitrage;
}

export interface ArbitrageLeg {
  exchange_id: string;
  funding_rate: string;
  interval_hours: number;
  next_funding_at: string;
  price: string;
}

export interface NextPaymentInfo {
  payment_pct: string;
}

export interface FullLoopInfo {
  net_pct_per_loop: string;
}

export interface FundingArbitrage {
  long: ArbitrageLeg;
  short: ArbitrageLeg;
  open_spread: string;
  next_payment: NextPaymentInfo;
  full_loop: FullLoopInfo;
  timing?: FundingTiming;
  recommended: boolean;
}

// When a pair is paid next, and what that says of when to enter it or leave it
// (issue #366). The API works it out; its percentages are in percent. An
// opportunity carries entry and an open position exit.

export type FundingTimingUnknown = "no_funding_rate" | "unknown_interval" | "unknown_payment_time";

export type FundingEntryAdvice = "now" | "wait" | "pays";

export interface FundingDue {
  at: string;
  payment_pct: string;
  payment_usd: string | null;
}

export interface FundingEntry {
  advice: FundingEntryAdvice;
  wait_until: string | null;
  enter_before: string | null;
  saves_pct: string | null;
}

export interface FundingExit {
  charge: FundingDue;
  close_before: string;
  lowest_at: string;
  lowest_pct: string;
  made_up_at: string | null;
  compare_until: string;
  close_pct: string;
  hold_pct: string;
  reopen_from: string;
  reopen_cost_pct: string | null;
  reopen_pct: string | null;
}

export interface FundingTiming {
  unknown?: FundingTimingUnknown;
  long_next: FundingDue | null;
  short_next: FundingDue | null;
  next: FundingDue | null;
  cycle_hours: number;
  entry?: FundingEntry;
  exit?: FundingExit;
}

/** What a pair really paid at its latest payments; a leg not due then is null. */
export interface FundingRecent {
  payments: PaidPayment[];
  missing: FundingMissing[];
}

export interface PaidPayment {
  at: string;
  long_pct: string | null;
  short_pct: string | null;
  net_pct: string;
}

export interface FundingMissing {
  exchange_id: string;
}

export interface SpreadArbitrage {
  buy_exchange_id: string;
  sell_exchange_id: string;
  spread_pct: string;
}

// ---------------------------------------------------------------------------
// Simulation (POST /v1/arbitrage/funding/simulate)
// ---------------------------------------------------------------------------

export interface SimulationRequest {
  symbol: string;
  long_exchange_id: string;
  short_exchange_id: string;
  position_size?: string;
  quantity?: string;
  size_type: SizeType;
  slippage_pct: string;
  hold_hours?: string;
  enter_at?: string;
}

export interface SimulationEvent {
  exchange_id: string;
  pnl_usd: string;
}

export interface SimulationRow {
  kind: SimulationRowKind;
  pnl_usd: string;
  cumulative_usd: string;
  at?: string;
  avoidable: boolean;
  events: SimulationEvent[];
}

export interface LoopSimulation {
  duration_hours: string;
  rows: SimulationRow[];
  net_pnl_pct: string | null;
  net_pnl_usd: string | null;
}

export interface SimulationResult {
  position_size: string;
  actual_position_size: string;
  quantity: string;
  contracts: string;
  total_cost: string | null;
  funding_8h: string;
  breakeven_hours: string | null;
  next_pnl: string;
  pnl_hold: string;
  open_spread_pct: string;
  next_funding_at?: string;
  hold_simulation: LoopSimulation;
  enter_at?: string;
  enter_now?: LoopSimulation;
  waiting_gain_usd: string | null;
  recent_payments: FundingRecent;
}

// ---------------------------------------------------------------------------
// Positions
// ---------------------------------------------------------------------------

export interface Position {
  id: string;
  deal_id?: string;
  symbol: string;
  status: PositionStatus;
  size_type: SizeType;
  requested_size: string;
  requested_base_qty: string;

  steps_completed: number;
  steps_total: number;
  stop_reason: StopReason;

  long_exchange_id: string;
  long_credential_id: string;
  long_contract_size: string;
  long_entry_price: string;
  long_filled_qty: string;
  long_filled_base_qty: string;
  long_entry_cost: string;
  long_entry_fees: string;

  short_exchange_id: string;
  short_credential_id: string;
  short_contract_size: string;
  short_entry_price: string;
  short_filled_qty: string;
  short_filled_base_qty: string;
  short_entry_cost: string;
  short_entry_fees: string;

  long_exit_price: string;
  long_close_fees: string;
  short_exit_price: string;
  short_close_fees: string;

  long_mark_price: string;
  short_mark_price: string;
  long_unrealized_pnl: string;
  short_unrealized_pnl: string;
  total_funding_pnl: string;

  long_liquidation_price: string;
  short_liquidation_price: string;
  long_leverage: string;
  short_leverage: string;
  long_margin_mode: string;
  short_margin_mode: string;
  long_notional: string;
  short_notional: string;

  long_initial_margin: string;
  long_maintenance_margin: string;
  long_margin_ratio: string;
  long_collateral: string;
  short_initial_margin: string;
  short_maintenance_margin: string;
  short_margin_ratio: string;
  short_collateral: string;

  /** 1 to 5, or 0 where the venue does not say. */
  long_adl_quantile: number;
  short_adl_quantile: number;

  close_reason?: CloseReason;
  error_message?: string;

  created_at: string;
  opened_at?: string;
  closed_at?: string;
  updated_at: string;

  /** Of an open funding position; the show route alone serves the second. */
  funding_timing?: FundingTiming;
  recent_payments?: FundingRecent;
}

export interface ExchangeOrder {
  id: string;
  exchange_id: string;
  leg: string;
  action: string;
  requested_qty: string;
  requested_base_qty: string;
  contract_size: string;
  filled_qty: string;
  filled_base_qty: string;
  average_price: string;
  cost: string;
  fee_cost: string;
  status: string;
  created_at: string;
}

export interface FundingPayment {
  id: string;
  exchange_id: string;
  leg: string;
  payment: string;
  funded_at: string;
}

export interface CreatePositionRequest {
  symbol: string;
  long_exchange_id: string;
  long_credential_id: string;
  short_exchange_id: string;
  short_credential_id: string;
  size_type: SizeType;
  requested_size: string;
  portion_size?: string;
  slippage_pct?: string;
  leverage?: number;
  margin_capital?: string;
  target_spread_pct?: string;
  stop_loss_spread_pct?: string;
  max_hold_duration?: number;
}

export interface TransferMarginRequest {
  leg: Leg;
  /** A positive decimal string: margin is only added. */
  amount: string;
}

export interface AdjustPositionSizeRequest {
  action: SizeAction;
  delta_base_qty: string;
}

// ---------------------------------------------------------------------------
// Preflight (POST /v1/positions/preflight-open)
// ---------------------------------------------------------------------------

export interface PreflightOpenRequest {
  symbol: string;
  long_exchange_id: string;
  short_exchange_id: string;
  size_type: SizeType;
  requested_size: string;
  portion_size?: string;
  leverage?: number;
  margin_capital?: string;
  margin_mode?: string;
}

/** An error or a warning of the preflight, and the item of a refusal's details. */
export interface OpenPreflightIssue {
  code: string;
  message: string;
  exchange?: string;
}

export interface OpenPreflightLeg {
  exchange_id: string;
  price: string;
  min_contracts: string;
  min_notional: string;
  contracts_step: string;
  required_base_qty: string;
}

export interface OpenPreflight {
  long: OpenPreflightLeg;
  short: OpenPreflightLeg;
  errors: OpenPreflightIssue[];
  warnings: OpenPreflightIssue[];
  can_open: boolean;
}

// ---------------------------------------------------------------------------
// Account
// ---------------------------------------------------------------------------

/** The environment an API runs in, as its GEMBO_ENV says (issue #275). The app
 * shows this word and never works it out from the address it was opened at. */
export type Env = "dev" | "ci" | "prod";

/** GET /v1/health: only what the app reads of it, which is where it is. */
export interface Health {
  status: string;
  environment: Env;
}

/** The body of the sign-in: POST /v1/auth/session. There is no token in its
 * reply, which is the point: the session is a cookie that no script can read. */
export interface LoginRequest {
  email: string;
  password: string;
}

/** Who a session is for. */
export interface SessionUser {
  id: string;
  email: string;
}

/** Whether a session may do something and, if not, the reason the API would
 * refuse it with. */
export interface Permission {
  allowed: boolean;
  message?: string;
}

/** What a session may do that not every session may. */
export interface SessionPermissions {
  /** Opening, closing and changing a position: the API's browser order switch. */
  trade: Permission;
}

/** POST /v1/auth/session and GET /v1/auth/session: who is signed in, to which
 * environment, until when the session ends by itself, and what it may do. It can
 * end sooner, by logout, by logout everywhere or by the user's removal, which the
 * app learns by a 401. */
export interface Session {
  user: SessionUser;
  environment: Env;
  expires_at: string;
  permissions: SessionPermissions;
}

/** Why the platform is halted. */
export type HaltKind = "maintenance" | "incident";

/** The order guard's kill switch: whether the platform is halted. */
export interface KillSwitch {
  halted: boolean;
}

/** What every user is told of a halt: never staff's note or who. */
export interface HaltNotice {
  kind: HaltKind;
  message: string;
  since: string;
  expected_back: string | null;
}

/** GET /v1/order-guard: what the pages read of it. */
export interface OrderGuardState {
  kill_switch: KillSwitch;
  /** Null while trading is on. */
  halt: HaltNotice | null;
}

/** GET, POST and DELETE /v1/trading/pause: the user's own pause. */
export interface TradingPause {
  paused_at: string | null;
  /** What can open by itself once the pause is over. */
  waiting_trades: number;
  waiting_entries: number;
  /** Null when they cannot be counted. */
  open_positions: number | null;
}

/** GET /v1/account. */
export interface Account {
  email: string;
}

export interface Balance {
  credential_id: string;
  exchange_id: string;
  currency: string;
  free: string;
  used: string;
  total: string;
  updated_at: string;
}

/** A stored exchange key as the API shows it: the key is masked and the secret
 * and passphrase are never served. */
export interface ExchangeCredential {
  id: string;
  exchange_id: string;
  title: string;
  api_key: string;
  is_default: boolean;
}

export interface UpsertExchangeCredentialRequest {
  exchange_id: string;
  title: string;
  api_key?: string;
  api_secret?: string;
  passphrase?: string;
  is_default: boolean;
}

export interface RemoteWorkspace {
  id: string;
  symbol: string;
  long_exchange: string;
  short_exchange: string;
}

export interface SaveWorkspacesRequest {
  workspaces: RemoteWorkspace[];
}

export type DealState = "proposed" | "armed" | "expired" | "entering" | "held" | "exiting" | "closed" | "cancelled" | "failed";

export interface DealTrace {
  deal: Deal;
}

export interface Deal {
  id: string;
  position_id?: string;
  strategy: ArbitrageType;
  state: DealState;
  opportunity_key: string;
}
