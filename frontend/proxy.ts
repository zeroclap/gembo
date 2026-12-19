import { NextResponse } from "next/server";
import type { NextRequest } from "next/server";
import { buildCsp, newNonce } from "@/lib/csp";

// Proxy (called middleware before Next 16) gives each page request a nonce and
// the Content Security Policy that carries it (lib/csp.ts, issue #273). It
// decides nothing else: who may see what is the API's to decide, with the token
// of the request, and not something a proxy in front of the render can know.
export function proxy(request: NextRequest) {
  const nonce = newNonce();
  const csp = buildCsp({ nonce, dev: process.env.NODE_ENV === "development" });

  // Next reads the nonce from the policy of the request while it renders, and
  // the layout reads x-nonce. Both are set here, so a value sent by the client
  // is never used.
  const requestHeaders = new Headers(request.headers);
  requestHeaders.set("x-nonce", nonce);
  requestHeaders.set("Content-Security-Policy", csp);

  const response = NextResponse.next({ request: { headers: requestHeaders } });
  response.headers.set("Content-Security-Policy", csp);
  return response;
}

export const config = {
  matcher: [
    {
      // Pages only: not the API (rewritten to the backend), static files, icons,
      // the manifest, or the service worker, which has a policy of its own in
      // next.config.ts. A prefetch gets none: it renders nothing a browser runs.
      source: "/((?!api/|_next/static|_next/image|favicon.ico|icons/|manifest|sw.js).*)",
      missing: [
        { type: "header", key: "next-router-prefetch" },
        { type: "header", key: "purpose", value: "prefetch" },
      ],
    },
  ],
};
