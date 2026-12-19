import type { Metadata, Viewport } from "next";
import { headers } from "next/headers";
import { connection } from "next/server";
import { Geist_Mono, Space_Grotesk } from "next/font/google";
import "./globals.css";
import { cn } from "@/lib/utils";
import { Providers } from "@/components/providers";
import { AppHeader } from "@/components/app-header";
import { ServiceWorkerRegistrar } from "@/components/service-worker-registrar";
import { AuthGuard } from "@/components/auth-guard";

const spaceGrotesk = Space_Grotesk({ subsets: ["latin"], variable: "--font-sans" });

const geistMono = Geist_Mono({
  variable: "--font-geist-mono",
  subsets: ["latin"],
});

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
    { media: "(prefers-color-scheme: light)", color: "#1a7a5e" },
    { media: "(prefers-color-scheme: dark)", color: "#0a0a0a" },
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
    <html
      lang="en"
      suppressHydrationWarning
      className={cn("h-full antialiased", geistMono.variable, spaceGrotesk.variable, "font-sans")}
    >
      <body className="h-full flex flex-col">
        <Providers nonce={nonce}>
          <AuthGuard>
            <AppHeader />
            <ServiceWorkerRegistrar />
            <div className="flex-1 min-h-0 flex flex-col pb-14 md:pb-0">
              {children}
            </div>
          </AuthGuard>
        </Providers>
      </body>
    </html>
  );
}
