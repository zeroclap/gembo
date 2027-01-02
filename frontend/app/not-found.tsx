import Link from "next/link";
import { Button } from "@/components/ui/button";
import { PageMessage } from "@/components/ui/page-message";

export default function NotFound() {
  return (
    <PageMessage title="There is no page here">
      <p className="text-quiet">The address may be wrong, or the page is not built yet.</p>
      <Button asChild size="main">
        <Link href="/arbitrage">Go to Trade</Link>
      </Button>
    </PageMessage>
  );
}
