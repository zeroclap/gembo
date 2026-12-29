export type ExchangeId = "aster" | "binance" | "bybit" | "gate" | "hyperliquid" | "okx" | "whitebit";

interface ExchangeMeta {
  label: string;
  hasPassphrase: boolean;
  /** What api_key and api_secret hold, where they are not a key and its secret. */
  keyLabel?: string;
  secretLabel?: string;
  keyHelp?: string;
}

export const EXCHANGE_META: Record<ExchangeId, ExchangeMeta> = {
  aster: {
    label: "Aster",
    hasPassphrase: false,
    keyLabel: "Main wallet address",
    secretLabel: "API wallet private key",
    keyHelp: "Enter your main wallet’s address and the private key of an API wallet made for it. Never enter the main wallet’s private key.",
  },
  binance: { label: "Binance", hasPassphrase: false },
  bybit: { label: "Bybit", hasPassphrase: false },
  gate: { label: "Gate.io", hasPassphrase: false },
  hyperliquid: {
    label: "Hyperliquid",
    hasPassphrase: false,
    keyLabel: "Main wallet address",
    secretLabel: "API wallet private key",
    keyHelp: "Enter your main wallet’s address and the private key of an API wallet made for it. Never enter the main wallet’s private key.",
  },
  okx: { label: "OKX", hasPassphrase: true },
  whitebit: { label: "WhiteBIT", hasPassphrase: false },
};

export const EXCHANGES: ExchangeId[] = ["aster", "binance", "bybit", "gate", "hyperliquid", "okx", "whitebit"];
