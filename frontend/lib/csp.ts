// The Content Security Policy of every page (issue #273).
//
// It is strict on purpose: the browser is becoming a surface that sends orders,
// so a script that is not ours must not run on a page of it.
//
//   - Scripts run only with the nonce of the request ('strict-dynamic' lets
//     those load the chunks they need), so there is no inline script without it
//     and no third-party origin to load one from.
//   - Nothing is loaded from another origin: not a script, a style, a font, an
//     image, a frame or a connection. The API is reached through this origin's
//     /api rewrite (next.config.ts), and the font is a file of the app
//     (app/fonts).
//   - A page cannot be framed, cannot submit a form elsewhere and cannot change
//     its base URL.
//
// The nonce is made for each request by proxy.ts, which is why every page is
// rendered on the request (app/layout.tsx): a page built ahead of time has no
// nonce to carry. Only development relaxes anything: React evaluates code there
// to rebuild server stacks in the browser, and Next injects styles without a
// nonce while it hot-reloads.

export interface CspOptions {
  nonce: string;
  dev: boolean;
}

/** A nonce: 128 random bits, base64, new for every request. */
export function newNonce(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  let binary = "";
  for (const b of bytes) binary += String.fromCharCode(b);
  return btoa(binary);
}

/** The value of the Content-Security-Policy header. */
export function buildCsp({ nonce, dev }: CspOptions): string {
  const directives: string[][] = [
    ["default-src", "'self'"],
    ["script-src", "'self'", `'nonce-${nonce}'`, "'strict-dynamic'", ...(dev ? ["'unsafe-eval'"] : [])],
    ["style-src", "'self'", dev ? "'unsafe-inline'" : `'nonce-${nonce}'`],
    ["img-src", "'self'", "blob:", "data:"],
    ["font-src", "'self'"],
    ["connect-src", "'self'"],
    ["manifest-src", "'self'"],
    ["worker-src", "'self'"],
    ["object-src", "'none'"],
    ["base-uri", "'self'"],
    ["form-action", "'self'"],
    ["frame-ancestors", "'none'"],
  ];
  return directives.map((d) => d.join(" ")).join("; ");
}
