export const API_BASE = "http://localhost:8090";

export type BackendUser = {
  id: string;
  name?: string;
  pushName?: string;
  avatar?: string;
  status?: string;
  phoneNumber?: string;
  phoneJid?: string;
  lidJid?: string;
  isSaved?: boolean;
};

export type BackendProfile = {
  id: string;
  pushName: string;
};

export type BackendMessage = {
  id: string;
  chatJid?: string;
  senderId: string;
  senderName?: string;
  text: string;
  timestamp: string;
  status: "pending" | "received" | "sent" | "delivered" | "read";
  mediaType?: string;
  isFromMe?: boolean;
};

export type MessagePage = {
  messages: BackendMessage[];
  nextCursor?: string | null;
  latestCursor?: string | null;
  hasMore: boolean;
  olderCursor?: string | null;
  newerCursor?: string | null;
  hasOlder?: boolean;
  hasNewer?: boolean;
};

export type MessagePageOptions = {
  before?: string;
  after?: string;
  limit?: number;
  signal?: AbortSignal;
};

export type BackendChat = {
  id: string;
  participants?: BackendUser[] | null;
  lastMessage?: BackendMessage;
  unreadCount: number;
  isGroup?: boolean;
  name?: string;
  avatar?: string;
  isArchived?: boolean;
  canSend: boolean;
  isPinned?: boolean;
  isMuted?: boolean;
  isStarred?: boolean;
  isCommunity?: boolean;
};

export type BackendChatsPage = {
  chats: BackendChat[];
  total: number;
  hasMore: boolean;
  nextOffset?: number | null;
  revision: number;
};

export type BackendChatDetails = {
  chatId: string;
  isGroup: boolean;
  contact?: BackendUser;
  participants?: BackendUser[];
};

export type BackendContactsPage = {
  contacts: BackendUser[];
  total: number;
  hasMore: boolean;
  nextOffset?: number | null;
};

export type BackendBootstrap = {
  status: string;
  qr?: string;
  profile?: BackendProfile;
  chats?: BackendChat[];
  totalChats?: number;
  hasMoreChats?: boolean;
  chatsRevision?: number;
  prefetchedMessages?: Record<string, MessagePage>;
  prefetchedDetails?: Record<string, BackendChatDetails>;
};

const MAX_ETAG_ENTRIES = 200;
const etagStore = new Map<string, string>();
const BOOTSTRAP_SNAPSHOT_KEY = "watauri:bootstrap:v1";

declare global {
  interface Window {
    __WATAURI_BOOTSTRAP__?: Promise<BackendBootstrap | null> | null;
  }
}

function setETag(path: string, etag: string) {
  if (etagStore.size >= MAX_ETAG_ENTRIES && !etagStore.has(path)) {
    const oldestKey = etagStore.keys().next().value;
    if (oldestKey !== undefined) etagStore.delete(oldestKey);
  }
  etagStore.set(path, etag);
}

export function clearBackendClientCaches() {
  etagStore.clear();
  writeBootstrapSnapshot(null);
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const response = await fetch(`${API_BASE}${path}`, init);
  if (!response.ok) throw new Error(`${path} failed: ${response.status}`);
  if (response.status === 204) return undefined as T;
  const etag = response.headers.get("ETag");
  if (etag) setETag(path, etag);
  return response.json();
}

export async function requestConditional<T>(
  path: string,
  init?: RequestInit
): Promise<{ notModified: true } | { notModified: false; data: T }> {
  const headers = new Headers(init?.headers);
  const cachedEtag = etagStore.get(path);
  if (cachedEtag) {
    headers.set("If-None-Match", cachedEtag);
  }
  const response = await fetch(`${API_BASE}${path}`, { ...init, headers });
  if (response.status === 304) {
    return { notModified: true };
  }
  if (!response.ok) throw new Error(`${path} failed: ${response.status}`);
  const etag = response.headers.get("ETag");
  if (etag) setETag(path, etag);
  return { notModified: false, data: await response.json() };
}

export function readBootstrapSnapshot(): BackendBootstrap | null {
  if (typeof window === "undefined") return null;
  try {
    const raw = sessionStorage.getItem(BOOTSTRAP_SNAPSHOT_KEY);
    if (!raw) return null;
    const parsed = JSON.parse(raw) as BackendBootstrap;
    return parsed && parsed.status === "connected" ? parsed : null;
  } catch {
    return null;
  }
}

export function writeBootstrapSnapshot(data: BackendBootstrap | null) {
  if (typeof window === "undefined") return;
  try {
    if (!data || data.status !== "connected") {
      sessionStorage.removeItem(BOOTSTRAP_SNAPSHOT_KEY);
      return;
    }
    const slim: BackendBootstrap = {
      status: data.status,
      profile: data.profile,
      chats: data.chats?.slice(0, 40),
      totalChats: data.totalChats,
      hasMoreChats: data.hasMoreChats,
      chatsRevision: data.chatsRevision,
    };
    sessionStorage.setItem(BOOTSTRAP_SNAPSHOT_KEY, JSON.stringify(slim));
  } catch {
    // ignore storage quota errors
  }
}

export async function getBackendBootstrap(signal?: AbortSignal): Promise<BackendBootstrap> {
  if (typeof window !== "undefined" && window.__WATAURI_BOOTSTRAP__) {
    const pending = window.__WATAURI_BOOTSTRAP__;
    window.__WATAURI_BOOTSTRAP__ = null;
    const preloaded = await pending;
    if (preloaded) {
      return preloaded;
    }
  }
  return request<BackendBootstrap>(
    "/api/bootstrap?chatLimit=40&prefetchChats=6&prefetchMessages=30",
    { signal }
  );
}

export const startBackendAuth = () =>
  request<{ status: string; qr: string }>("/api/auth/start", { method: "POST" });

export const getBackendAuthStatus = (signal?: AbortSignal) =>
  request<{ status: string; qr: string }>("/api/auth/status", { signal });

export const listBackendChats = (signal?: AbortSignal) =>
  request<BackendChat[]>("/api/chats", { signal });

export const listBackendChatsPage = ({
  limit = 40,
  offset = 0,
  archived,
  filter,
  search,
  signal,
}: {
  limit?: number;
  offset?: number;
  archived?: boolean;
  filter?: string;
  search?: string;
  signal?: AbortSignal;
} = {}) => {
  const query = new URLSearchParams();
  query.set("paginated", "1");
  query.set("limit", String(limit));
  if (offset > 0) query.set("offset", String(offset));
  if (archived !== undefined) query.set("archived", archived ? "1" : "0");
  if (filter && filter !== "all") query.set("filter", filter);
  if (search) query.set("q", search);
  return request<BackendChatsPage>(`/api/chats?${query}`, { signal });
};

export const listBackendChatsPageConditional = (
  {
    limit = 40,
    offset = 0,
    archived,
    filter,
    search,
    signal,
  }: {
    limit?: number;
    offset?: number;
    archived?: boolean;
    filter?: string;
    search?: string;
    signal?: AbortSignal;
  } = {}
) => {
  const query = new URLSearchParams();
  query.set("paginated", "1");
  query.set("limit", String(limit));
  if (offset > 0) query.set("offset", String(offset));
  if (archived !== undefined) query.set("archived", archived ? "1" : "0");
  if (filter && filter !== "all") query.set("filter", filter);
  if (search) query.set("q", search);
  return requestConditional<BackendChatsPage>(`/api/chats?${query}`, { signal });
};

export const getBackendChatDetails = (chatId: string, signal?: AbortSignal) =>
  request<BackendChatDetails>(`/api/chats/${encodeURIComponent(chatId)}/details`, { signal });

export const getBackendCommonGroups = (chatId: string, signal?: AbortSignal) =>
  request<BackendChat[]>(`/api/chats/${encodeURIComponent(chatId)}/common-groups`, { signal });

export const getBackendProfile = (signal?: AbortSignal) =>
  request<BackendProfile>("/api/profile", { signal });

export const listBackendMessages = (
  chatId: string,
  { before, after, limit, signal }: MessagePageOptions = {}
) => {
  const query = new URLSearchParams();
  if (before) query.set("before", before);
  if (after) query.set("after", after);
  if (limit !== undefined) query.set("limit", String(limit));
  const suffix = query.size ? `?${query}` : "";
  return request<MessagePage>(`/api/chats/${chatId}${suffix}`, { signal });
};

export const listBackendMessagesConditional = (
  chatId: string,
  { before, after, limit, signal }: MessagePageOptions = {}
) => {
  const query = new URLSearchParams();
  if (before) query.set("before", before);
  if (after) query.set("after", after);
  if (limit !== undefined) query.set("limit", String(limit));
  const suffix = query.size ? `?${query}` : "";
  return requestConditional<MessagePage>(`/api/chats/${chatId}${suffix}`, { signal });
};

export const listBackendContacts = () => request<BackendUser[]>("/api/contacts");

export const listBackendContactsPage = ({
  q,
  limit = 60,
  offset = 0,
  signal,
}: {
  q?: string;
  limit?: number;
  offset?: number;
  signal?: AbortSignal;
} = {}) => {
  const query = new URLSearchParams();
  query.set("paginated", "1");
  query.set("limit", String(limit));
  if (offset > 0) query.set("offset", String(offset));
  if (q) query.set("q", q);
  return request<BackendContactsPage>(`/api/contacts?${query}`, { signal });
};

export const sendBackendMessage = (chatId: string, text: string) =>
  request<BackendMessage>(`/api/chats/${chatId}/send`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ text }),
  });

export const markBackendChatRead = (chatId: string, sendReceipt: boolean) =>
  request<void>(`/api/chats/${chatId}/read`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ sendReceipt }),
  });

// --- Shared SSE event stream (replaces constant HTTP polling) ---

export type SSEMessagePayload = {
  chatId: string;
  message: BackendMessage;
  unreadCount?: number;
  latestCursor?: string | null;
};

export type SSEStatusPayload = {
  chatId: string;
  messageIds: string[];
  status: BackendMessage["status"];
  latestCursor?: string | null;
};

export type SSEReadPayload = {
  chatId: string;
  unreadCount: number;
  messageIds: string[];
};

export type SSEAuthPayload = {
  status: string;
  qr?: string;
};

export type BackendEventListener = {
  onMessage?: (payload: SSEMessagePayload) => void;
  onStatus?: (payload: SSEStatusPayload) => void;
  onRead?: (payload: SSEReadPayload) => void;
  onAuth?: (payload: SSEAuthPayload) => void;
  onChatsUpdated?: () => void;
  onContactsUpdated?: () => void;
  onResync?: () => void;
  onConnectionChange?: (connected: boolean) => void;
};

let sharedEventSource: EventSource | null = null;
let sseConnected = false;
let hasConnectedOnce = false;
const listeners = new Set<BackendEventListener>();

function ensureEventSource() {
  if (typeof window === "undefined" || typeof EventSource === "undefined") return;
  if (sharedEventSource) return;

  const es = new EventSource(`${API_BASE}/api/events`);
  sharedEventSource = es;

  es.onopen = () => {
    const isReconnect = hasConnectedOnce;
    hasConnectedOnce = true;
    sseConnected = true;
    listeners.forEach((l) => {
      l.onConnectionChange?.(true);
      if (isReconnect) {
        etagStore.clear();
        l.onResync?.();
      }
    });
  };

  es.onerror = () => {
    sseConnected = false;
    listeners.forEach((l) => l.onConnectionChange?.(false));
  };

  es.addEventListener("message", (event) => {
    try {
      const payload = JSON.parse((event as MessageEvent).data) as SSEMessagePayload;
      listeners.forEach((l) => l.onMessage?.(payload));
    } catch {
      // ignore malformed event
    }
  });

  es.addEventListener("status", (event) => {
    try {
      const payload = JSON.parse((event as MessageEvent).data) as SSEStatusPayload;
      listeners.forEach((l) => l.onStatus?.(payload));
    } catch {
      // ignore malformed event
    }
  });

  es.addEventListener("read", (event) => {
    try {
      const payload = JSON.parse((event as MessageEvent).data) as SSEReadPayload;
      listeners.forEach((l) => l.onRead?.(payload));
    } catch {
      // ignore malformed event
    }
  });

  es.addEventListener("auth", (event) => {
    try {
      const payload = JSON.parse((event as MessageEvent).data) as SSEAuthPayload;
      listeners.forEach((l) => l.onAuth?.(payload));
    } catch {
      // ignore malformed event
    }
  });

  es.addEventListener("chats_updated", () => {
    listeners.forEach((l) => l.onChatsUpdated?.());
  });

  es.addEventListener("contacts_updated", () => {
    listeners.forEach((l) => l.onContactsUpdated?.());
  });

  es.addEventListener("resync", () => {
    etagStore.clear();
    listeners.forEach((l) => l.onResync?.());
  });
}

function maybeCloseEventSource() {
  if (listeners.size === 0 && sharedEventSource) {
    sharedEventSource.close();
    sharedEventSource = null;
    sseConnected = false;
    hasConnectedOnce = false;
  }
}

export function isBackendEventStreamConnected() {
  return sseConnected;
}

export function subscribeBackendEvents(listener: BackendEventListener): () => void {
  listeners.add(listener);
  ensureEventSource();
  if (sseConnected) {
    listener.onConnectionChange?.(true);
  }
  return () => {
    listeners.delete(listener);
    maybeCloseEventSource();
  };
}
