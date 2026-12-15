import {
  createContext,
  PropsWithChildren,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { BackendUser, listBackendContactsPage, subscribeBackendEvents } from "../backend";
import { getDisplayNameFromJid, isPhonePlaceholder } from "../utils";

export type Contact = {
  id: string;
  displayName: string;
  contactAvatar: string;
  statusMessage: string;
  phone?: string;
  isSaved?: boolean;
  typing?: boolean;
};

export type Contacts = {
  contacts: Contact[];
  dictionary: [string, Contact[]][];
  isLoading: boolean;
  hasMore: boolean;
  error: string | null;
  filteredContacts: Contact[];
  search: string;
};

export type ContactsContextType = Contacts & {
  filterContacts: (search: string) => void;
  getContact: (id: string) => Contact | undefined;
  setIsContactTyping: (id: string, typing: boolean) => void;
  ensureLoaded: () => void;
  prefetchContacts: () => void;
  loadMoreContacts: () => void;
};

export const ContactsContext = createContext<ContactsContextType | undefined>(
  undefined
);

const CONTACTS_PAGE_SIZE = 60;
const MAX_SEARCH_CACHE_ENTRIES = 50;

export function toContact(user: BackendUser): Contact {
  const phone =
    user.phoneNumber ||
    (user.id.endsWith("@s.whatsapp.net") ? getDisplayNameFromJid(user.id) : undefined);
  return {
    id: user.id,
    displayName:
      user.name ||
      (!isPhonePlaceholder(user.pushName) ? user.pushName : undefined) ||
      getDisplayNameFromJid(user.id),
    contactAvatar: user.avatar ?? "",
    statusMessage: user.status ?? "",
    phone,
    isSaved: user.isSaved ?? Boolean(user.name),
  };
}

function generateDictionary(data: Contact[]): [string, Contact[]][] {
  const map = new Map<string, Contact[]>();
  for (const contact of data) {
    const firstLetter = contact.displayName.charAt(0).toUpperCase() || "#";
    const existing = map.get(firstLetter);
    if (existing) {
      existing.push(contact);
    } else {
      map.set(firstLetter, [contact]);
    }
  }
  return Array.from(map);
}

export default function ContactsProvider({ children }: PropsWithChildren) {
  const [state, setState] = useState<{
    contacts: Contact[];
    isLoading: boolean;
    hasMore: boolean;
    error: string | null;
    search: string;
  }>({
    contacts: [],
    isLoading: false,
    hasMore: false,
    error: null,
    search: "",
  });

  const activeQueryRef = useRef<string>("");
  const loadedQueryRef = useRef<string | null>(null);
  const inFlightRef = useRef<AbortController | null>(null);
  const inFlightQueryRef = useRef<string | null>(null);
  const appendControllerRef = useRef<AbortController | null>(null);
  const nextOffsetRef = useRef<number | null>(null);
  const searchCacheRef = useRef(
    new Map<string, { contacts: Contact[]; hasMore: boolean; nextOffset: number | null }>()
  );

  const setCacheEntry = useCallback(
    (key: string, entry: { contacts: Contact[]; hasMore: boolean; nextOffset: number | null }) => {
      const cache = searchCacheRef.current;
      if (cache.size >= MAX_SEARCH_CACHE_ENTRIES && !cache.has(key)) {
        const oldest = cache.keys().next().value;
        if (oldest !== undefined) cache.delete(oldest);
      }
      cache.set(key, entry);
    },
    []
  );

  const fetchContactsPage = useCallback(
    async (query: string, offset = 0, append = false) => {
      const trimmed = query.trim();
      if (!append) {
        const cached = searchCacheRef.current.get(trimmed);
        if (cached) {
          loadedQueryRef.current = trimmed;
          nextOffsetRef.current = cached.nextOffset;
          setState((prev) => ({
            ...prev,
            contacts: cached.contacts,
            hasMore: cached.hasMore,
            isLoading: false,
            error: null,
          }));
          return;
        }
        if (inFlightRef.current && inFlightQueryRef.current === trimmed) {
          return;
        }
        inFlightRef.current?.abort();
        appendControllerRef.current?.abort();
        appendControllerRef.current = null;
      } else if (appendControllerRef.current) {
        return;
      }

      const controller = new AbortController();
      if (!append) {
        inFlightRef.current = controller;
        inFlightQueryRef.current = trimmed;
      } else {
        appendControllerRef.current = controller;
      }

      try {
        const page = await listBackendContactsPage({
          q: trimmed || undefined,
          limit: CONTACTS_PAGE_SIZE,
          offset,
          signal: controller.signal,
        });
        if (controller.signal.aborted) return;

        // Ignore stale response if the user already changed queries
        if (activeQueryRef.current !== trimmed) return;

        const mapped = page.contacts.map(toContact);
        const nextOffset = page.nextOffset ?? null;
        loadedQueryRef.current = trimmed;
        nextOffsetRef.current = nextOffset;

        if (!append) {
          setCacheEntry(trimmed, {
            contacts: mapped,
            hasMore: page.hasMore,
            nextOffset,
          });
        }

        setState((prev) => {
          if (activeQueryRef.current !== trimmed) return prev;
          const contacts = append ? [...prev.contacts, ...mapped] : mapped;
          if (append) {
            setCacheEntry(trimmed, {
              contacts,
              hasMore: page.hasMore,
              nextOffset,
            });
          }
          return {
            ...prev,
            contacts,
            hasMore: page.hasMore,
            isLoading: false,
            error: null,
          };
        });
      } catch (error) {
        if (controller.signal.aborted) return;
        setState((prev) => ({
          ...prev,
          isLoading: false,
          error: error instanceof Error ? error.message : "Failed to load contacts",
        }));
      } finally {
        if (!append && inFlightRef.current === controller) {
          inFlightRef.current = null;
          inFlightQueryRef.current = null;
        }
        if (append && appendControllerRef.current === controller) {
          appendControllerRef.current = null;
        }
      }
    },
    [setCacheEntry]
  );

  // Invalidate contacts cache whenever contacts sync completes or SSE resyncs
  useEffect(() => {
    const invalidate = () => {
      searchCacheRef.current.clear();
      if (loadedQueryRef.current !== null) {
        void fetchContactsPage(activeQueryRef.current, 0, false);
      }
    };
    return subscribeBackendEvents({
      onContactsUpdated: invalidate,
      onResync: invalidate,
    });
  }, [fetchContactsPage]);

  const ensureLoaded = useCallback(() => {
    const query = activeQueryRef.current;
    if (searchCacheRef.current.has(query)) {
      if (loadedQueryRef.current !== query) {
        void fetchContactsPage(query, 0, false);
      }
      return;
    }
    if (inFlightRef.current && inFlightQueryRef.current === query) return;
    void fetchContactsPage(query, 0, false);
  }, [fetchContactsPage]);

  const prefetchContacts = useCallback(() => {
    const query = activeQueryRef.current;
    if (
      searchCacheRef.current.has(query) ||
      (inFlightRef.current && inFlightQueryRef.current === query)
    ) {
      return;
    }
    void fetchContactsPage(query, 0, false);
  }, [fetchContactsPage]);

  const loadMoreContacts = useCallback(() => {
    const offset = nextOffsetRef.current;
    if (offset === null || !state.hasMore || appendControllerRef.current) return;
    void fetchContactsPage(activeQueryRef.current, offset, true);
  }, [fetchContactsPage, state.hasMore]);

  const filterContacts = useCallback(
    (search: string) => {
      activeQueryRef.current = search.trim();
      setState((prev) => ({ ...prev, search }));
      void fetchContactsPage(search, 0, false);
    },
    [fetchContactsPage]
  );

  const contactMap = useMemo(
    () =>
      new Map(
        state.contacts.flatMap((contact) => [
          [contact.id, contact] as const,
          ...(contact.phone ? [[contact.phone, contact] as const] : []),
        ])
      ),
    [state.contacts]
  );

  const filteredContacts = useMemo(() => {
    const normalizedSearch = state.search.trim().toLowerCase();
    if (!normalizedSearch) return state.contacts;
    // Server already matched displayName, pushName, and JID when loadedQuery matches
    if (loadedQueryRef.current === normalizedSearch) return state.contacts;
    return state.contacts.filter(
      (contact) =>
        contact.displayName.toLowerCase().includes(normalizedSearch) ||
        contact.id.toLowerCase().includes(normalizedSearch) ||
        Boolean(contact.phone?.includes(normalizedSearch))
    );
  }, [state.contacts, state.search]);

  const dictionary = useMemo(() => generateDictionary(filteredContacts), [filteredContacts]);

  const getContact = useCallback((id: string) => contactMap.get(id), [contactMap]);

  const setIsContactTyping = useCallback((id: string, typing: boolean) => {
    setState((prev) => {
      const contactIndex = prev.contacts.findIndex((contact) => contact.id === id);
      if (contactIndex === -1) return prev;
      return {
        ...prev,
        contacts: prev.contacts.map((contact, index) =>
          index === contactIndex ? { ...contact, typing } : contact
        ),
      };
    });
  }, []);

  const value = useMemo(
    () => ({
      ...state,
      dictionary,
      filteredContacts,
      filterContacts,
      getContact,
      setIsContactTyping,
      ensureLoaded,
      prefetchContacts,
      loadMoreContacts,
    }),
    [
      state,
      dictionary,
      filteredContacts,
      filterContacts,
      getContact,
      setIsContactTyping,
      ensureLoaded,
      prefetchContacts,
      loadMoreContacts,
    ]
  );

  return (
    <ContactsContext.Provider value={value}>
      {children}
    </ContactsContext.Provider>
  );
}
