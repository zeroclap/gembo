"use client";

import { useEffect, useId, useRef, type ReactNode } from "react";

interface AccountDialogProps {
  title: string;
  description: string;
  onCancel: () => void;
  confirm?: boolean;
  children: ReactNode;
}

/** The native dialog provides modal focus and a backdrop under the app's CSP. */
export function AccountDialog({ title, description, onCancel, confirm, children }: AccountDialogProps) {
  const dialog = useRef<HTMLDialogElement>(null);
  const titleId = useId();
  const descriptionId = useId();

  useEffect(() => {
    const element = dialog.current;
    element?.showModal();
    return () => element?.close();
  }, []);

  return (
    <dialog
      ref={dialog}
      role={confirm ? "alertdialog" : undefined}
      aria-labelledby={titleId}
      aria-describedby={descriptionId}
      onCancel={(event) => {
        event.preventDefault();
        onCancel();
      }}
      className="fixed inset-0 m-auto max-h-[calc(100%-2rem)] w-[calc(100%-2rem)] max-w-md overflow-auto rounded-xl border bg-popover p-5 text-popover-foreground backdrop:bg-black/70"
    >
      <div className="mb-4 space-y-1">
        <h2 id={titleId} className="text-sm font-semibold">{title}</h2>
        <p id={descriptionId} className="text-sm text-muted-foreground">{description}</p>
      </div>
      {children}
    </dialog>
  );
}
