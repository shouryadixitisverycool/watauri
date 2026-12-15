/* eslint-disable @next/next/no-page-custom-font */
import type { Metadata } from "next";
import "./globals.css";

export const metadata: Metadata = {
  title: "WhatsApp Tauri",
  description: "WhatsApp desktop client",
};

const BOOTSTRAP_PRELOAD_SCRIPT = `(function(){try{window.__WATAURI_BOOTSTRAP__=fetch("http://localhost:8090/api/bootstrap?chatLimit=40&prefetchChats=6&prefetchMessages=30").then(function(r){return r.ok?r.json():null;}).catch(function(){return null;});}catch(e){window.__WATAURI_BOOTSTRAP__=null;}})();`;

export default function RootLayout({
  children,
}: Readonly<{
  children: React.ReactNode;
}>) {
  return (
    <html lang="en">
      <head>
        <link rel="preconnect" href="http://localhost:8090" />
        <link rel="preconnect" href="https://fonts.googleapis.com" />
        <link rel="preconnect" href="https://fonts.gstatic.com" crossOrigin="anonymous" />
        <script dangerouslySetInnerHTML={{ __html: BOOTSTRAP_PRELOAD_SCRIPT }} />
        <link
          href="https://fonts.googleapis.com/css2?family=Material+Symbols+Outlined:opsz,wght,FILL,GRAD@20..48,400..700,0..1,0&display=swap"
          rel="stylesheet"
        />
      </head>
      <body suppressHydrationWarning>{children}</body>
    </html>
  );
}
