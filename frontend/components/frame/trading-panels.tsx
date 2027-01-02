// What the dialogs of the pause, the resume and the platform's halt say (issue
// #396, part 3; the pause of issue #398). They hold no request and no state:
// trading-dialogs.tsx drives them, and the gallery shows each.

import type { ElementType, ReactNode } from "react";
import { Button } from "@/components/ui/button";
import { Notice } from "@/components/ui/notice";
import { formatWhen } from "@/lib/time-text";
import type { Env, HaltNotice } from "@/lib/wire";
import { EnvironmentTag } from "./env-tag";

/** Where a pause or a resume is. */
export type TradingStep =
  | { step: "ask" }
  | { step: "sending" }
  | { step: "refused"; message: string }
  | { step: "unknown"; why: "no-answer" | "not-read" };

interface PanelProps {
  title: string;
  /** The dialog's title element, so that the dialog has its name. */
  Title?: ElementType;
  env: Env | null;
  actions: ReactNode;
  children: ReactNode;
}

function Panel({ title, Title = "h3", env, actions, children }: PanelProps) {
  return (
    <div className="flex flex-col gap-4 text-[13px]/5">
      <div className="flex items-start justify-between gap-3">
        <Title className="text-[22px] font-bold leading-7">{title}</Title>
        <EnvironmentTag env={env} />
      </div>
      {children}
      {/* The main action is first: on top on a phone, and rightmost elsewhere. */}
      <div className="flex flex-col gap-2.5 pt-1 sm:flex-row-reverse">{actions}</div>
    </div>
  );
}

function Main({ onClick, sending, children }: { onClick?: () => void; sending?: boolean; children: ReactNode }) {
  return (
    <Button
      type="button"
      size="main"
      aria-disabled={sending || undefined}
      aria-busy={sending || undefined}
      onClick={sending ? undefined : onClick}
    >
      {children}
    </Button>
  );
}

function Other({ onClick, children }: { onClick: () => void; children: ReactNode }) {
  return (
    <Button type="button" size="main" variant="secondary" onClick={onClick}>
      {children}
    </Button>
  );
}

const Command = ({ children }: { children: ReactNode }) => <strong className="whitespace-nowrap">{children}</strong>;

/** "1 waiting trade", "3 waiting trades". */
function counted(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}

/** What stays open, which a pause or a halt does not touch. */
function stillOpen(openPositions: number | null): string {
  if (openPositions === null) return "Your open positions stay open.";
  if (openPositions === 0) return "You have no open positions.";
  if (openPositions === 1) return "Your open position stays open.";
  return `Your ${openPositions} open positions stay open.`;
}

function Columns({ stopsTitle, stops, works }: { stopsTitle: string; stops: string[]; works: string[] }) {
  return (
    <div className="grid grid-cols-2 gap-4">
      {[
        { title: stopsTitle, items: stops },
        { title: "Still works", items: works },
      ].map((column) => (
        <div key={column.title}>
          <p className="text-quiet">{column.title}</p>
          <ul>
            {column.items.map((item) => (
              <li key={item}>{item}</li>
            ))}
          </ul>
        </div>
      ))}
    </div>
  );
}

const STILL_WORKS = ["Closing and reducing", "Stop-losses, exit rules", "Adding margin"];

interface PausePanelProps {
  Title?: ElementType;
  env: Env | null;
  state: TradingStep;
  openPositions: number | null;
  onPause: () => void;
  onCheck: () => void;
  onClose: () => void;
}

export function PausePanel({ Title, env, state, openPositions, onPause, onCheck, onClose }: PausePanelProps) {
  if (state.step === "refused") {
    return (
      <Panel
        title="Your trading is not paused"
        Title={Title}
        env={env}
        actions={
          <>
            <Main onClick={onPause}>Pause again</Main>
            <Other onClick={onClose}>Close</Other>
          </>
        }
      >
        <Notice role="alert">
          <strong>Gembo refused the pause:</strong> {state.message}
        </Notice>
        <p>Nothing changed, so new orders can still be sent for you. Try again.</p>
      </Panel>
    );
  }
  if (state.step === "unknown") {
    return (
      <Panel
        title="Not known if paused"
        Title={Title}
        env={env}
        actions={
          <>
            <Main onClick={onPause}>Pause again</Main>
            <Other onClick={onCheck}>Check again</Other>
          </>
        }
      >
        <Notice role="alert">
          <strong>{state.why === "no-answer" ? "No answer came back." : "Gembo did not say whether it is paused."}</strong>{" "}
          Your trading may or may not be paused.
        </Notice>
        <p>
          Pausing again is safe: it changes nothing if the first one worked. From a terminal: <Command>gembo trading pause</Command>
        </p>
      </Panel>
    );
  }
  const sending = state.step === "sending";
  return (
    <Panel
      title="Pause your trading?"
      Title={Title}
      env={env}
      actions={
        <>
          <Main onClick={onPause} sending={sending}>
            {sending ? "Pausing, then checking…" : "Pause trading"}
          </Main>
          {!sending && <Other onClick={onClose}>Cancel</Other>}
        </>
      }
    >
      <p>
        <strong>This closes nothing.</strong> {stillOpen(openPositions)}
      </p>
      <Columns stopsTitle="Stops, for you only" stops={["Opening and adding", "Waiting trades", "Rules that enter"]} works={STILL_WORKS} />
      <p className="text-xs text-quiet">An order already on its way can still fill. You stay paused until you resume.</p>
    </Panel>
  );
}

interface ResumePanelProps {
  Title?: ElementType;
  env: Env | null;
  state: TradingStep;
  /** Null when they are not known. */
  waitingTrades: number | null;
  waitingEntries: number | null;
  /** The API's words for why this session may not resume, or null when it may. */
  refusal: string | null;
  onResume: () => void;
  onCheck: () => void;
  onClose: () => void;
}

export function ResumePanel({
  Title,
  env,
  state,
  waitingTrades,
  waitingEntries,
  refusal,
  onResume,
  onCheck,
  onClose,
}: ResumePanelProps) {
  if (refusal !== null) {
    return (
      <Panel title="Resume with gembo" Title={Title} env={env} actions={<Other onClick={onClose}>Close</Other>}>
        <p>Gembo says: {refusal}.</p>
        {waitingTrades !== null && waitingEntries !== null && (
          <p>
            Resuming can send orders: {counted(waitingTrades, "waiting trade", "waiting trades")} and{" "}
            {counted(waitingEntries, "entry by rules", "entries by rules")}.
          </p>
        )}
        <p>
          In a terminal: <Command>gembo trading resume</Command>
        </p>
      </Panel>
    );
  }
  if (state.step === "refused") {
    return (
      <Panel
        title="Your trading is still paused"
        Title={Title}
        env={env}
        actions={
          <>
            <Main onClick={onResume}>Try again</Main>
            <Other onClick={onClose}>Close</Other>
          </>
        }
      >
        <Notice role="alert">
          <strong>Gembo refused to resume:</strong> {state.message}
        </Notice>
        <p>Nothing changed, so nothing new opens for you.</p>
      </Panel>
    );
  }
  if (state.step === "unknown") {
    return (
      <Panel
        title="Not known if resumed"
        Title={Title}
        env={env}
        actions={
          <>
            <Main onClick={onCheck}>Check again</Main>
            <Other onClick={onClose}>Close</Other>
          </>
        }
      >
        <Notice role="alert">
          <strong>{state.why === "no-answer" ? "No answer came back." : "Gembo did not say whether it is resumed."}</strong>{" "}
          Your trading may or may not be resumed.
        </Notice>
        <p>
          From a terminal: <Command>gembo trading status</Command>
        </p>
      </Panel>
    );
  }
  const sending = state.step === "sending";
  return (
    <Panel
      title="Resume your trading?"
      Title={Title}
      env={env}
      actions={
        <>
          <Main onClick={onResume} sending={sending}>
            {sending ? "Resuming, then checking…" : "Resume trading"}
          </Main>
          {!sending && <Other onClick={onClose}>Stay paused</Other>}
        </>
      }
    >
      <div>
        <p className="text-quiet">Can open as soon as you resume</p>
        <dl>
          {[
            { term: "Waiting trades", value: waitingTrades },
            { term: "Entries by rules", value: waitingEntries },
          ].map((row) => (
            <div key={row.term} className="flex justify-between py-1">
              <dt className="text-quiet">{row.term}</dt>
              <dd className="font-semibold">{row.value ?? "—"}</dd>
            </div>
          ))}
        </dl>
      </div>
      <p className="text-xs text-quiet">They open only if their conditions still hold. Cancel any you no longer want first.</p>
    </Panel>
  );
}

interface HaltPanelProps {
  Title?: ElementType;
  env: Env | null;
  /** Null when the halt's record cannot be read. */
  halt: HaltNotice | null;
  openPositions: number | null;
  waitingTrades: number | null;
  waitingEntries: number | null;
  onClose: () => void;
}

export function HaltPanel({ Title, env, halt, openPositions, waitingTrades, waitingEntries, onClose }: HaltPanelProps) {
  const rows = [
    { term: "Kind", value: halt ? (halt.kind === "incident" ? "Incident" : "Maintenance") : "Not known" },
    { term: "Since", value: halt ? formatWhen(halt.since) : "Not known" },
    { term: "Expected back", value: halt?.expected_back ? formatWhen(halt.expected_back) : "Not stated" },
  ];
  return (
    <Panel title="Gembo has stopped new trades" Title={Title} env={env} actions={<Other onClick={onClose}>Close</Other>}>
      <p>{halt?.message || "Why could not be read."}</p>
      <dl className="rounded-md bg-field px-3 py-1">
        {rows.map((row) => (
          <div key={row.term} className="flex justify-between py-1">
            <dt className="text-quiet">{row.term}</dt>
            <dd className="font-semibold">{row.value}</dd>
          </div>
        ))}
      </dl>
      <Columns
        stopsTitle="Stops, for every user"
        stops={["Opening and adding", "Waiting trades", "Rules that enter", "Moves between wallets"]}
        works={STILL_WORKS}
      />
      <p className="text-xs text-quiet">
        {stillOpen(openPositions)}
        {waitingTrades !== null && waitingEntries !== null &&
          ` When trading is back, your ${counted(waitingTrades, "waiting trade", "waiting trades")} and ${counted(waitingEntries, "entry by rules", "entries by rules")} can open, unless you pause your own trading.`}
      </p>
    </Panel>
  );
}
