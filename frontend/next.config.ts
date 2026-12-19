import type { NextConfig } from "next";

// Nothing about where this app runs is committed (issue #273). What differs
// between machines is read from the environment, and README.md lists it.

// GEMBO_DEV_ORIGINS: hostnames, comma-separated, other than localhost that may
// open the dev server, such as a tailnet name. Only `next dev` reads it.
const devOrigins = (process.env.GEMBO_DEV_ORIGINS ?? "")
  .split(",")
  .map((host) => host.trim())
  .filter(Boolean);

// GEMBO_API_URL: the origin of the Gembo API that /api is forwarded to. The
// rewrite below is fixed when the app is built, so `next build` and `next dev`
// need it, and `next start` does not read it again.
function apiOrigin(): string {
  const raw = process.env.GEMBO_API_URL ?? "http://localhost:8080";
  let url: URL;
  try {
    url = new URL(raw);
  } catch {
    throw new Error("GEMBO_API_URL is not a URL: give the API's origin, such as http://localhost:8080");
  }
  const plain = url.pathname === "/" && !url.search && !url.hash && !url.username && !url.password;
  if ((url.protocol !== "http:" && url.protocol !== "https:") || !plain) {
    throw new Error("GEMBO_API_URL must be an http or https origin with no path, query or credentials, such as http://localhost:8080");
  }
  return url.origin;
}

const nextConfig: NextConfig = {
  allowedDevOrigins: devOrigins,
  async headers() {
    return [
      {
        source: "/(.*)",
        headers: [
          {
            key: "X-Content-Type-Options",
            value: "nosniff",
          },
          {
            key: "X-Frame-Options",
            value: "DENY",
          },
          {
            key: "Referrer-Policy",
            value: "strict-origin-when-cross-origin",
          },
        ],
      },
      {
        source: "/sw.js",
        headers: [
          {
            key: "Content-Type",
            value: "application/javascript; charset=utf-8",
          },
          {
            key: "Cache-Control",
            value: "no-cache, no-store, must-revalidate",
          },
          {
            key: "Content-Security-Policy",
            value: "default-src 'self'; script-src 'self'",
          },
        ],
      },
    ];
  },
  async rewrites() {
    return [
      {
        source: "/api/:path*",
        destination: `${apiOrigin()}/:path*`,
      },
    ];
  },
};

export default nextConfig;
