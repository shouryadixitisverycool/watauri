const timeFormatter = new Intl.DateTimeFormat("en-US", {
  hour: "numeric",
  minute: "2-digit",
  hour12: true,
});

const weekdayFormatter = new Intl.DateTimeFormat("en-US", {
  weekday: "long",
});

const shortDateFormatter = new Intl.DateTimeFormat("en-US", {
  weekday: "short",
  month: "short",
  day: "numeric",
});

const MAX_CACHE_SIZE = 2000;
const parsedMsCache = new Map<string, number>();
const formattedTimeCache = new Map<string | number, string>();
const dayKeyCache = new Map<string | number, string>();

function trimCache<K, V>(cache: Map<K, V>) {
  if (cache.size > MAX_CACHE_SIZE) {
    cache.clear();
  }
}

export function parseTimestampMs(timestamp: number | string): number {
  if (typeof timestamp === "number") {
    return timestamp < 1e12 ? timestamp * 1000 : timestamp;
  }
  const cached = parsedMsCache.get(timestamp);
  if (cached !== undefined) return cached;
  const ms = Date.parse(timestamp);
  trimCache(parsedMsCache);
  parsedMsCache.set(timestamp, ms);
  return ms;
}

export const formatTime = (timestamp: number | string) => {
  const cached = formattedTimeCache.get(timestamp);
  if (cached !== undefined) return cached;

  const ms = parseTimestampMs(timestamp);
  const formatted = Number.isNaN(ms)
    ? String(timestamp)
    : timeFormatter.format(new Date(ms));

  trimCache(formattedTimeCache);
  formattedTimeCache.set(timestamp, formatted);
  return formatted;
};

export function getMessageDayKey(timestamp: number | string): string {
  const cached = dayKeyCache.get(timestamp);
  if (cached !== undefined) return cached;

  const ms = parseTimestampMs(timestamp);
  if (Number.isNaN(ms)) return String(timestamp);
  const d = new Date(ms);
  const key = `${d.getFullYear()}-${d.getMonth()}-${d.getDate()}`;
  trimCache(dayKeyCache);
  dayKeyCache.set(timestamp, key);
  return key;
}

export function formatMessageDayLabel(timestamp: number | string): string {
  const ms = parseTimestampMs(timestamp);
  if (Number.isNaN(ms)) return String(timestamp);

  const date = new Date(ms);
  const today = new Date();
  const todayStart = new Date(today.getFullYear(), today.getMonth(), today.getDate()).getTime();
  const dateStart = new Date(date.getFullYear(), date.getMonth(), date.getDate()).getTime();
  const daysAgo = Math.round((todayStart - dateStart) / 86_400_000);

  if (daysAgo === 0) return "Today";
  if (daysAgo === 1) return "Yesterday";
  if (daysAgo > 1 && daysAgo < 7) return weekdayFormatter.format(date);
  return shortDateFormatter.format(date);
}

export const getTimestamp = () => Math.floor(Date.now() / 1000);

export const getDisplayNameFromJid = (jid: string) => {
  const [user] = jid.split("@");
  return user || jid || "Unknown chat";
};

export const isPhonePlaceholder = (name?: string) =>
  Boolean(name && /^\+?[\d\s∙•*….-]+$/u.test(name));

export const normalizeJid = (jid: string) => jid.replace(/:\d+(?=@)/, "");
