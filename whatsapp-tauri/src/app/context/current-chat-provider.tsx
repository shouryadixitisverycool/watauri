import {
  createContext,
  PropsWithChildren,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { backendMessageToMessage, Chat, Message } from "./chats-provider";
import { useChats } from "../hooks/use-chats";
import { Contact } from "./contacts-provider";
import { getDisplayNameFromJid, isPhonePlaceholder, parseTimestampMs } from "../utils";
import {
  BackendBootstrap,
  BackendChatDetails,
  getBackendChatDetails,
  isBackendEventStreamConnected,
  listBackendMessages,
  listBackendMessagesConditional,
  markBackendChatRead,
  sendBackendMessage,
  subscribeBackendEvents,
} from "../backend";
import { useChatPollingActive } from "../hooks/use-chat-polling-active";
import { useProfile } from "../hooks/use-profile";

export type CurrentChatContacts = {
  [contactId: string]: Contact | undefined;
};

export type CurrentChatContactsGroup = {
  name: string;
  avatar: string;
  contacts: CurrentChatContacts;
};

export type CurrentChatData = {
  chatId: string | null;
  contact: Contact | null;
  messages: Message[];
  group: CurrentChatContactsGroup | null;
  page: number;
  unreadCount: number;
  isLoading: boolean;
  isInitialized: boolean;
  error: string | null;
  hasMoreMessages: boolean;
};

export type CurrentChat = CurrentChatData & {
  loadCurrentChat: (chat: Partial<CurrentChatData>) => void;
  prefetchChat: (chatId: string) => void;
  sendMessage: (text: string) => boolean;
  loadOlderMessages: () => Promise<void>;
};

export type CurrentChatSelection = {
  chatId: string | null;
  typingContactId?: string;
  loadCurrentChat: (chat: Partial<CurrentChatData>) => void;
  prefetchChat: (chatId: string) => void;
};

export const CurrentChatContext = createContext<undefined | CurrentChat>(undefined);
export const CurrentChatSelectionContext = createContext<undefined | CurrentChatSelection>(
  undefined
);

const INITIAL_MESSAGE_LIMIT = 35;
const OLDER_MESSAGE_LIMIT = 50;
const MAX_MESSAGE_CACHE_CHATS = 50;
const MAX_DETAILS_CACHE_CHATS = 100;

function setBoundedMap<K, V>(map: Map<K, V>, key: K, value: V, maxSize: number) {
  if (map.has(key)) {
    map.delete(key);
  } else if (map.size >= maxSize) {
    const oldest = map.keys().next().value;
    if (oldest !== undefined) map.delete(oldest);
  }
  map.set(key, value);
}

function sameMessage(a: Message, b: Message) {
  return (
    a.id === b.id &&
    a.contactId === b.contactId &&
    a.message === b.message &&
    a.timestamp === b.timestamp &&
    a.isSentFromUser === b.isSentFromUser &&
    a.read === b.read &&
    a.sent === b.sent &&
    a.delivered === b.delivered &&
    a.pending === b.pending &&
    a.mediaType === b.mediaType &&
    (a.reactions === b.reactions ||
      Boolean(
        a.reactions &&
          b.reactions &&
          a.reactions.length === b.reactions.length &&
          a.reactions.every(
            (reaction, index) =>
              reaction.emoji === b.reactions![index].emoji &&
              reaction.count === b.reactions![index].count
          )
      ))
  );
}

export function mergeMessages(previous: Message[], incoming: Message[], prepend = false) {
  if (incoming.length === 0) return previous;
  const previousById = new Map(previous.map((message) => [message.id, message]));
  const previousIds = new Set(previousById.keys());
  const incomingById = new Map(incoming.map((message) => [message.id, message]));
  incomingById.forEach((message, id) => {
    const existing = previousById.get(message.id);
    previousById.set(id, existing && sameMessage(existing, message) ? existing : message);
  });

  const compare = (a: Message, b: Message) => {
    const time = parseTimestampMs(a.timestamp) - parseTimestampMs(b.timestamp);
    return time || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0);
  };

  const merged = prepend
    ? [
        ...[...incomingById.values()]
          .filter((message) => !previousIds.has(message.id))
          .sort(compare),
        ...[...previousById.values()].filter((message) => previousIds.has(message.id)),
      ]
    : [...previousById.values()].sort(compare);

  return merged.length === previous.length &&
    merged.every((message, index) => message === previous[index])
    ? previous
    : merged;
}

type CachedMessages = {
  messages: Message[];
  nextCursor: string | null;
  latestCursor: string | null;
  hasMore: boolean;
  initialized: boolean;
};

type ActiveRequest = {
  chatId: string;
  controller: AbortController;
  done: Promise<void>;
};

function sameContact(a: Contact | undefined | null, b: Contact | undefined | null) {
  return (
    a === b ||
    Boolean(
      a &&
        b &&
        a.id === b.id &&
        a.displayName === b.displayName &&
        a.contactAvatar === b.contactAvatar &&
        a.statusMessage === b.statusMessage &&
        a.phone === b.phone &&
        a.isSaved === b.isSaved &&
        a.typing === b.typing
    )
  );
}

function buildHeaderFromSummaryAndDetails(
  chatId: string,
  chat: Chat | undefined,
  details: BackendChatDetails | undefined
): { contact: Contact | null; group: CurrentChatContactsGroup | null } {
  const isGroup = details?.isGroup ?? chat?.group ?? chatId.endsWith("@g.us");
  if (isGroup) {
    const contacts: CurrentChatContacts = {};
    const participants = details?.participants ?? chat?.participants ?? [];
    for (const participant of participants) {
      const displayName =
        participant.name && !isPhonePlaceholder(participant.name)
          ? participant.name
          : participant.pushName && !isPhonePlaceholder(participant.pushName)
            ? participant.pushName
            : participant.phoneNumber
              ? `+${participant.phoneNumber}`
              : getDisplayNameFromJid(participant.id);
      const entry: Contact = {
        id: participant.id,
        displayName,
        contactAvatar: participant.avatar || "",
        statusMessage: participant.status || "",
        phone: participant.phoneNumber,
        isSaved: participant.isSaved,
      };
      contacts[participant.id] = entry;
      if (participant.phoneJid && !contacts[participant.phoneJid]) {
        contacts[participant.phoneJid] = entry;
      }
      if (participant.lidJid && !contacts[participant.lidJid]) {
        contacts[participant.lidJid] = entry;
      }
    }
    return {
      contact: null,
      group: {
        name: chat?.groupName ?? getDisplayNameFromJid(chatId),
        avatar: chat?.groupAvatar ?? "",
        contacts,
      },
    };
  }

  const resolved = details?.contact;
  const contactId = typeof chat?.contactId === "string" ? chat.contactId : chatId;
  const displayName =
    resolved?.name ||
    resolved?.pushName ||
    chat?.displayName ||
    getDisplayNameFromJid(contactId);

  return {
    group: null,
    contact: {
      id: resolved?.id || contactId,
      displayName,
      contactAvatar: resolved?.avatar || chat?.groupAvatar || "",
      statusMessage: resolved?.status || "",
      phone: resolved?.phoneNumber,
      isSaved: resolved?.isSaved,
    },
  };
}

export default function CurrentChatProvider({
  children,
  initialBootstrap,
}: PropsWithChildren<{ initialBootstrap?: BackendBootstrap | null }>) {
  const [currentChat, setCurrentChat] = useState<CurrentChatData>({
    chatId: null,
    contact: null,
    messages: [],
    group: null,
    page: 0,
    unreadCount: 0,
    isLoading: false,
    isInitialized: false,
    error: null,
    hasMoreMessages: false,
  });

  const {
    chats: { complete },
    markChatReadOptimistic,
    restoreChatUnread,
    recordOutgoingMessageOptimistic,
  } = useChats();
  const {
    profile: { readReceiptsEnabled },
  } = useProfile();
  const pollingActive = useChatPollingActive();
  const prevPollingActiveRef = useRef(pollingActive);

  const cacheRef = useRef(new Map<string, CachedMessages>());
  const detailsCacheRef = useRef(new Map<string, BackendChatDetails>());
  const prefetchPromisesRef = useRef(new Map<string, Promise<boolean>>());
  const requestRef = useRef<ActiveRequest | null>(null);
  const pendingNewerChatRef = useRef<string | null>(null);
  const olderRequestRef = useRef<{ chatId: string; promise: Promise<void> } | null>(null);
  const chatsRef = useRef(complete);
  const currentChatRef = useRef(currentChat);
  chatsRef.current = complete;
  currentChatRef.current = currentChat;

  // Hydrate caches when bootstrap provides prefetched top chats
  useEffect(() => {
    if (!initialBootstrap) return;
    if (initialBootstrap.prefetchedDetails) {
      for (const [chatId, details] of Object.entries(initialBootstrap.prefetchedDetails)) {
        setBoundedMap(detailsCacheRef.current, chatId, details, MAX_DETAILS_CACHE_CHATS);
      }
    }
    if (initialBootstrap.prefetchedMessages) {
      for (const [chatId, page] of Object.entries(initialBootstrap.prefetchedMessages)) {
        const existing = cacheRef.current.get(chatId);
        if (existing?.initialized) continue;
        const chat = chatsRef.current.find((item) => item.id === chatId);
        const fallbackContactId = typeof chat?.contactId === "string" ? chat.contactId : chatId;
        const incoming = page.messages.map((m) => backendMessageToMessage(m, fallbackContactId));
        setBoundedMap(
          cacheRef.current,
          chatId,
          {
            messages: existing ? mergeMessages(incoming, existing.messages) : incoming,
            nextCursor: page.nextCursor ?? null,
            latestCursor: page.latestCursor ?? null,
            hasMore: page.hasMore,
            initialized: true,
          },
          MAX_MESSAGE_CACHE_CHATS
        );
      }
    }
  }, [initialBootstrap]);

  const applyHeaderToState = useCallback((chatId: string, details?: BackendChatDetails) => {
    const chat = chatsRef.current.find((item) => item.id === chatId);
    const resolvedDetails = details ?? detailsCacheRef.current.get(chatId);
    const { contact, group } = buildHeaderFromSummaryAndDetails(chatId, chat, resolvedDetails);
    setCurrentChat((prev) => {
      if (prev.chatId !== chatId) return prev;
      if (contact) {
        if (sameContact(prev.contact, contact) && prev.group === null) return prev;
        return { ...prev, contact, group: null };
      }
      if (group) {
        const prevContacts = prev.group?.contacts;
        const ids = Object.keys(group.contacts);
        if (
          prev.contact === null &&
          prev.group?.name === group.name &&
          prev.group.avatar === group.avatar &&
          prevContacts &&
          Object.keys(prevContacts).length === ids.length &&
          ids.every((id) => sameContact(prevContacts[id], group.contacts[id]))
        ) {
          return prev;
        }
        return { ...prev, contact: null, group };
      }
      return prev;
    });
  }, []);

  const ensureChatDetails = useCallback(
    async (chatId: string, signal?: AbortSignal) => {
      const cached = detailsCacheRef.current.get(chatId);
      if (cached) return cached;
      try {
        const details = await getBackendChatDetails(chatId, signal);
        if (signal?.aborted) return undefined;
        setBoundedMap(detailsCacheRef.current, chatId, details, MAX_DETAILS_CACHE_CHATS);
        if (currentChatRef.current.chatId === chatId) {
          applyHeaderToState(chatId, details);
        }
        return details;
      } catch {
        return undefined;
      }
    },
    [applyHeaderToState]
  );

  // Hover / pointerdown prefetch so clicking ANY chat is instantaneous (0ms wait)
  const prefetchChat = useCallback(
    (chatId: string) => {
      const cachedMsgs = cacheRef.current.get(chatId);
      const hasDetails = detailsCacheRef.current.has(chatId);
      if ((cachedMsgs?.initialized && hasDetails) || prefetchPromisesRef.current.has(chatId)) {
        return;
      }

      let messagesSucceeded = Boolean(cachedMsgs?.initialized);
      const tasks: Promise<unknown>[] = [];
      if (!cachedMsgs?.initialized) {
        tasks.push(
          listBackendMessages(chatId, { limit: INITIAL_MESSAGE_LIMIT })
            .then((page) => {
              const chat = chatsRef.current.find((item) => item.id === chatId);
              const fallbackContactId =
                typeof chat?.contactId === "string" ? chat.contactId : chatId;
              const incoming = page.messages.map((m) =>
                backendMessageToMessage(m, fallbackContactId)
              );
              const current = cacheRef.current.get(chatId);
              const next: CachedMessages = {
                messages: current ? mergeMessages(incoming, current.messages) : incoming,
                nextCursor: page.nextCursor ?? null,
                latestCursor: page.latestCursor ?? null,
                hasMore: page.hasMore,
                initialized: true,
              };
              setBoundedMap(cacheRef.current, chatId, next, MAX_MESSAGE_CACHE_CHATS);
              messagesSucceeded = true;
              setCurrentChat((prev) => {
                if (prev.chatId !== chatId) return prev;
                return {
                  ...prev,
                  messages: next.messages,
                  hasMoreMessages: next.hasMore,
                  isLoading: false,
                  isInitialized: true,
                  error: null,
                };
              });
            })
            .catch(() => {
              messagesSucceeded = false;
            })
        );
      }
      if (!hasDetails) {
        tasks.push(
          getBackendChatDetails(chatId)
            .then((details) => {
              setBoundedMap(detailsCacheRef.current, chatId, details, MAX_DETAILS_CACHE_CHATS);
              if (currentChatRef.current.chatId === chatId) {
                applyHeaderToState(chatId, details);
              }
            })
            .catch(() => {})
        );
      }

      const promise = Promise.all(tasks)
        .then(() => messagesSucceeded)
        .finally(() => {
          prefetchPromisesRef.current.delete(chatId);
        });
      prefetchPromisesRef.current.set(chatId, promise);
    },
    [applyHeaderToState]
  );

  const requestPage = useCallback(
    async (chatId: string, direction: "initial" | "newer" | "older", conditional = false) => {
      if (requestRef.current) {
        if (direction === "newer") {
          pendingNewerChatRef.current = chatId;
          return;
        }
        while (requestRef.current) {
          await requestRef.current.done;
        }
      }
      const cached = cacheRef.current.get(chatId);
      if (direction === "older" && (!cached?.hasMore || !cached.nextCursor)) return;

      const controller = new AbortController();
      let finishRequest!: () => void;
      const done = new Promise<void>((resolve) => {
        finishRequest = resolve;
      });
      requestRef.current = { chatId, controller, done };

      if (direction === "initial" && (!cached || cached.messages.length === 0)) {
        setCurrentChat((prev) =>
          prev.chatId === chatId ? { ...prev, isLoading: true, error: null } : prev
        );
      }

      try {
        const options = {
          limit: direction === "older" ? OLDER_MESSAGE_LIMIT : INITIAL_MESSAGE_LIMIT,
          before: direction === "older" ? (cached?.nextCursor ?? undefined) : undefined,
          after: direction === "newer" ? (cached?.latestCursor ?? undefined) : undefined,
          signal: controller.signal,
        };

        let page;
        if (conditional && direction === "newer") {
          const res = await listBackendMessagesConditional(chatId, options);
          if (res.notModified || controller.signal.aborted) return;
          page = res.data;
        } else {
          page = await listBackendMessages(chatId, options);
          if (controller.signal.aborted) return;
        }

        const chat = chatsRef.current.find((item: Chat) => item.id === chatId);
        const fallbackContactId = typeof chat?.contactId === "string" ? chat.contactId : chatId;
        const incoming = page.messages.map((message) =>
          backendMessageToMessage(message, fallbackContactId)
        );
        const current = cacheRef.current.get(chatId);
        const candidate: CachedMessages =
          direction === "initial" || !current
            ? {
                messages: mergeMessages(incoming, current?.messages ?? []),
                nextCursor: page.nextCursor ?? null,
                latestCursor: page.latestCursor ?? null,
                hasMore: page.hasMore,
                initialized: true,
              }
            : direction === "older"
              ? {
                  ...current,
                  messages: mergeMessages(current.messages, incoming, true),
                  nextCursor: page.nextCursor ?? null,
                  hasMore: page.hasMore,
                }
              : {
                  ...current,
                  messages: mergeMessages(current.messages, incoming),
                  latestCursor: page.latestCursor ?? current.latestCursor,
                };
        const next =
          current &&
          candidate.messages === current.messages &&
          candidate.nextCursor === current.nextCursor &&
          candidate.latestCursor === current.latestCursor &&
          candidate.hasMore === current.hasMore &&
          candidate.initialized === current.initialized
            ? current
            : candidate;
        setBoundedMap(cacheRef.current, chatId, next, MAX_MESSAGE_CACHE_CHATS);
        setCurrentChat((prev) => {
          if (prev.chatId !== chatId) return prev;
          if (
            prev.messages === next.messages &&
            prev.hasMoreMessages === next.hasMore &&
            prev.isInitialized === next.initialized &&
            !prev.isLoading &&
            prev.error === null
          ) {
            return prev;
          }
          return {
            ...prev,
            messages: next.messages,
            hasMoreMessages: next.hasMore,
            isLoading: false,
            isInitialized: next.initialized,
            error: null,
          };
        });
      } catch (error) {
        if (controller.signal.aborted) return;
        setCurrentChat((prev) =>
          prev.chatId === chatId
            ? {
                ...prev,
                isLoading: false,
                error: error instanceof Error ? error.message : "Failed to load messages",
              }
            : prev
        );
      } finally {
        if (requestRef.current?.controller === controller) requestRef.current = null;
        finishRequest();
        const queuedNewer = pendingNewerChatRef.current;
        if (queuedNewer && queuedNewer === currentChatRef.current.chatId) {
          pendingNewerChatRef.current = null;
          void requestPage(queuedNewer, "newer", true);
        }
      }
    },
    []
  );

  // Single lifetime SSE subscription so prefetched & open chats never miss live messages or metadata updates
  useEffect(() => {
    const unsubscribe = subscribeBackendEvents({
      onResync() {
        detailsCacheRef.current.clear();
        const activeId = currentChatRef.current.chatId;
        if (activeId) {
          void requestPage(
            activeId,
            cacheRef.current.get(activeId)?.initialized ? "newer" : "initial",
            true
          );
          void ensureChatDetails(activeId);
        }
      },
      onChatsUpdated() {
        detailsCacheRef.current.clear();
        const activeId = currentChatRef.current.chatId;
        if (activeId) {
          void ensureChatDetails(activeId);
        }
      },
      onContactsUpdated() {
        detailsCacheRef.current.clear();
        const activeId = currentChatRef.current.chatId;
        if (activeId) {
          void ensureChatDetails(activeId);
        }
      },
      onMessage({ chatId: evtChatId, message, latestCursor }) {
        const chat = chatsRef.current.find((item) => item.id === evtChatId);
        const fallbackContactId = typeof chat?.contactId === "string" ? chat.contactId : evtChatId;
        const nextMessage = backendMessageToMessage(message, fallbackContactId);
        const current = cacheRef.current.get(evtChatId);
        if (current) {
          // If this is an outgoing message, drop any matching optimistic pending-* bubble
          let base = current.messages;
          if (nextMessage.isSentFromUser) {
            const pendingIdx = base.findIndex(
              (m) => m.pending && m.id.startsWith("pending-") && m.message === nextMessage.message
            );
            if (pendingIdx !== -1) {
              base = base.filter((_, idx) => idx !== pendingIdx);
            }
          }
          const merged = mergeMessages(base, [nextMessage]);
          const nextCached: CachedMessages = {
            ...current,
            messages: merged,
            latestCursor: latestCursor ?? current.latestCursor,
          };
          setBoundedMap(cacheRef.current, evtChatId, nextCached, MAX_MESSAGE_CACHE_CHATS);
          if (currentChatRef.current.chatId === evtChatId) {
            setCurrentChat((prev) =>
              prev.chatId === evtChatId && prev.messages !== merged
                ? { ...prev, messages: merged, isLoading: false, error: null }
                : prev
            );
          }
        }
      },
      onStatus({ chatId: evtChatId, messageIds, status, latestCursor }) {
        const idSet = new Set(messageIds);
        const current = cacheRef.current.get(evtChatId);
        if (!current) return;
        let changed = false;
        const updated = current.messages.map((m) => {
          if (!idSet.has(m.id)) return m;
          changed = true;
          return {
            ...m,
            sent: status !== "pending",
            delivered: status === "delivered" || status === "read",
            read: status === "read",
            pending: status === "pending",
          };
        });
        if (!changed) return;
        setBoundedMap(
          cacheRef.current,
          evtChatId,
          {
            ...current,
            messages: updated,
            latestCursor: latestCursor ?? current.latestCursor,
          },
          MAX_MESSAGE_CACHE_CHATS
        );
        if (currentChatRef.current.chatId === evtChatId) {
          setCurrentChat((prev) =>
            prev.chatId === evtChatId ? { ...prev, messages: updated } : prev
          );
        }
      },
    });

    return () => {
      unsubscribe();
    };
  }, [requestPage, ensureChatDetails]);

  // Ensure initial page / details / delta resync when active chat changes, plus fallback poll only if SSE is down
  useEffect(() => {
    const chatId = currentChat.chatId;
    if (!chatId) return;

    let active = true;
    const controller = new AbortController();
    const cached = cacheRef.current.get(chatId);
    const inFlightPrefetch = prefetchPromisesRef.current.get(chatId);

    if (cached?.initialized) {
      // Catch any messages missed while cached (e.g. during bootstrap or tab switch) with a conditional delta
      if (!isBackendEventStreamConnected()) {
        void requestPage(chatId, "newer", true);
      }
    } else if (inFlightPrefetch) {
      void inFlightPrefetch.then((ok) => {
        if (active && !ok && !cacheRef.current.get(chatId)?.initialized) {
          void requestPage(chatId, "initial");
        }
      });
    } else {
      void requestPage(chatId, "initial");
    }

    if (!detailsCacheRef.current.has(chatId)) {
      void ensureChatDetails(chatId, controller.signal);
    }

    const fallbackInterval = setInterval(() => {
      if (!isBackendEventStreamConnected() && cacheRef.current.get(chatId)?.initialized) {
        void requestPage(chatId, "newer", true);
      }
    }, 8000);

    return () => {
      active = false;
      controller.abort();
      clearInterval(fallbackInterval);
      if (requestRef.current?.chatId === chatId) {
        requestRef.current.controller.abort();
      }
    };
  }, [currentChat.chatId, requestPage, ensureChatDetails]);

  // Conditional resync when visibility/tab returns to active
  useEffect(() => {
    const wasActive = prevPollingActiveRef.current;
    prevPollingActiveRef.current = pollingActive;
    const activeId = currentChatRef.current.chatId;
    if (!wasActive && pollingActive && activeId && cacheRef.current.get(activeId)?.initialized) {
      void requestPage(activeId, "newer", true);
    }
  }, [pollingActive, requestPage]);

  const loadCurrentChat = useCallback(
    (chat: Partial<CurrentChatData>) => {
      setCurrentChat((prev) => {
        const isNewChat = chat.chatId !== undefined && chat.chatId !== prev.chatId;
        if (!isNewChat) {
          return { ...prev, ...chat };
        }
        const nextId = chat.chatId ?? null;
        const cached = nextId ? cacheRef.current.get(nextId) : undefined;
        const summaryChat = nextId
          ? chatsRef.current.find((item) => item.id === nextId)
          : undefined;
        const details = nextId ? detailsCacheRef.current.get(nextId) : undefined;
        const header = nextId
          ? buildHeaderFromSummaryAndDetails(nextId, summaryChat, details)
          : { contact: null, group: null };
        const seededMessages = cached?.messages ?? summaryChat?.messages ?? [];

        return {
          ...prev,
          contact: header.contact,
          group: header.group,
          messages: seededMessages,
          hasMoreMessages: cached?.hasMore ?? false,
          isLoading: !cached?.initialized && seededMessages.length === 0,
          isInitialized: Boolean(cached?.initialized),
          error: null,
          ...chat,
        };
      });

      if (chat.chatId && chat.unreadCount) {
        const prevUnread = chat.unreadCount;
        const targetId = chat.chatId;
        markChatReadOptimistic(targetId);
        void markBackendChatRead(targetId, readReceiptsEnabled).catch((error) => {
          restoreChatUnread(targetId, prevUnread);
          setCurrentChat((current) =>
            current.chatId === targetId
              ? {
                  ...current,
                  error: error instanceof Error ? error.message : "Failed to mark chat read",
                }
              : current
          );
        });
      }
    },
    [readReceiptsEnabled, markChatReadOptimistic, restoreChatUnread]
  );

  const loadOlderMessages = useCallback(async () => {
    const chatId = currentChatRef.current.chatId;
    if (!chatId) return;
    if (olderRequestRef.current?.chatId === chatId) return olderRequestRef.current.promise;
    const promise = requestPage(chatId, "older").finally(() => {
      if (olderRequestRef.current?.promise === promise) olderRequestRef.current = null;
    });
    olderRequestRef.current = { chatId, promise };
    await promise;
  }, [requestPage]);

  const sendMessage = useCallback(
    (text: string) => {
      const trimmedText = text.trim();
      const chatId = currentChatRef.current.chatId;
      if (!chatId || !trimmedText) return false;

      const chat = chatsRef.current.find((item: Chat) => item.id === chatId);
      const fallbackContactId = typeof chat?.contactId === "string" ? chat.contactId : chatId;
      const optimisticId = `pending-${crypto.randomUUID()}`;
      const optimisticMessage: Message = {
        id: optimisticId,
        contactId: fallbackContactId,
        message: trimmedText,
        timestamp: new Date().toISOString(),
        isSentFromUser: true,
        sent: false,
        delivered: false,
        read: false,
        pending: true,
      };
      const cached = cacheRef.current.get(chatId);
      setBoundedMap(
        cacheRef.current,
        chatId,
        cached
          ? { ...cached, messages: mergeMessages(cached.messages, [optimisticMessage]) }
          : {
              messages: [optimisticMessage],
              nextCursor: null,
              latestCursor: null,
              hasMore: false,
              initialized: false,
            },
        MAX_MESSAGE_CACHE_CHATS
      );
      setCurrentChat((prev) =>
        prev.chatId === chatId
          ? { ...prev, messages: mergeMessages(prev.messages, [optimisticMessage]), error: null }
          : prev
      );
      recordOutgoingMessageOptimistic(chatId, optimisticMessage);

      void sendBackendMessage(chatId, trimmedText)
        .then((sentMessage) => {
          const message = backendMessageToMessage(sentMessage, fallbackContactId);
          const replaceOptimistic = (messages: Message[]) => {
            const withoutOptimistic = messages.filter(({ id }) => id !== optimisticId);
            return mergeMessages(withoutOptimistic, [message]);
          };
          const latestCache = cacheRef.current.get(chatId);
          if (latestCache) {
            setBoundedMap(
              cacheRef.current,
              chatId,
              {
                ...latestCache,
                messages: replaceOptimistic(latestCache.messages),
              },
              MAX_MESSAGE_CACHE_CHATS
            );
          }
          setCurrentChat((prev) =>
            prev.chatId === chatId
              ? {
                  ...prev,
                  messages: replaceOptimistic(prev.messages),
                  error: null,
                }
              : prev
          );
          recordOutgoingMessageOptimistic(chatId, message);
        })
        .catch((error) => {
          const markFailed = (messages: Message[]) =>
            messages.map((message) =>
              message.id === optimisticId ? { ...message, pending: false } : message
            );
          const latestCache = cacheRef.current.get(chatId);
          if (latestCache) {
            setBoundedMap(
              cacheRef.current,
              chatId,
              {
                ...latestCache,
                messages: markFailed(latestCache.messages),
              },
              MAX_MESSAGE_CACHE_CHATS
            );
          }
          setCurrentChat((prev) =>
            prev.chatId === chatId
              ? {
                  ...prev,
                  messages: markFailed(prev.messages),
                  error: error instanceof Error ? error.message : "Failed to send message",
                }
              : prev
          );
        });
      return true;
    },
    [recordOutgoingMessageOptimistic]
  );

  const selectionValue = useMemo<CurrentChatSelection>(
    () => ({
      chatId: currentChat.chatId,
      typingContactId: currentChat.contact?.typing ? currentChat.contact.id : undefined,
      loadCurrentChat,
      prefetchChat,
    }),
    [
      currentChat.chatId,
      currentChat.contact?.typing,
      currentChat.contact?.id,
      loadCurrentChat,
      prefetchChat,
    ]
  );

  const value = useMemo(
    () => ({ ...currentChat, loadCurrentChat, prefetchChat, sendMessage, loadOlderMessages }),
    [currentChat, loadCurrentChat, prefetchChat, sendMessage, loadOlderMessages]
  );

  return (
    <CurrentChatSelectionContext.Provider value={selectionValue}>
      <CurrentChatContext.Provider value={value}>{children}</CurrentChatContext.Provider>
    </CurrentChatSelectionContext.Provider>
  );
}
