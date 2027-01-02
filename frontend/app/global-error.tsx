"use client";

// The last resort: the root layout itself threw, so this page stands alone.

import "./globals.css";
import { ErrorScreen } from "@/components/frame/error-screen";

export default function GlobalError({ error, retry }: { error: unknown; retry: () => void }) {
  return (
    <html lang="en">
      <body className="flex min-h-screen flex-col">
        <ErrorScreen error={error} onRetry={retry} />
      </body>
    </html>
  );
}
