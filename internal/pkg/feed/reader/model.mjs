const idPattern = /^[0-9a-f]{32}$/i;
const discussion = /^https:\/\/news\.ycombinator\.com\/item\?id=[1-9][0-9]{0,9}$/;
const prefix = "mynews:v1:";

// Treat both the feed and local snapshots as untrusted. Never use stored hrefs.
function story({ id, title, url, publishedAt, summary = "", score }) {
  if (typeof id !== "string" || !idPattern.test(id) ||
      typeof title !== "string" || !title.trim() || title.length > 1024 ||
      typeof summary !== "string" || summary.length > 1280 ||
      typeof publishedAt !== "string" || !Number.isFinite(Date.parse(publishedAt)) ||
      typeof url !== "string" || url.length > 4096 || !/^https?:\/\//i.test(url) ||
      /[\s\\#]/.test(url) || (url.includes("?") && !discussion.test(url))) {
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
  // Don't navigate to literal IPs or HN items without an ID.
  const missingID = domain === "news.ycombinator.com" && !link.search &&
    /^\/item\/*$/.test(decodeURIComponent(link.pathname));
  const href = numeric || missingID ? "" : link.href;
  const item = { id, title, url, publishedAt, domain, href, summary: useful(summary) };
  if (Number.isInteger(score) && score >= 0 && score <= 100) item.score = score;
  return item;
}

export function parseFeed(doc) {
  if (doc?.version !== 1 || !Array.isArray(doc.items) || doc.items.length > 500) {
    throw new Error("Invalid feed");
  }
  const items = [];
  for (const raw of doc.items) {
    try {
      items.push(story({ ...raw, score: doc.scores?.[raw.id] }));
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
  const response = await request("/reader.json", {
    mode: "same-origin", credentials: "omit", redirect: "error", cache: "no-cache",
    signal: AbortSignal.timeout(15000),
  });
  if (!response.ok) throw new Error("Feed unavailable");
  return parseFeed(await response.json());
}

function eligible(item) {
  return item.href.startsWith("https:") && !new URL(item.href).port;
}

async function publisher(item, route, signal, request) {
  const { id, href } = story(item);
  if (!eligible({ href })) return { status: 404 };
  return request(`/${route}/${id}`, {
    method: "GET", headers: { "X-MyNews-Preview": "1" },
    mode: "same-origin", credentials: "omit", redirect: "error", cache: "no-store",
    signal: signal ? AbortSignal.any([signal, AbortSignal.timeout(12000)]) : AbortSignal.timeout(14000),
  });
}

export async function loadPreview(item, signal, request = fetch) {
  const response = await publisher(item, "preview", signal, request);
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

function useful(value) {
  if (typeof value !== "string" || value.length > 1280) return "";
  const text = value.trim();
  return /^(?:(?:\d+\s+)?comments?|read more|continue reading|discussion)[.…!]?$/i.test(text) ? "" : text;
}

export async function loadCard(item, request = fetch) {
  const response = await publisher(item, "card", null, request);
  if (response.status === 429 || response.status >= 500) throw new Error("Card temporarily unavailable");
  if (!response.ok) return {};
  const { site, title, description, excerpt, thumbnail } = await response.json() ?? {};
  const card = { site: useful(site), title: useful(title), description: useful(description), excerpt: useful(excerpt) };
  if (typeof thumbnail === "string" && thumbnail.length < 524288 &&
      /^data:image\/jpeg;base64,\/9j\/[a-zA-Z0-9+/]*={0,2}$/.test(thumbnail)) card.thumbnail = thumbnail;
  return card;
}

// Fill free slots from the current viewport, not a backlog of scrolled-past
// stories. Leave half the peer budget for assets, refreshes and previews.
export class Cards {
  cache = new Map();
  pending = new Set();
  starts = [];

  constructor(load = loadCard, clock = Date.now) {
    this.load = load;
    this.clock = clock;
  }

  get(item) {
    const entry = this.cache.get(item.id);
    if (entry?.url === item.url) return entry.card;
  }

  fill(candidates, apply) {
    const jobs = [];
    const now = this.clock();
    this.starts = this.starts.filter(start => start > now - 60000);
    for (const item of candidates) {
      if (this.pending.size >= 2 || this.starts.length >= 30) break;
      const cached = this.cache.get(item.id);
      const previous = cached?.url === item.url ? cached : undefined;
      if (now < previous?.retryAt || this.pending.has(item.id) || !eligible(item)) continue;
      this.starts.push(now);
      this.pending.add(item.id);
      jobs.push(this.load(item).catch(() => undefined).then(result => {
        this.pending.delete(item.id);
        // Back off during outages. Once text is available, recheck a missing image only once.
        let retryAt = Infinity;
        if (!previous?.card && !result?.thumbnail) {
          const minutes = !result && previous ? 10 : 1;
          retryAt = this.clock() + minutes * 60000;
        }
        const card = result ?? previous?.card;
        if (previous?.card && result) {
          for (const [key, text] of Object.entries(previous.card)) card[key] ||= text;
        }
        this.cache.set(item.id, { url: item.url, card, retryAt });
        if (this.cache.size > 64) this.cache.delete(this.cache.keys().next().value);
        apply(item, card);
      }));
    }
    return jobs;
  }
}

export function copyFor(item, card = {}) {
  const normalize = value => value.toLowerCase().replace(/[\s.?!…]+$/u, "").replace(/\s+/g, " ");
  const seen = new Set([normalize(item.title)]);
  const lines = [];
  function add(value) {
    const text = useful(value);
    if (!text || seen.has(normalize(text))) return false;
    seen.add(normalize(text));
    lines.push(text);
    return true;
  }
  add(card.title);
  const summary = add(item.summary);
  if (!add(card.description) && !summary) add(card.excerpt);
  return lines;
}

// IDs identify arrivals. Allow for publishers polling out of order, but
// don't notify for a historical import after an empty or restored feed.
const arrivalWindow = 24 * 60 * 60 * 1000;
export class FeedUpdates {
  busy = false;
  newest = null;
  seen = new Set();

  constructor(read) { this.read = read; }

  async refresh(load = loadFeed) {
    if (this.busy) return;
    this.busy = true;
    try {
      const items = await load();
      const arrivals = items.filter(item => this.newest !== null &&
        Date.parse(item.publishedAt) >= this.newest - arrivalWindow &&
        !this.seen.has(item.id) && !this.read.has(item.id));
      const baseline = items.length ? 0 : Date.now();
      this.newest = Math.max(this.newest ?? baseline, ...items.map(item => Date.parse(item.publishedAt)));
      for (const item of items) {
        this.seen.delete(item.id);
        this.seen.add(item.id);
      }
      if (this.seen.size > 2000) this.seen = new Set([...this.seen].slice(-1000));
      return { items, arrivals };
    } finally {
      this.busy = false;
    }
  }
}

const alertKey = `${prefix}alerts`;
export class Alerts {
  optedIn = false;
  unavailable = false;

  constructor(api, storage) {
    this.api = api;
    this.storage = storage;
    this.sync(alertKey);
  }

  sync(key) {
    if (key !== null && key !== alertKey) return;
    try { this.optedIn = this.storage?.getItem(alertKey) === "1"; }
    catch { this.optedIn = false; }
  }

  get enabled() { return this.optedIn && this.api?.permission === "granted" && !this.unavailable; }

  async toggle() {
    if (!this.api || this.api.permission === "denied") return;
    const enable = !this.enabled;
    try {
      if (enable && this.api.permission !== "granted" &&
          await this.api.requestPermission() !== "granted") return;
      this.optedIn = enable;
    } catch {
      this.unavailable = true;
      return;
    }
    try {
      if (this.optedIn) this.storage?.setItem(alertKey, "1");
      else this.storage?.removeItem(alertKey);
    } catch { /* Use the current tab if storage is blocked. */ }
  }

  send(arrivals, onClick) {
    if (!this.enabled || !arrivals.length) return;
    try {
      const title = arrivals.length === 1 ? "New story" : `${arrivals.length} new stories`;
      const note = new this.api(`MyNews · ${title}`, {
        body: arrivals.slice(0, 3).map(item => item.title.slice(0, 120)).join("\n"),
        tag: `mynews-${arrivals[0].id}`,
      });
      note.onclick = () => { note.close(); onClick(); };
    } catch { this.unavailable = true; }
  }
}

export function selectStories(live, library, view, query, domain) {
  const source = view === "saved"
    ? savedStories(live, library)
    : live;
  const term = query.trim().toLowerCase();
  return source.filter(item => {
    if (domain && domain !== item.domain) return false;
    if (view === "unread" && library.read.has(item.id)) return false;
    if (view === "read" && !library.read.has(item.id)) return false;
    return !term || [item.title, item.summary, item.domain].some(text => text.toLowerCase().includes(term));
  });
}

// The reader keys mounted rows by story identity, even across feed refreshes.
const recoveredStories = new WeakMap();

function savedStories(live, library) {
  // Old snapshots lost the HN ID. Restore only a matching live link, in memory.
  const links = new Map(live.filter(item => discussion.test(item.url)).map(item => [item.id, item.url]));
  return [...library.saved.values()].map(item => {
    if (item.url !== "https://news.ycombinator.com/item" || !links.has(item.id)) return item;
    const url = links.get(item.id);
    const cached = recoveredStories.get(item);
    if (cached?.url === url) return cached;
    const recovered = story({ ...item, url });
    recoveredStories.set(item, recovered);
    return recovered;
  }).sort((a, b) => Date.parse(b.publishedAt) - Date.parse(a.publishedAt));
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
        const { id, title, url, publishedAt, summary, score } = item;
        this.storage.setItem(key, JSON.stringify({ id, title, url, publishedAt, summary, score }));
      }
    } catch {
      this.warning = "Storage is full or blocked. Some changes last only in this tab.";
    }
  }
}
