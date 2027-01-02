// What is shown before the API has said who is signed in (issue #275).

import { Button } from "@/components/ui/button";
import { PageMessage } from "@/components/ui/page-message";

export function CheckingSession() {
  return (
    <p role="status" className="m-auto text-sm text-quiet">
      Checking your session…
    </p>
  );
}

export function CannotCheckSession({ onRetry }: { onRetry: () => void }) {
  return (
    <PageMessage title="Gembo cannot check your session" role="alert">
      <p>The API did not answer, so it is not known if you are signed in. Nothing is shown until it is.</p>
      <p className="text-quiet">Trying again every 5 seconds.</p>
      <Button size="main" variant="secondary" onClick={onRetry}>
        Try now
      </Button>
    </PageMessage>
  );
}
