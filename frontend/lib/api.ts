// The API client: what the app asks of the API. The shapes of what it sends and
// reads are in lib/wire.ts, which the backend's tests check against what it
// writes (issue #274); none is declared here.

import type {
  Account,
  AdjustPositionSizeRequest,
  ApiError,
  ApiResponse,
  Arbitrage,
  Balance,
  CreatePositionRequest,
  DealTrace,
  ExchangeCredential,
  ExchangeOrder,
  FundingPayment,
  FundingRate,
  OpenPreflight,
  OrderGuardState,
  Position,
  PreflightOpenRequest,
  RemoteWorkspace,
  SaveWorkspacesRequest,
  SimulationRequest,
  SimulationResult,
  Ticker,
  TradingPause,
  TransferMarginRequest,
  UpsertExchangeCredentialRequest,
} from "@/lib/wire";

import { reportUnauthorized, reportUnavailable, sessionGeneration, sessionSignal } from "@/lib/session";

const API_BASE = "/api/v1";

/** The API answered a request with an error, or its answer could not be read. */
export class ApiRequestError extends Error {
  constructor(
    message: string,
    /** The HTTP status. */
    readonly status: number,
    /** The code of the API's error, when it gave one. */
    readonly code: string | null = null,
  ) {
    super(message);
    this.name = "ApiRequestError";
  }
}

/**
 * The answer to a request came after the session changed, and belongs to the one
 * before: it is dropped, and never reaches a screen of the next one.
 */
export class SessionChangedError extends Error {
  constructor() {
    super("The session changed while this was asked.");
    this.name = "SessionChangedError";
  }
}

/**
 * Asks the API for something with the session the browser holds as a cookie: the
 * app has no token to send, and none to leak. The request is cancelled when the
 * session changes, and an answer that arrives after it is dropped. A 401 means
 * the session is over, which signs the app out (lib/session.ts), and a 503 from
 * the session check means it cannot be told, which does not.
 */
async function fetchApi<T>(path: string, init?: RequestInit): Promise<T> {
  const generation = sessionGeneration();
  const signal = init?.signal ? AbortSignal.any([init.signal, sessionSignal()]) : sessionSignal();
  const stale = () => generation !== sessionGeneration();

  const res = await fetch(`${API_BASE}${path}`, { ...init, signal, cache: "no-store" });
  if (stale()) throw new SessionChangedError();

  if (res.status === 401) {
    // Its body is not read below, and a reply that is not read keeps its request open.
    await res.arrayBuffer().catch(() => undefined);
    if (stale()) throw new SessionChangedError();
    reportUnauthorized();
    throw new ApiRequestError("Your session ended.", 401, "unauthorized");
  }

  if (!res.ok) {
    const error = await errorOf(res);
    if (stale()) throw new SessionChangedError();
    if (res.status === 503 && error?.code === "auth_unavailable") reportUnavailable();
    // The API says why in its own words, which is what a screen shows; the
    // status stands in only for a reply that has none.
    const message = error?.message || `API error: ${res.status} ${res.statusText}`;
    throw new ApiRequestError(message, res.status, error?.code ?? null);
  }

  if (res.status === 204) {
    return null as T;
  }

  const json: ApiResponse<T> = await res.json();
  if (stale()) throw new SessionChangedError();
  if (json.error) {
    throw new ApiRequestError(json.error.message, res.status, json.error.code);
  }
  return json.data;
}

/** The error of the envelope of a reply, when it has one. */
async function errorOf(res: Response): Promise<ApiError | null> {
  try {
    return ((await res.json()) as ApiResponse<unknown>).error ?? null;
  } catch {
    return null;
  }
}

export function fetchTicker(
  exchange: string,
  symbol: string
): Promise<Ticker> {
  return fetchApi<Ticker>(
    `/exchanges/${encodeURIComponent(exchange)}/tickers/${encodeURIComponent(symbol)}`
  );
}

export function fetchBalances(exchange?: string): Promise<Balance[]> {
  return fetchApi<Balance[]>(exchange ? `/exchanges/${encodeURIComponent(exchange)}/balances` : "/balances");
}

/** The platform's halt, as every user is told it. */
export function fetchOrderGuard(): Promise<OrderGuardState> {
  return fetchApi<OrderGuardState>("/order-guard");
}

export function fetchTradingPause(signal?: AbortSignal): Promise<TradingPause> {
  return fetchApi<TradingPause>("/trading/pause", { signal });
}

/** Pauses the user's own trading. Doing it again changes nothing. */
export function pauseTrading(signal?: AbortSignal): Promise<TradingPause> {
  return fetchApi<TradingPause>("/trading/pause", { method: "POST", signal });
}

export function resumeTrading(signal?: AbortSignal): Promise<TradingPause> {
  return fetchApi<TradingPause>("/trading/pause", { method: "DELETE", signal });
}

export function fetchAccount(): Promise<Account> {
  return fetchApi<Account>("/account");
}

export const exchangeCredentialsKey = ["account", "credentials"] as const;

export function fetchExchangeCredentials(): Promise<ExchangeCredential[]> {
  return fetchApi<ExchangeCredential[]>("/account/credentials");
}

export function createExchangeCredential(
  req: UpsertExchangeCredentialRequest
): Promise<ExchangeCredential> {
  return fetchApi<ExchangeCredential>("/account/credentials", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
}

export function updateExchangeCredential(
  id: string,
  req: UpsertExchangeCredentialRequest
): Promise<ExchangeCredential> {
  return fetchApi<ExchangeCredential>(`/account/credentials/${encodeURIComponent(id)}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
}

export async function deleteExchangeCredential(id: string): Promise<void> {
  await fetchApi<null>(`/account/credentials/${encodeURIComponent(id)}`, {
    method: "DELETE",
  });
}

export function fetchFundingRate(
  exchange: string,
  symbol: string
): Promise<FundingRate> {
  return fetchApi<FundingRate>(
    `/exchanges/${encodeURIComponent(exchange)}/funding-rates/${encodeURIComponent(symbol)}`
  );
}

// The opportunity lists. A row is one stored opportunity: the pair and its time,
// and the funding or the spread part, by its type.

export function fetchFundingArbitrage(): Promise<Arbitrage[]> {
  return fetchApi<Arbitrage[]>("/arbitrage/funding");
}

export function fetchSpreadArbitrage(): Promise<Arbitrage[]> {
  return fetchApi<Arbitrage[]>("/arbitrage/spread");
}

export function simulateArbitrage(
  req: SimulationRequest
): Promise<SimulationResult> {
  return fetchApi<SimulationResult>("/arbitrage/funding/simulate", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
}

export function fetchPositions(params?: {
  status?: string;
  symbol?: string;
}): Promise<Position[]> {
  const query = new URLSearchParams();
  if (params?.status) query.set("status", params.status);
  if (params?.symbol) query.set("symbol", params.symbol);
  const qs = query.toString();
  return fetchApi<Position[]>(`/positions${qs ? `?${qs}` : ""}`);
}

export function fetchPosition(id: string): Promise<Position> {
  return fetchApi<Position>(`/positions/${encodeURIComponent(id)}`);
}

export function fetchDeal(id: string): Promise<DealTrace> {
  return fetchApi<DealTrace>(`/deals/${encodeURIComponent(id)}`);
}

export function createPosition(req: CreatePositionRequest): Promise<Position> {
  return fetchApi<Position>("/positions", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
}

export function preflightOpenPosition(req: PreflightOpenRequest): Promise<OpenPreflight> {
  return fetchApi<OpenPreflight>("/positions/preflight-open", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
}

export function closePosition(id: string): Promise<Position> {
  return fetchApi<Position>(`/positions/${id}/close`, { method: "POST" });
}

export function fetchPositionOrders(id: string): Promise<ExchangeOrder[]> {
  return fetchApi<ExchangeOrder[]>(`/positions/${id}/orders`);
}

export function fetchPositionFunding(id: string): Promise<FundingPayment[]> {
  return fetchApi<FundingPayment[]>(`/positions/${id}/funding`);
}

export function transferMargin(id: string, req: TransferMarginRequest): Promise<Position> {
  return fetchApi<Position>(`/positions/${id}/margin`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
}

export function adjustPositionSize(id: string, req: AdjustPositionSizeRequest): Promise<Position> {
  return fetchApi<Position>(`/positions/${id}/size`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
}

export function fetchWorkspaces(signal: AbortSignal): Promise<RemoteWorkspace[]> {
  return fetchApi<RemoteWorkspace[]>("/account/workspaces", { signal });
}

export function saveWorkspaces(workspaces: RemoteWorkspace[]): Promise<RemoteWorkspace[]> {
  const body: SaveWorkspacesRequest = { workspaces };
  return fetchApi<RemoteWorkspace[]>("/account/workspaces", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}
