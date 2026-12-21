"use client";

import { useEffect, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { fetchBalances, exchangeCredentialsKey, fetchExchangeCredentials } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";

function readingAge(timestamp: string, now: number) {
  const reading = Date.parse(timestamp);
  if (!Number.isFinite(reading) || reading <= 0) return "Age unknown";
  const seconds = Math.max(0, Math.floor((now - reading) / 1000));
  if (seconds < 60) return `${seconds}s ago`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ago`;
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h ago`;
  return `${Math.floor(seconds / 86400)}d ago`;
}

export function AccountBalances() {
  const [venue, setVenue] = useState("");
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);

  const all = useQuery({ queryKey: ["balances"], queryFn: () => fetchBalances(), refetchInterval: 15_000 });
  const filtered = useQuery({
    queryKey: ["balances", venue],
    queryFn: () => fetchBalances(venue),
    enabled: !!venue,
    refetchInterval: 15_000,
  });
  const balances = venue ? filtered : all;
  const credentials = useQuery({
    queryKey: exchangeCredentialsKey,
    queryFn: fetchExchangeCredentials,
    enabled: !!balances.data?.length,
  });
  const accounts = new Map((credentials.data ?? []).map((credential) => [credential.id, credential.title]));
  const venues = Array.from(new Set([venue, ...(all.data ?? []).map((balance) => balance.exchange_id)])).filter(Boolean).sort();

  return (
    <Card>
      <CardHeader>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <CardTitle>Balances</CardTitle>
          <div className="flex items-center gap-2 text-sm">
            <label htmlFor="balance-venue">Venue</label>
            <select id="balance-venue" className="rounded-md border bg-background p-1" value={venue}
              onChange={(event) => setVenue(event.target.value)}>
              <option value="">All venues</option>
              {venues.map((item) => <option key={item} value={item}>{item}</option>)}
            </select>
          </div>
        </div>
      </CardHeader>
      <CardContent>
        {balances.isPending && <p role="status" className="text-sm">Loading balances…</p>}
        {balances.isError && (
          <div className="mb-2 flex flex-wrap items-center gap-2 text-sm">
            <p role="alert">{balances.data ? "Could not refresh balances. Showing the last readings." : "Could not load balances."}</p>
            <Button variant="outline" size="sm" onClick={() => void balances.refetch()}>Try again</Button>
          </div>
        )}
        {balances.data?.length === 0 && <p className="text-sm text-muted-foreground">No balance readings yet.</p>}
        {balances.data && balances.data.length > 0 && (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Account</TableHead>
                <TableHead>Venue</TableHead>
                <TableHead>Currency</TableHead>
                <TableHead>Total</TableHead>
                <TableHead>Available</TableHead>
                <TableHead>Used</TableHead>
                <TableHead>Reading age</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {balances.data.map((balance) => (
                <TableRow key={`${balance.exchange_id}/${balance.credential_id}/${balance.currency}`}>
                  <TableCell>{accounts.get(balance.credential_id) ?? balance.credential_id}</TableCell>
                  <TableCell>{balance.exchange_id}</TableCell>
                  <TableCell>{balance.currency}</TableCell>
                  <TableCell className="font-mono">{balance.total}</TableCell>
                  <TableCell className="font-mono">{balance.free}</TableCell>
                  <TableCell className="font-mono">{balance.used}</TableCell>
                  <TableCell><time dateTime={balance.updated_at} title={balance.updated_at}>{readingAge(balance.updated_at, now)}</time></TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </CardContent>
    </Card>
  );
}
