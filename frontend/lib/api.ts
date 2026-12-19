// The API client: what the app asks of the API. The shapes of what it sends and
// reads are in lib/wire.ts, which the backend's tests check against what it
// writes (issue #274); none is declared here.

import type {
  Account,
  AdjustPositionSizeRequest,
  ApiResponse,
  Arbitrage,
  Balance,
  CreatePositionRequest,
  ExchangeCredential,
  ExchangeOrder,
  FundingPayment,
  FundingRate,
  OpenPreflight,
  Position,
  PreflightOpenRequest,
  RemoteWorkspace,
  SaveWorkspacesRequest,
  SimulationRequest,
  SimulationResult,
  Ticker,
  TransferMarginRequest,
  UpsertExchangeCredentialRequest,
} from "@/lib/wire";

const API_BASE = "/api/v1";

/** Retrieve the stored JWT token (works outside React components). */
function getToken(): string | null {
  try {
    const raw = localStorage.getItem("gembo-auth");
    if (!raw) return null;
    const parsed = JSON.parse(raw) as { state?: { token?: string | null } };
    return parsed?.state?.token ?? null;
  } catch {
    return null;
  }
}

/** Redirect to login, clearing the stored token. */
function redirectToLogin(): never {
  try {
    localStorage.removeItem("gembo-auth");
  } catch {
    // ignore
  }
  window.location.replace("/login");
  throw new Error("Redirecting to login");
}

async function fetchApi<T>(path: string, init?: RequestInit): Promise<T> {
  const token = getToken();

  const headers = new Headers(init?.headers);
  if (token) {
    headers.set("Authorization", `Bearer ${token}`);
  }

  const res = await fetch(`${API_BASE}${path}`, { ...init, headers });

  if (res.status === 401) {
    redirectToLogin();
  }

  if (!res.ok) {
    throw new Error(`API error: ${res.status} ${res.statusText}`);
  }

  if (res.status === 204) {
    return null as T;
  }

  const json: ApiResponse<T> = await res.json();
  if (json.error) {
    throw new Error(json.error.message);
  }
  return json.data;
}

export function fetchTicker(
  exchange: string,
  symbol: string
): Promise<Ticker> {
  return fetchApi<Ticker>(
    `/exchanges/${encodeURIComponent(exchange)}/tickers/${encodeURIComponent(symbol)}`
  );
}

export function fetchBalances(): Promise<Balance[]> {
  return fetchApi<Balance[]>("/balances");
}

export function fetchAccount(): Promise<Account> {
  return fetchApi<Account>("/account");
}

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
  return fetchApi<Position>(`/positions/${id}`);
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

export function fetchWorkspaces(): Promise<RemoteWorkspace[]> {
  return fetchApi<RemoteWorkspace[]>("/account/workspaces");
}

export function saveWorkspaces(workspaces: RemoteWorkspace[]): Promise<RemoteWorkspace[]> {
  const body: SaveWorkspacesRequest = { workspaces };
  return fetchApi<RemoteWorkspace[]>("/account/workspaces", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}
