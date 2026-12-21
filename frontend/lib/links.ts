export function opportunityHref(pair: { symbol: string; longExchange: string; shortExchange: string }) {
  const params = new URLSearchParams({ symbol: pair.symbol, long: pair.longExchange, short: pair.shortExchange });
  return `/arbitrage?${params}`;
}

export function positionHref(id: string) {
  return `/positions/${encodeURIComponent(id)}`;
}

export function dealHref(id: string) {
  return `/deals/${encodeURIComponent(id)}`;
}
