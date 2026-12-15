import {
  createContext,
  PropsWithChildren,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  BackendBootstrap,
  BackendChat,
  BackendMessage,
  BackendUser,
  isBackendEventStreamConnected,
  listBackendChatsPage,
  listBackendChatsPageConditional,
  subscribeBackendEvents,
} from "../backend";
import { getDisplayNameFromJid, normalizeJid, parseTimestampMs } from "../utils";
import { useChatPollingActive } from "../hooks/use-chat-polling-active";
import { useTab } from "../hooks/use-tab";

export enum Filters {
  ALL = "all",
  UNREAD = "unread",
  FAVORITES = "favorites",
  GROUPS = "groups",
}

export type ReactionType = {
  emoji: string;
  count: number;
};

export type Message = {
  id: string;
  contactId: string;
  senderName?: string;
  message: string;
  timestamp: number | string;
  isSentFromUser: boolean;
  read?: boolean;
  sent?: boolean;
  delivered?: boolean;
  pending?: boolean;
  reactions?: ReactionType[];
  mediaType?: string;
};

export type Chat = {
  id: string;
  contactId: string | string[];
  displayName?: string;
  groupName?: string;
  groupAvatar?: string;
  participants?: BackendUser[];
  unreadCount: number;
  read: boolean;
  group: boolean;
  favorite: boolean;
  archived: boolean;
  pinned: boolean;
  muted: boolean;
  canSend: boolean;
  messages: Message[];
};

export type Chats = {
  complete: Chat[];
  filtered: Chat[];
  isLoading: boolean;
  hasMore: boolean;
  isServerFiltered: boolean;
  total: number;
  error: string | null;
};

export const ChatsContext = createContext<
  | undefined
  | {
      filter: string;
      updateFilter: (filter: string) => void;
      search: string;
      updateSearch: (query: string) => void;
      setChatArchived: (chatId: string, archived: boolean) => void;
      markChatReadOptimistic: (chatId: string) => void;
      restoreChatUnread: (chatId: string, unreadCount: number) => void;
      recordOutgoingMessageOptimistic: (chatId: string, message: Message) => void;
      loadMoreChats: () => void;
      chats: Chats;
    }
>(undefined);

const CHAT_PAGE_SIZE = 40;

function getDirectContactId(chat: BackendChat) {
  return chat.participants?.find((participant) => participant.id !== "me")?.id ?? chat.id;
}

export function backendMessageToMessage(message: BackendMessage, fallbackContactId: string): Message {
  const isFromMe = Boolean(message.isFromMe);
  return {
    id: message.id,
    contactId: isFromMe ? fallbackContactId : normalizeJid(message.senderId),
    senderName: message.senderName,
    message: message.text,
    timestamp: message.timestamp,
    isSentFromUser: isFromMe,
    sent: message.status !== "pending",
    delivered: message.status === "delivered" || message.status === "read",
    read: message.status === "read",
    pending: message.status === "pending",
    mediaType: message.mediaType,
  };
}

function sameMessage(a: Message, b: Message) {
  return (
    a.id === b.id &&
    a.contactId === b.contactId &&
    a.senderName === b.senderName &&
    a.message === b.message &&
    a.timestamp === b.timestamp &&
    a.isSentFromUser === b.isSentFromUser &&
    a.read === b.read &&
    a.sent === b.sent &&
    a.delivered === b.delivered &&
    a.pending === b.pending &&
    a.mediaType === b.mediaType
  );
}

function sameChat(a: Chat, b: Chat) {
  const contactsEqual =
    typeof a.contactId === "string"
      ? a.contactId === b.contactId
      : Array.isArray(b.contactId) &&
        a.contactId.length === b.contactId.length &&
        a.contactId.every((id, index) => id === b.contactId[index]);
  return (
    a.id === b.id &&
    contactsEqual &&
    a.displayName === b.displayName &&
    a.groupName === b.groupName &&
    a.groupAvatar === b.groupAvatar &&
    a.unreadCount === b.unreadCount &&
    a.read === b.read &&
    a.group === b.group &&
    a.favorite === b.favorite &&
    a.archived === b.archived &&
    a.pinned === b.pinned &&
    a.muted === b.muted &&
    a.canSend === b.canSend &&
    a.messages.length === b.messages.length &&
    a.messages.every((message, index) => sameMessage(message, b.messages[index]))
  );
}

export function mergeChats(previous: Chat[], incoming: Chat[]) {
  const previousById = new Map(previous.map((chat) => [chat.id, chat]));
  const merged = incoming.map((chat) => {
    const existing = previousById.get(chat.id);
    if (!existing) return chat;
    const next =
      chat.group && !chat.participants?.length && existing.participants?.length
        ? { ...chat, participants: existing.participants, contactId: existing.contactId }
        : chat;
    return sameChat(existing, next) ? existing : next;
  });
  return merged.length === previous.length && merged.every((chat, index) => chat === previous[index])
    ? previous
    : merged;
}

function mergeHeadPreservingTail(previous: Chat[], incomingHead: Chat[]) {
  if (previous.length <= incomingHead.length) {
    return mergeChats(previous, incomingHead);
  }
  const headIds = new Set(incomingHead.map((c) => c.id));
  const tail = previous.filter((c) => !headIds.has(c.id));
  return mergeChats(previous, [...incomingHead, ...tail]);
}

export function toChat(chat: BackendChat): Chat {
  const isGroup = Boolean(chat.isGroup);
  const directContactId = getDirectContactId(chat);
  const participants = chat.participants ?? [];
  const contactId = isGroup
    ? participants.map((participant) => participant.id)
    : directContactId;
  const displayName = chat.name || getDisplayNameFromJid(chat.id);

  return {
    id: chat.id,
    contactId,
    displayName,
    groupName: chat.name || (isGroup ? getDisplayNameFromJid(chat.id) : undefined),
    groupAvatar: chat.avatar,
    participants,
    unreadCount: chat.unreadCount,
    read: chat.unreadCount === 0,
    group: isGroup,
    favorite: Boolean(chat.isStarred),
    archived: Boolean(chat.isArchived),
    pinned: Boolean(chat.isPinned),
    muted: Boolean(chat.isMuted),
    canSend: chat.canSend,
    messages: chat.lastMessage
      ? [backendMessageToMessage(chat.lastMessage, isGroup ? "me" : directContactId)]
      : [],
  };
}

export default function ChatsProvider({
  children,
  initialBootstrap,
}: PropsWithChildren<{ initialBootstrap?: BackendBootstrap | null }>) {
  const { selectedTab } = useTab();
  const [filter, setFilter] = useState<Filters>(Filters.ALL);
  const [search, setSearch] = useState<string>("");
  const [chatState, setChatState] = useState<Omit<Chats, "filtered" | "isServerFiltered">>(() => {
    const bootChats = initialBootstrap?.chats;
    if (bootChats) {
      return {
        complete: bootChats.map(toChat),
        isLoading: false,
        hasMore: Boolean(initialBootstrap?.hasMoreChats),
        total: initialBootstrap?.totalChats ?? bootChats.length,
        error: null,
      };
    }
    return {
      complete: [],
      isLoading: false,
      hasMore: false,
      total: 0,
      error: null,
    };
  });

  // Server-backed slice when archived tab, non-ALL filter, or search is active while hasMore
  const [serverView, setServerView] = useState<{
    key: string;
    chats: Chat[];
    hasMore: boolean;
    nextOffset: number | null;
  } | null>(null);

  const pollingActive = useChatPollingActive();
  const prevPollingActiveRef = useRef(pollingActive);
  const loadedRef = useRef(Boolean(initialBootstrap?.chats));
  const loadingMoreRef = useRef(false);
  const archivedOverridesRef = useRef(new Map<string, boolean>());
  const sseEventSeenRef = useRef(false);
  const appliedBootstrapRevRef = useRef<number>(initialBootstrap?.chatsRevision ?? 0);
  const chatsCompleteRef = useRef(chatState.complete);
  const nextOffsetRef = useRef<number | null>(
    initialBootstrap?.hasMoreChats ? (initialBootstrap.chats?.length ?? CHAT_PAGE_SIZE) : null
  );
  const hasMoreRef = useRef(Boolean(initialBootstrap?.hasMoreChats));
  chatsCompleteRef.current = chatState.complete;
  hasMoreRef.current = chatState.hasMore;

  const isArchivedTab = selectedTab === "archived";
  const trimmedSearch = search.trim();
  const needsServerView =
    chatState.hasMore && (isArchivedTab || filter !== Filters.ALL || trimmedSearch.length > 0);
  const viewKey = `${isArchivedTab ? "1" : "0"}|${filter}|${trimmedSearch}`;

  const applyOverrides = useCallback((chats: Chat[]) => {
    if (archivedOverridesRef.current.size === 0) return chats;
    return chats.map((chat) => {
      const archived = archivedOverridesRef.current.get(chat.id);
      return archived === undefined ? chat : { ...chat, archived };
    });
  }, []);

  // Reconcile fresh bootstrap only if it is newer than already-applied revision and no newer SSE events arrived
  useEffect(() => {
    if (!initialBootstrap?.chats) return;
    const rev = initialBootstrap.chatsRevision ?? 0;
    if (sseEventSeenRef.current && rev <= appliedBootstrapRevRef.current) return;
    if (rev > appliedBootstrapRevRef.current) {
      appliedBootstrapRevRef.current = rev;
    }
    loadedRef.current = true;
    const mapped = applyOverrides(initialBootstrap.chats.map(toChat));
    setChatState((prev) => {
      const complete = mergeHeadPreservingTail(prev.complete, mapped);
      const total = initialBootstrap.totalChats ?? complete.length;
      const hasMore = Boolean(initialBootstrap.hasMoreChats) && complete.length < total;
      nextOffsetRef.current = hasMore ? complete.length : null;
      if (
        complete === prev.complete &&
        prev.hasMore === hasMore &&
        prev.total === total &&
        !prev.isLoading &&
        prev.error === null
      ) {
        return prev;
      }
      return { complete, isLoading: false, hasMore, total, error: null };
    });
  }, [initialBootstrap, applyOverrides]);

  // Fetch server-filtered/archived/searched view when not all chats are in memory
  useEffect(() => {
    if (!needsServerView) {
      setServerView(null);
      return;
    }
    const controller = new AbortController();
    listBackendChatsPage({
      limit: CHAT_PAGE_SIZE,
      offset: 0,
      archived: isArchivedTab,
      filter: filter === Filters.ALL ? undefined : filter,
      search: trimmedSearch || undefined,
      signal: controller.signal,
    })
      .then((page) => {
        if (controller.signal.aborted) return;
        setServerView({
          key: viewKey,
          chats: applyOverrides(page.chats.map(toChat)),
          hasMore: page.hasMore,
          nextOffset: page.nextOffset ?? null,
        });
      })
      .catch(() => {
        if (!controller.signal.aborted) {
          setServerView(null);
        }
      });
    return () => controller.abort();
  }, [needsServerView, isArchivedTab, filter, trimmedSearch, viewKey, applyOverrides]);

  const updateFilter = useCallback((nextFilter: string) => {
    setFilter(nextFilter as Filters);
  }, []);

  const updateSearch = useCallback((query: string) => {
    setSearch(query);
  }, []);

  const setChatArchived = useCallback((chatId: string, archived: boolean) => {
    archivedOverridesRef.current.set(chatId, archived);
    setChatState((prev) => ({
      ...prev,
      complete: prev.complete.map((chat) => (chat.id === chatId ? { ...chat, archived } : chat)),
    }));
  }, []);

  const markChatReadOptimistic = useCallback((chatId: string) => {
    setChatState((prev) => {
      const idx = prev.complete.findIndex((c) => c.id === chatId);
      if (idx === -1 || prev.complete[idx].unreadCount === 0) return prev;
      const next = prev.complete.slice();
      next[idx] = { ...next[idx], unreadCount: 0, read: true };
      return { ...prev, complete: next };
    });
  }, []);

  const restoreChatUnread = useCallback((chatId: string, unreadCount: number) => {
    setChatState((prev) => {
      const idx = prev.complete.findIndex((c) => c.id === chatId);
      if (idx === -1) return prev;
      const next = prev.complete.slice();
      next[idx] = { ...next[idx], unreadCount, read: unreadCount === 0 };
      return { ...prev, complete: next };
    });
  }, []);

  const recordOutgoingMessageOptimistic = useCallback((chatId: string, message: Message) => {
    setChatState((prev) => {
      const idx = prev.complete.findIndex((c) => c.id === chatId);
      if (idx === -1) return prev;
      const target = prev.complete[idx];
      const updated: Chat = {
        ...target,
        messages: [message],
      };
      const next = prev.complete.slice();
      next.splice(idx, 1);
      next.unshift(updated);
      return { ...prev, complete: next };
    });
  }, []);

  const loadMoreChats = useCallback(() => {
    if (loadingMoreRef.current) return;

    if (needsServerView && serverView && serverView.key === viewKey) {
      if (!serverView.hasMore || serverView.nextOffset === null) return;
      loadingMoreRef.current = true;
      const reqKey = viewKey;
      listBackendChatsPage({
        limit: CHAT_PAGE_SIZE,
        offset: serverView.nextOffset,
        archived: isArchivedTab,
        filter: filter === Filters.ALL ? undefined : filter,
        search: trimmedSearch || undefined,
      })
        .then((page) => {
          const mapped = applyOverrides(page.chats.map(toChat));
          setServerView((prev) => {
            if (!prev || prev.key !== reqKey) return prev;
            const seen = new Set(prev.chats.map((c) => c.id));
            const appended = mapped.filter((c) => !seen.has(c.id));
            return {
              key: reqKey,
              chats: appended.length > 0 ? [...prev.chats, ...appended] : prev.chats,
              hasMore: page.hasMore,
              nextOffset: page.nextOffset ?? null,
            };
          });
        })
        .catch(() => {})
        .finally(() => {
          loadingMoreRef.current = false;
        });
      return;
    }

    const offset = nextOffsetRef.current;
    if (!hasMoreRef.current || offset === null) return;
    loadingMoreRef.current = true;
    listBackendChatsPage({ limit: CHAT_PAGE_SIZE, offset })
      .then((page) => {
        const mapped = applyOverrides(page.chats.map(toChat));
        nextOffsetRef.current = page.nextOffset ?? null;
        setChatState((prev) => {
          const existingIds = new Set(prev.complete.map((c) => c.id));
          const appended = mapped.filter((c) => !existingIds.has(c.id));
          const complete = appended.length > 0 ? [...prev.complete, ...appended] : prev.complete;
          return {
            ...prev,
            complete,
            hasMore: page.hasMore,
            total: page.total,
          };
        });
      })
      .catch(() => {})
      .finally(() => {
        loadingMoreRef.current = false;
      });
  }, [needsServerView, serverView, viewKey, isArchivedTab, filter, trimmedSearch, applyOverrides]);

  // Keep refresh helper stable for both SSE events and visibility restore
  const refreshInFlightRef = useRef(false);
  const pendingRefreshRef = useRef(false);
  const refreshTopChats = useCallback(
    async (conditional: boolean, signal?: AbortSignal) => {
      if (refreshInFlightRef.current) {
        pendingRefreshRef.current = true;
        return;
      }
      refreshInFlightRef.current = true;
      if (!loadedRef.current) {
        setChatState((prev) => ({ ...prev, isLoading: true }));
      }
      try {
        const limit = Math.min(500, Math.max(CHAT_PAGE_SIZE, chatsCompleteRef.current.length || CHAT_PAGE_SIZE));
        if (conditional && loadedRef.current) {
          const res = await listBackendChatsPageConditional({ limit, offset: 0, signal });
          if (res.notModified || signal?.aborted) return;
          const mapped = applyOverrides(res.data.chats.map(toChat));
          setChatState((prev) => {
            const complete = mergeHeadPreservingTail(prev.complete, mapped);
            const hasMore = res.data.hasMore && complete.length < res.data.total;
            nextOffsetRef.current = hasMore ? complete.length : null;
            if (
              complete === prev.complete &&
              prev.hasMore === hasMore &&
              prev.total === res.data.total &&
              !prev.isLoading &&
              prev.error === null
            ) {
              return prev;
            }
            return {
              complete,
              isLoading: false,
              hasMore,
              total: res.data.total,
              error: null,
            };
          });
        } else {
          const page = await listBackendChatsPage({ limit, offset: 0, signal });
          if (signal?.aborted) return;
          loadedRef.current = true;
          const mapped = applyOverrides(page.chats.map(toChat));
          setChatState((prev) => {
            const complete = mergeHeadPreservingTail(prev.complete, mapped);
            const hasMore = page.hasMore && complete.length < page.total;
            nextOffsetRef.current = hasMore ? complete.length : null;
            if (
              complete === prev.complete &&
              prev.hasMore === hasMore &&
              prev.total === page.total &&
              !prev.isLoading &&
              prev.error === null
            ) {
              return prev;
            }
            return {
              complete,
              isLoading: false,
              hasMore,
              total: page.total,
              error: null,
            };
          });
        }
      } catch (error) {
        if (signal?.aborted) return;
        setChatState((prev) => ({
          ...prev,
          isLoading: false,
          error: error instanceof Error ? error.message : "Failed to load chats",
        }));
      } finally {
        refreshInFlightRef.current = false;
        if (pendingRefreshRef.current && !signal?.aborted) {
          pendingRefreshRef.current = false;
          void refreshTopChats(false, signal);
        }
      }
    },
    [applyOverrides]
  );

  // Keep SSE subscription alive for the entire mounted lifetime of ChatsProvider (never drop messages on tab/window hide!)
  useEffect(() => {
    const controller = new AbortController();

    if (!loadedRef.current) {
      void refreshTopChats(false, controller.signal);
    }

    const unsubscribe = subscribeBackendEvents({
      onResync() {
        void refreshTopChats(true, controller.signal);
      },
      onChatsUpdated() {
        void refreshTopChats(true, controller.signal);
      },
      onMessage({ chatId, message, unreadCount }) {
        sseEventSeenRef.current = true;
        const known = chatsCompleteRef.current.some((c) => c.id === chatId);
        if (!known) {
          void refreshTopChats(false, controller.signal);
          return;
        }
        setChatState((prev) => {
          const idx = prev.complete.findIndex((c) => c.id === chatId);
          if (idx === -1) return prev;
          const target = prev.complete[idx];
          const existingLast = target.messages[target.messages.length - 1];
          const fallbackContactId = typeof target.contactId === "string" ? target.contactId : chatId;
          const nextMsg = backendMessageToMessage(message, fallbackContactId);

          // Skip duplicate or older backfilled messages so preview & ordering stay accurate
          if (existingLast && existingLast.id === nextMsg.id) {
            const nextUnread =
              unreadCount !== undefined ? unreadCount : target.unreadCount;
            if (sameMessage(existingLast, nextMsg) && target.unreadCount === nextUnread) {
              return prev;
            }
            const next = prev.complete.slice();
            next[idx] = {
              ...target,
              unreadCount: nextUnread,
              read: nextUnread === 0,
              messages: [nextMsg],
            };
            return { ...prev, complete: next };
          }

          const existingMs = existingLast ? parseTimestampMs(existingLast.timestamp) : -Infinity;
          const incomingMs = parseTimestampMs(nextMsg.timestamp);
          const isNewerOrEqual =
            Number.isNaN(existingMs) || Number.isNaN(incomingMs) || incomingMs >= existingMs;

          const nextUnread =
            unreadCount !== undefined
              ? unreadCount
              : message.isFromMe
                ? target.unreadCount
                : target.unreadCount + 1;

          const updated: Chat = {
            ...target,
            unreadCount: nextUnread,
            read: nextUnread === 0,
            messages: isNewerOrEqual ? [nextMsg] : target.messages,
          };

          const next = prev.complete.slice();
          if (isNewerOrEqual) {
            next.splice(idx, 1);
            next.unshift(updated);
          } else {
            next[idx] = updated;
          }
          return { ...prev, complete: next };
        });
      },
      onRead({ chatId, unreadCount }) {
        sseEventSeenRef.current = true;
        setChatState((prev) => {
          const idx = prev.complete.findIndex((c) => c.id === chatId);
          if (idx === -1 || prev.complete[idx].unreadCount === unreadCount) return prev;
          const next = prev.complete.slice();
          next[idx] = { ...next[idx], unreadCount, read: unreadCount === 0 };
          return { ...prev, complete: next };
        });
      },
      onStatus({ chatId, messageIds, status }) {
        sseEventSeenRef.current = true;
        const idSet = new Set(messageIds);
        setChatState((prev) => {
          const idx = prev.complete.findIndex((c) => c.id === chatId);
          if (idx === -1) return prev;
          const target = prev.complete[idx];
          const last = target.messages[target.messages.length - 1];
          if (!last || !idSet.has(last.id)) return prev;
          const nextLast: Message = {
            ...last,
            sent: status !== "pending",
            delivered: status === "delivered" || status === "read",
            read: status === "read",
            pending: status === "pending",
          };
          const next = prev.complete.slice();
          next[idx] = { ...target, messages: [nextLast] };
          return { ...prev, complete: next };
        });
      },
    });

    // Conditional ETag fallback poll ONLY when SSE stream is disconnected
    const fallbackInterval = setInterval(() => {
      if (!isBackendEventStreamConnected()) {
        void refreshTopChats(true, controller.signal);
      }
    }, 10000);

    return () => {
      controller.abort();
      unsubscribe();
      clearInterval(fallbackInterval);
    };
  }, [refreshTopChats]);

  // Resync conditionally whenever visibility/tab returns to active
  useEffect(() => {
    const wasActive = prevPollingActiveRef.current;
    prevPollingActiveRef.current = pollingActive;
    if (!wasActive && pollingActive && loadedRef.current) {
      void refreshTopChats(true);
    }
  }, [pollingActive, refreshTopChats]);

  const activeServerSlice =
    needsServerView && serverView && serverView.key === viewKey ? serverView : null;

  const filtered = useMemo(() => {
    if (activeServerSlice) {
      return activeServerSlice.chats;
    }
    return chatState.complete.filter((chat) => {
      if (filter === Filters.UNREAD && chat.read) return false;
      if (filter === Filters.FAVORITES && !chat.favorite) return false;
      if (filter === Filters.GROUPS && !chat.group) return false;
      return true;
    });
  }, [activeServerSlice, filter, chatState.complete]);

  const chats = useMemo<Chats>(
    () => ({
      ...chatState,
      filtered,
      hasMore: activeServerSlice ? activeServerSlice.hasMore : chatState.hasMore,
      isServerFiltered: Boolean(activeServerSlice),
    }),
    [chatState, filtered, activeServerSlice]
  );

  const value = useMemo(
    () => ({
      chats,
      filter,
      search,
      updateFilter,
      updateSearch,
      setChatArchived,
      markChatReadOptimistic,
      restoreChatUnread,
      recordOutgoingMessageOptimistic,
      loadMoreChats,
    }),
    [
      chats,
      filter,
      search,
      updateFilter,
      updateSearch,
      setChatArchived,
      markChatReadOptimistic,
      restoreChatUnread,
      recordOutgoingMessageOptimistic,
      loadMoreChats,
    ]
  );

  return <ChatsContext.Provider value={value}>{children}</ChatsContext.Provider>;
}
