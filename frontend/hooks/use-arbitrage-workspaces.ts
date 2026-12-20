"use client";

import { useState } from "react";
import { create } from "zustand";
import { useSearchParams } from "next/navigation";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import type { PairSelection } from "@/components/pair-command";
import { fetchWorkspaces, saveWorkspaces } from "@/lib/api";
import { sessionGeneration, useSession } from "@/lib/session";
import { opportunityHref } from "@/lib/links";
import type { RemoteWorkspace } from "@/lib/wire";

export interface ArbitrageWorkspace {
  id: string;
  symbol: string;
  longExchange: string;
  shortExchange: string;
}

const workspacesKey = ["account", "workspaces"] as const;
const previewId = "shared-opportunity";

type SaveState = "idle" | "saving" | "failed" | "saved";

// A draft survives navigating away within the session, including after a
// failed write. A sign-out or change of identity discards it immediately.
const useWorkspaceDraft = create<{ draft: ArbitrageWorkspace[] | null; saveState: SaveState }>()(() => ({
  draft: null,
  saveState: "idle",
}));
useSession.subscribe((next, prev) => {
  if (next.generation !== prev.generation) useWorkspaceDraft.setState({ draft: null, saveState: "idle" });
});

function blankWorkspace(id = crypto.randomUUID()): ArbitrageWorkspace {
  return { id, symbol: "", longExchange: "", shortExchange: "" };
}

function fromRemote(ws: RemoteWorkspace): ArbitrageWorkspace {
  return { id: ws.id, symbol: ws.symbol, longExchange: ws.long_exchange, shortExchange: ws.short_exchange };
}

function matches(workspace: ArbitrageWorkspace, pair: ArbitrageWorkspace) {
  return workspace.symbol === pair.symbol &&
    workspace.longExchange === pair.longExchange &&
    workspace.shortExchange === pair.shortExchange;
}

function showPair(workspace?: ArbitrageWorkspace) {
  window.history.replaceState(null, "", workspace?.symbol ? opportunityHref(workspace) : "/arbitrage");
}

export function useArbitrageWorkspaces() {
  const params = useSearchParams();
  const client = useQueryClient();
  const loaded = useQuery({
    queryKey: workspacesKey,
    queryFn: ({ signal }) => fetchWorkspaces(signal),
    staleTime: Infinity,
    refetchInterval: false,
  });
  const { draft, saveState } = useWorkspaceDraft();
  const setDraft = (next: ArbitrageWorkspace[]) => useWorkspaceDraft.setState({ draft: next });
  const [selectedId, setSelectedId] = useState<string | null>(null);

  const workspaces = draft ?? loaded.data?.map(fromRemote) ?? [];
  const linked = {
    id: previewId,
    symbol: params.get("symbol") ?? "",
    longExchange: params.get("long") ?? "",
    shortExchange: params.get("short") ?? "",
  };
  const hasLink = linked.symbol && linked.longExchange && linked.shortExchange;
  const selected = workspaces.find((ws) => ws.id === selectedId);
  const activeWorkspace = hasLink
    ? workspaces.find((ws) => ws.id === selectedId && matches(ws, linked)) ??
      workspaces.find((ws) => matches(ws, linked)) ?? linked
    : selected ?? workspaces[0] ?? null;
  const activeId = activeWorkspace?.id ?? null;

  function selectWorkspace(id: string) {
    setSelectedId(id);
    showPair(workspaces.find((ws) => ws.id === id));
  }

  function addWorkspace() {
    const ws = blankWorkspace();
    setDraft([...workspaces, ws]);
    setSelectedId(ws.id);
    showPair();
  }

  function closeWorkspace(id: string) {
    const next = workspaces.filter((ws) => ws.id !== id);
    setDraft(next);
    if (activeId === id) {
      const index = workspaces.findIndex((ws) => ws.id === id);
      const adjacent = next[Math.min(index, next.length - 1)];
      setSelectedId(adjacent?.id ?? null);
      showPair(adjacent);
    }
  }

  function applyPairSelection(id: string | null, selection: PairSelection) {
    const next = { id: id && id !== previewId ? id : crypto.randomUUID(), ...selection };
    const existing = workspaces.find((ws) => ws.id !== id && matches(ws, next));
    if (existing) {
      // Keep a configured workspace when selecting another workspace's pair.
      setDraft(workspaces.filter((ws) => ws.id !== id || ws.symbol));
      selectWorkspace(existing.id);
      return;
    }
    setDraft(workspaces.some((ws) => ws.id === id)
      ? workspaces.map((ws) => ws.id === id ? next : ws)
      : [...workspaces, next]);
    setSelectedId(next.id);
    showPair(next);
  }

  async function save() {
    if (!draft || useWorkspaceDraft.getState().saveState === "saving") return;
    const generation = sessionGeneration();
    useWorkspaceDraft.setState({ saveState: "saving" });
    try {
      const saved = await saveWorkspaces(draft.map((ws) => ({
        id: ws.id,
        symbol: ws.symbol,
        long_exchange: ws.longExchange,
        short_exchange: ws.shortExchange,
      })));
      if (generation !== sessionGeneration()) return;
      await client.cancelQueries({ queryKey: workspacesKey, exact: true });
      if (generation !== sessionGeneration()) return;
      client.setQueryData(workspacesKey, saved);
      useWorkspaceDraft.setState((current) => ({
        draft: current.draft === draft ? null : current.draft,
        saveState: "saved",
      }));
    } catch {
      if (generation === sessionGeneration()) useWorkspaceDraft.setState({ saveState: "failed" });
    }
  }

  return {
    workspaces,
    activeId,
    activeWorkspace,
    isPreview: activeId === previewId,
    loaded,
    dirty: draft !== null,
    saveState,
    save,
    selectWorkspace,
    addWorkspace,
    closeWorkspace,
    applyPairSelection,
  };
}
