"use client";

// A page that throws when asked, for the test of the error screen (e2e/frame.spec.ts).

import { useState } from "react";
import { Button } from "@/components/ui/button";

export default function ThrowPage() {
  const [thrown, setThrown] = useState(false);
  if (thrown) throw new Error("thrown by the gallery");
  return (
    <div className="m-auto">
      <Button size="main" onClick={() => setThrown(true)}>
        Stop this page
      </Button>
    </div>
  );
}
