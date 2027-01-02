import type { Metadata, Viewport } from "next";
import { headers } from "next/headers";
import { connection } from "next/server";
import "./globals.css";
import { Providers } from "@/components/providers";
import { LegacyCleanup } from "@/components/legacy-cleanup";
import { SessionGate } from "@/components/session-gate";

export const metadata: Metadata = {
  title: "Gembo - Crypto Arbitrage",
  description: "High-performance crypto arbitrage platform",
  manifest: "/manifest.webmanifest",
  appleWebApp: {
    capable: true,
    statusBarStyle: "black-translucent",
    title: "Gembo",
    startupImage: "/icons/apple-touch-icon.png",
  },
  icons: {
    apple: "/icons/apple-touch-icon.png",
  },
};

export const viewport: Viewport = {
  themeColor: [
    { media: "(prefers-color-scheme: light)", color: "#ffffff" },
    { media: "(prefers-color-scheme: dark)", color: "#0b0e0d" },
  ],
  width: "device-width",
  initialScale: 1,
  minimumScale: 1,
};

export default async function RootLayout({
  children,
}: Readonly<{
  children: React.ReactNode;
}>) {
  // Every page is rendered for its request: the Content Security Policy carries
  // a nonce that proxy.ts makes for each one (lib/csp.ts), and a page built
  // ahead of time has none to give the scripts it needs.
  await connection();
  const nonce = (await headers()).get("x-nonce") ?? undefined;

  return (
    <html lang="en" suppressHydrationWarning className="h-full">
      <body className="h-full flex flex-col">
        <Providers nonce={nonce}>
          <LegacyCleanup />
          <SessionGate>{children}</SessionGate>
        </Providers>
      </body>
    </html>
  );
}
