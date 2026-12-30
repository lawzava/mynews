const idPattern = /^[0-9a-f]{32}$/i;
const prefix = "mynews:v1:";

// Treat both the feed and local snapshots as untrusted. Never use stored hrefs.
function story({ id, title, url, publishedAt, summary = "" }) {
  if (typeof id !== "string" || !idPattern.test(id) ||
      typeof title !== "string" || !title.trim() || title.length > 1024 ||
      typeof summary !== "string" || summary.length > 1280 ||
      typeof publishedAt !== "string" || !Number.isFinite(Date.parse(publishedAt)) ||
      typeof url !== "string" || url.length > 4096 || !/^https?:\/\//i.test(url) || /[\s\\?#]/.test(url)) {
    throw new Error("Invalid story");
  }
  const link = new URL(url);
  const domain = link.hostname;
  const numeric = domain.startsWith("[") || /^\d+\.\d+\.\d+\.\d+$/.test(domain);
  if (link.username || link.password || link.port === "0" ||
      (!numeric && !/^([a-z0-9-]+\.)+[a-z]{2,63}$/.test(domain)) ||
      /\.(localhost|local)$/.test(domain) || (numeric && !/^https?:\/\/(?:\[|(?:\d+\.){3}\d+)/i.test(url))) {
    throw new Error("Invalid story URL");
  }
  // Don't navigate to literal IPs. Query stripping also removes the only
  // story identifier on Hacker News.
  const missingID = domain === "news.ycombinator.com" && /^\/item\/*$/.test(decodeURIComponent(link.pathname));
  const href = numeric || missingID ? "" : link.href;
  summary = summary.trim();
  return { id, title, url, publishedAt, domain, href, summary: /^comments$/i.test(summary) ? "" : summary };
}

export function parseFeed(doc) {
  if (doc?.version !== 1 || !Array.isArray(doc.items) || doc.items.length > 500) {
    throw new Error("Invalid feed");
  }
  const items = [];
  for (const raw of doc.items) {
    try {
      items.push(story(raw));
    } catch {
      // Browser URL and text validation can reject an individual publisher's story.
      continue;
    }
  }
  if (doc.items.length && !items.length) throw new Error("No usable stories");
  if (new Set(items.map(item => item.id)).size !== items.length) throw new Error("Duplicate story");
  return items;
}

export async function loadFeed(request = fetch) {
  const response = await request("/feed.json", {
    mode: "same-origin", credentials: "omit", redirect: "error", cache: "no-cache",
    signal: AbortSignal.timeout(15000),
  });
  if (!response.ok) throw new Error("Feed unavailable");
  return parseFeed(await response.json());
}

export async function loadPreview(item, signal, request = fetch) {
  const { id, href } = story(item);
  if (!href || !href.startsWith("https:") || new URL(href).port) return { status: 404 };
  const response = await request(`/preview/${id}`, {
    method: "GET", headers: { "X-MyNews-Preview": "1" },
    mode: "same-origin", credentials: "omit", redirect: "error", cache: "no-store",
    signal: AbortSignal.any([signal, AbortSignal.timeout(12000)]),
  });
  if (!response.ok) return { status: response.status };

  const { paragraphs, truncated } = await response.json() ?? {};
  if (typeof truncated !== "boolean" || !Array.isArray(paragraphs) ||
      !paragraphs.length || paragraphs.length > 300) throw new Error("Invalid preview");
  const encoder = new TextEncoder();
  let bytes = 0;
  for (const text of paragraphs) {
    if (typeof text !== "string") throw new Error("Invalid preview");
    bytes += encoder.encode(text).byteLength;
    if (bytes > 65536) throw new Error("Invalid preview");
  }
  const prose = paragraphs.filter(text => text.trim());
  if (!prose.length) throw new Error("Invalid preview");
  return { paragraphs: prose, truncated };
}

export function selectStories(live, library, view, query, domain) {
  const source = view === "saved"
    ? [...library.saved.values()].sort((a, b) => Date.parse(b.publishedAt) - Date.parse(a.publishedAt))
    : live;
  const term = query.trim().toLowerCase();
  return source.filter(item => {
    if (domain && domain !== item.domain) return false;
    if (view === "unread" && library.read.has(item.id)) return false;
    if (view === "read" && !library.read.has(item.id)) return false;
    return !term || [item.title, item.summary, item.domain].some(text => text.toLowerCase().includes(term));
  });
}

// One key per flag and ID. A stale tab cannot overwrite another story or flag.
export class Library {
  read = new Set();
  saved = new Map();
  warning = "";

  constructor(storage) {
    try {
      this.storage = storage ?? window.localStorage;
      this.sync(null);
    } catch {
      this.warning = "Storage is blocked. Changes last only in this tab.";
    }
  }

  sync(key) {
    try {
      if (key === null) {
        const keys = Array.from({ length: this.storage.length }, (_, i) => this.storage.key(i));
        this.read.clear();
        this.saved.clear();
        for (const name of keys) if (name) this.sync(name);
        return;
      }
      if (!key.startsWith(prefix)) return;
      const [flag, id, extra] = key.slice(prefix.length).split(":");
      if (extra !== undefined || !idPattern.test(id) || !["saved", "read"].includes(flag)) return;
      const value = this.storage.getItem(key);
      if (value === null) {
        this[flag].delete(id);
      } else if (flag === "read" && value === "1") {
        this.read.add(id);
      } else if (flag === "saved") {
        const item = story(JSON.parse(value));
        if (item.id !== id) throw new Error("Mismatched bookmark");
        this.saved.set(id, item);
      } else {
        throw new Error("Invalid read flag");
      }
    } catch {
      this.warning = "Some saved stories or read marks could not be loaded.";
    }
  }

  set(flag, item, on) {
    const key = `${prefix}${flag}:${item.id}`;
    if (!on) this[flag].delete(item.id);
    else if (flag === "saved") this.saved.set(item.id, item);
    else this.read.add(item.id);
    try {
      if (!on) this.storage.removeItem(key);
      else if (flag === "read") this.storage.setItem(key, "1");
      else {
        const { id, title, url, publishedAt, summary } = item;
        this.storage.setItem(key, JSON.stringify({ id, title, url, publishedAt, summary }));
      }
    } catch {
      this.warning = "Storage is full or blocked. Some changes last only in this tab.";
    }
  }
}
