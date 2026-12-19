"use client";

import { useEffect } from "react";
import { purgeLegacyClient } from "@/lib/client-state";

/**
 * Removes what an older version of the app left in this browser (issue #275): the
 * API token it kept in localStorage, the replies its service worker cached, and
 * the worker. It renders nothing, and runs on every load, which costs a few
 * reads of storage and nothing once there is nothing left.
 */
export function LegacyCleanup() {
  useEffect(() => {
    void purgeLegacyClient();
  }, []);
  return null;
}
