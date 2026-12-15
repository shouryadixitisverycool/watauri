"use client";

import { useEffect, useLayoutEffect, useRef, useState } from "react";
import AuthenticatedShell from "./components/authenticated-shell";
import { clearCommonGroupsCache } from "./components/tab-active-panel/chat-info-panel";
import {
  BackendBootstrap,
  clearBackendClientCaches,
  getBackendAuthStatus,
  getBackendBootstrap,
  readBootstrapSnapshot,
  startBackendAuth,
  subscribeBackendEvents,
  writeBootstrapSnapshot,
} from "./backend";

export default function Home() {
  const [bootstrap, setBootstrap] = useState<BackendBootstrap | null>(null);
  const [connected, setConnected] = useState<boolean>(false);
  const [authChecked, setAuthChecked] = useState<boolean>(false);
  const [qrCode, setQrCode] = useState<string | null>(null);
  const [status, setStatus] = useState("connecting");
  const connectedRef = useRef(false);
  connectedRef.current = connected;

  // Hydrate cached snapshot synchronously before paint without causing SSR mismatch
  useLayoutEffect(() => {
    const snapshot = readBootstrapSnapshot();
    if (snapshot) {
      setBootstrap(snapshot);
      setConnected(true);
      setAuthChecked(true);
    }
  }, []);

  useEffect(() => {
    let active = true;
    let retryTimer: ReturnType<typeof setTimeout> | null = null;
    let fallbackPoll: ReturnType<typeof setInterval> | null = null;
    let sseUp = false;
    let loadingBootstrap = false;
    const controller = new AbortController();

    const stopFallbackPoll = () => {
      if (fallbackPoll) {
        clearInterval(fallbackPoll);
        fallbackPoll = null;
      }
    };

    const startFallbackPoll = () => {
      stopFallbackPoll();
      fallbackPoll = setInterval(async () => {
        if (!active || sseUp || connectedRef.current) return;
        try {
          const result = await getBackendAuthStatus();
          if (!active) return;
          if (result.qr) setQrCode(result.qr);
          setStatus(result.status);
          if (result.status === "connected") {
            stopFallbackPoll();
            void loadBootstrap();
          }
        } catch {
          setStatus("waiting for backend");
        }
      }, 2500);
    };

    const handleUnauthenticated = (nextStatus: string, nextQr?: string) => {
      clearBackendClientCaches();
      clearCommonGroupsCache();
      setBootstrap(null);
      setConnected(false);
      setAuthChecked(true);
      setQrCode(nextQr || null);
      setStatus(nextStatus);
      startFallbackPoll();
    };

    async function loadBootstrap() {
      if (loadingBootstrap) return;
      loadingBootstrap = true;
      try {
        const data = await getBackendBootstrap(controller.signal);
        if (!active) return;

        if (data.status === "connected") {
          stopFallbackPoll();
          writeBootstrapSnapshot(data);
          setBootstrap(data);
          setConnected(true);
          setAuthChecked(true);
          return;
        }

        handleUnauthenticated(data.status, data.qr);

        if (data.status === "unauthenticated") {
          const started = await startBackendAuth();
          if (!active) return;
          if (started.qr) setQrCode(started.qr);
          setStatus(started.status);
        }
      } catch {
        if (!active || controller.signal.aborted) return;
        setStatus("waiting for backend");
        if (!connectedRef.current) {
          setAuthChecked(true);
        }
        if (retryTimer) clearTimeout(retryTimer);
        retryTimer = setTimeout(() => void loadBootstrap(), 500);
      } finally {
        loadingBootstrap = false;
      }
    }

    // Keep one lifetime auth SSE subscription for both pairing and logout/unpair transitions
    const unsubscribeSSE = subscribeBackendEvents({
      onConnectionChange(isConnected) {
        sseUp = isConnected;
        if (isConnected && !connectedRef.current && active) {
          void getBackendAuthStatus()
            .then((result) => {
              if (!active) return;
              if (result.qr) setQrCode(result.qr);
              setStatus(result.status);
              if (result.status === "connected") {
                stopFallbackPoll();
                void loadBootstrap();
              }
            })
            .catch(() => {});
        }
      },
      onAuth(payload) {
        if (!active) return;
        if (payload.qr) setQrCode(payload.qr);
        setStatus(payload.status);
        if (payload.status === "connected") {
          stopFallbackPoll();
          void loadBootstrap();
        } else if (payload.status === "unauthenticated") {
          handleUnauthenticated("unauthenticated", payload.qr);
          void startBackendAuth()
            .then((started) => {
              if (!active) return;
              if (started.qr) setQrCode(started.qr);
              setStatus(started.status);
            })
            .catch(() => {});
        }
      },
    });

    void loadBootstrap();

    return () => {
      active = false;
      controller.abort();
      if (retryTimer) clearTimeout(retryTimer);
      stopFallbackPoll();
      unsubscribeSSE();
    };
  }, []);

  if (connected) {
    return <AuthenticatedShell initialBootstrap={bootstrap} />;
  }

  if (!authChecked) {
    return <main className="h-full w-full bg-[#141414]" />;
  }

  return <LoginScreen qrCode={qrCode} status={status} />;
}

function LoginScreen({ qrCode, status }: { qrCode: string | null; status: string }) {
  return (
    <main className="flex h-full w-full items-center justify-center bg-[#141414] text-white">
      <section className="grid w-full max-w-5xl grid-cols-1 items-center gap-12 rounded-3xl border border-white/10 bg-[#1b1b1b] p-10 md:grid-cols-2 md:p-16">
        <div className="space-y-8">
          <div>
            <h1 className="text-3xl font-semibold">Use WhatsApp on your computer</h1>
            <p className="mt-4 text-lg text-white/60">Pair your account with this device securely using a QR code.</p>
          </div>
          <ol className="space-y-5 text-white/65">
            <li>1. Open WhatsApp on your phone</li>
            <li>2. Tap Menu or Settings and select Linked Devices</li>
            <li>3. Point your phone to this screen to capture the code</li>
          </ol>
        </div>
        <div className="flex flex-col items-center gap-6">
          <div className="rounded-2xl bg-white p-4">
            {qrCode ? (
              // ponytail: backend returns a QR data URL; next/image does not help here.
              // eslint-disable-next-line @next/next/no-img-element
              <img alt="QR Code" className="h-64 w-64" src={qrCode} />
            ) : (
              <div className="flex h-64 w-64 items-center justify-center text-sm text-black/50">Loading QR...</div>
            )}
          </div>
          <p className="rounded-full bg-white/10 px-4 py-2 text-sm capitalize text-white/70">{status}</p>
        </div>
      </section>
    </main>
  );
}
