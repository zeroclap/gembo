"use client";

// A page that threw (issue #396, part 3). The frame around it stays, and so does
// the rest of the app.

import { ErrorScreen } from "@/components/frame/error-screen";

export default function PageError({ error, retry }: { error: unknown; retry: () => void }) {
  return <ErrorScreen error={error} onRetry={retry} />;
}
