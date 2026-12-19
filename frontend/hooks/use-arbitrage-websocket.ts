"use client";

import { useEffect, useRef, useCallback, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import type { ArbitragePair } from "@/hooks/use-arbitrage-data";
import type { Arbitrage } from "@/lib/wire";

/** Connection status for UI indicators. */
export type WSStatus = "connecting" | "connected" | "disconnected";

interface WSMessage {
  type: string;
  data: unknown;
}

function getWSUrl(): string {
  const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
  // Connect directly to Go backend (Next.js rewrites don't support WS).
  // In development, the API runs on port 8080.
  const host =
    process.env.NEXT_PUBLIC_WS_HOST ?? `${window.location.hostname}:8080`;
  return `${proto}//${host}/v1/arbitrage/ws`;
}

/**
 * useArbitrageWebSocket establishes a WebSocket connection to receive
 * real-time arbitrage updates for a pair. It syncs incoming data into
 * React Query cache so all existing consumers stay up to date.
 */
export function useArbitrageWebSocket(pair: ArbitragePair | null) {
  const queryClient = useQueryClient();
  const wsRef = useRef<WebSocket | null>(null);
  const reconnectTimer = useRef<ReturnType<typeof setTimeout>>(undefined);
  const [status, setStatus] = useState<WSStatus>("disconnected");

  // Stable ref to current pair for use inside callbacks.
  const pairRef = useRef(pair);
  pairRef.current = pair;

  // Stable ref for the connect function so onclose can reference it.
  const connectRef = useRef<() => void>(undefined);

  const sendSubscribe = useCallback((ws: WebSocket, p: ArbitragePair) => {
    const msg = JSON.stringify({
      type: "subscribe",
      data: {
        symbol: p.symbol,
        long_exchange: p.longExchange,
        short_exchange: p.shortExchange,
      },
    });
    ws.send(msg);
  }, []);

  const handleMessage = useCallback(
    (event: MessageEvent) => {
      try {
        const msg: WSMessage = JSON.parse(event.data);
        const p = pairRef.current;
        if (!p || msg.type !== "arbitrage") return;

        // An "arbitrage" message is one opportunity as the API stores it, of
        // the pair that was subscribed. #278 rebuilds this feed (what to do
        // with a removal, with an older message, and with a reconnect).
        const row = msg.data as Arbitrage;
        queryClient.setQueryData<Arbitrage[]>(
          row.type === "funding" ? ["funding-arbitrage"] : ["spread-arbitrage"],
          (old) => {
            if (!old) return [row];
            const idx = old.findIndex(
              (a) =>
                a.symbol === row.symbol &&
                a.exchange_a === row.exchange_a &&
                a.exchange_b === row.exchange_b
            );
            if (idx < 0) return [...old, row];
            const next = [...old];
            next[idx] = row;
            return next;
          }
        );
      } catch {
        // Ignore malformed messages.
      }
    },
    [queryClient]
  );

  connectRef.current = () => {
    if (wsRef.current) {
      wsRef.current.close();
      wsRef.current = null;
    }

    const p = pairRef.current;
    if (!p) return;

    setStatus("connecting");
    const ws = new WebSocket(getWSUrl());
    wsRef.current = ws;

    ws.onopen = () => {
      setStatus("connected");
      sendSubscribe(ws, p);
    };

    ws.onmessage = handleMessage;

    ws.onclose = () => {
      setStatus("disconnected");
      wsRef.current = null;
      if (pairRef.current) {
        reconnectTimer.current = setTimeout(() => connectRef.current?.(), 2000);
      }
    };

    ws.onerror = () => {
      ws.close();
    };
  };

  // Connect/reconnect when pair changes.
  useEffect(() => {
    if (!pair) {
      if (wsRef.current) {
        wsRef.current.close();
        wsRef.current = null;
      }
      clearTimeout(reconnectTimer.current);
      setStatus("disconnected");
      return;
    }

    // If already connected, just re-subscribe.
    if (wsRef.current && wsRef.current.readyState === WebSocket.OPEN) {
      sendSubscribe(wsRef.current, pair);
      return;
    }

    connectRef.current?.();

    return () => {
      clearTimeout(reconnectTimer.current);
      if (wsRef.current) {
        wsRef.current.close();
        wsRef.current = null;
      }
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [pair?.symbol, pair?.longExchange, pair?.shortExchange]);

  return { status };
}
