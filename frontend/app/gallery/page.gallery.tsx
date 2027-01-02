"use client";

// The shared components and their states, side by side (issue #396, part 3):
// what a screen is built from, checked for contrast in both themes by
// e2e/gallery.spec.ts. It reads nothing and holds nothing of anyone's. Only a
// development or test build has this page (next.config.ts).

import { useState, useSyncExternalStore } from "react";
import { useTheme } from "next-themes";
import { Button } from "@/components/ui/button";
import { CoinIcon } from "@/components/ui/coin-icon";
import { Figure, type FigureFormat, type FigureValue } from "@/components/ui/figure";
import { Notice } from "@/components/ui/notice";
import { Segmented } from "@/components/ui/segmented";
import { EnvironmentTag } from "@/components/frame/env-tag";
import { PauseButtonView } from "@/components/frame/pause-button";
import { ErrorScreen } from "@/components/frame/error-screen";
import { CannotCheckSession, CheckingSession } from "@/components/frame/session-states";
import { SignInView } from "@/components/frame/sign-in-view";
import NotFound from "../not-found";
import { Bands, Dialogs } from "./states";

const emptySubscribe = () => () => {};

const FIGURES: { label: string; value: FigureValue }[] = [
  { label: "Known", value: { state: "known", text: "1234567.891" } },
  { label: "Below zero", value: { state: "known", text: "-4.275" } },
  { label: "Zero", value: { state: "known", text: "0" } },
  { label: "Old", value: { state: "old", text: "52.5", age: "42 s old" } },
  { label: "Loading", value: { state: "loading" } },
  { label: "Unknown", value: { state: "unknown", reason: "No price yet" } },
  { label: "Unavailable", value: { state: "unavailable", reason: "The exchange states none" } },
];

const FORMATS: { label: string; format: FigureFormat; toned?: boolean }[] = [
  { label: "Money", format: { kind: "money" } },
  { label: "Change", format: { kind: "money" }, toned: true },
  { label: "Short", format: { kind: "compact-money" } },
  { label: "Percent", format: { kind: "percent" }, toned: true },
  { label: "Amount", format: { kind: "amount", unit: "BTC" } },
];

function Section({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <section className="flex flex-col gap-3">
      <h2 className="text-[15px] font-bold">{title}</h2>
      {children}
    </section>
  );
}

function ThemeChoice() {
  const { theme, setTheme } = useTheme();
  return (
    <Segmented
      label="Theme"
      value={(theme ?? "system") as "system" | "light" | "dark"}
      options={[
        { value: "system", label: "System" },
        { value: "light", label: "Light" },
        { value: "dark", label: "Dark" },
      ]}
      onChange={setTheme}
    />
  );
}

export default function GalleryPage() {
  // Nothing here is rendered on the server: times are written in the reader's zone.
  const mounted = useSyncExternalStore(
    emptySubscribe,
    () => true,
    () => false,
  );
  const [choice, setChoice] = useState<"a" | "b" | "c">("a");
  if (!mounted) return null;

  return (
    <div className="min-h-0 flex-1 overflow-auto" data-testid="gallery">
      <div className="mx-auto flex max-w-5xl flex-col gap-10 px-4 py-6">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <h1 className="text-[22px] font-bold">Gallery</h1>
          <ThemeChoice />
        </div>

        <Section title="Figures">
          {/* It scrolls sideways on a phone, so the keyboard has to reach it. */}
          <div className="overflow-x-auto" role="region" aria-label="Figures table" tabIndex={0}>
            <table className="w-full text-right">
              <thead>
                <tr className="text-xs text-quiet">
                  <th scope="col" className="py-1.5 pr-3 text-left font-normal">
                    State
                  </th>
                  {FORMATS.map((f) => (
                    <th key={f.label} scope="col" className="px-3 py-1.5 font-normal">
                      {f.label}
                    </th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {FIGURES.map((row) => (
                  <tr key={row.label} className="border-t border-line">
                    <th scope="row" className="py-2 pr-3 text-left font-normal">
                      {row.label}
                    </th>
                    {FORMATS.map((f) => (
                      <td key={f.label} className="px-3 py-2">
                        <Figure value={row.value} format={f.format} toned={f.toned} className="justify-end" />
                      </td>
                    ))}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </Section>

        <Section title="Coins and environments">
          <div className="flex flex-wrap items-center gap-3">
            {["BTC", "ETH", "LINK", "SOL", "SUI", "DOGE"].map((coin) => (
              <span key={coin} className="flex items-center gap-1.5">
                <CoinIcon coin={coin} size="md" />
                <CoinIcon coin={coin} />
                {coin}
              </span>
            ))}
          </div>
          <div className="flex flex-wrap gap-3">
            <EnvironmentTag env="prod" />
            <EnvironmentTag env="ci" />
            <EnvironmentTag env="dev" />
            <EnvironmentTag env={null} />
          </div>
        </Section>

        <Section title="Buttons and choices">
          <div className="flex flex-wrap items-center gap-3">
            <Button size="main">Main action</Button>
            <Button size="main" variant="secondary">
              Second
            </Button>
            <Button size="main" variant="outline">
              Third
            </Button>
            <Button size="main" variant="destructive">
              Close position
            </Button>
            <Button size="main" disabled>
              Off
            </Button>
            <Button variant="link">A link</Button>
            <PauseButtonView paused={false} onClick={() => {}} />
            <PauseButtonView paused onClick={() => {}} />
          </div>
          <Segmented
            label="A choice"
            className="max-w-xs"
            value={choice}
            options={[
              { value: "a", label: "One" },
              { value: "b", label: "Two" },
              { value: "c", label: "Three" },
            ]}
            onChange={setChoice}
          />
        </Section>

        <Section title="Messages">
          <Notice>
            <strong>Not sent.</strong> Gembo refused this: your trading is paused. Nothing changed.
          </Notice>
          <Notice tone="plain">Your session expired. Sign in again to continue.</Notice>
        </Section>

        <Section title="Bands">
          <Bands />
        </Section>

        <Section title="Dialogs">
          <Dialogs />
        </Section>

        <Section title="Before there is a session">
          <div className="flex flex-col rounded-lg border border-line">
            <div className="flex py-8">
              <CheckingSession />
            </div>
            <div className="flex border-t border-line">
              <CannotCheckSession onRetry={() => {}} />
            </div>
            <div className="flex border-t border-line">
              <SignInView
                environment={{ kind: "known", env: "prod" }}
                notice="You signed out."
                error="invalid email or password"
                loading={false}
                onSubmit={async () => false}
              />
            </div>
          </div>
        </Section>

        <Section title="No page, and a page that stopped">
          <div className="flex flex-col rounded-lg border border-line">
            <div className="flex">
              <NotFound />
            </div>
            <div className="flex border-t border-line">
              <ErrorScreen error={{ digest: "example" }} onRetry={() => {}} />
            </div>
          </div>
        </Section>
      </div>
    </div>
  );
}
