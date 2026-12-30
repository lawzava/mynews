import test from "node:test";
import assert from "node:assert/strict";
import { Library, parseFeed, selectStories, loadFeed, loadPreview } from "./model.mjs";

const first = {
  id: "a".repeat(32), title: "Early edition", summary: " Comments ",
  url: "https://news.ycombinator.com/item", publishedAt: "2026-03-01T04:05:06Z",
};
const second = { ...first, id: "b".repeat(32), title: "Evening edition", summary: "The Arctic" };
const third = { ...second, id: "c".repeat(32), url: "https://example.org/news" };
const document = { version: 1, items: [first, second, third] };

class Storage extends Map {
  get length() { return this.size; }
  key(i) { return [...this.keys()][i]; }
  getItem(key) { return this.get(key) ?? null; }
  removeItem(key) { this.delete(key); }
  setItem(key, value) { this.set(key, value); }
}

test("v1 stories keep distinct IDs when public links collapse; no filler or invented query", () => {
  const [a, b, c] = parseFeed(document);
  assert.equal(a.summary, "");
  assert.equal(b.summary, "The Arctic");
  assert.equal(a.domain, "news.ycombinator.com");
  assert.equal(a.href, "");
  assert.equal(b.href, "");
  assert.equal(c.href, third.url);
  assert.equal(parseFeed({ version: 1, items: [{ ...third, summary: undefined }] })[0].summary, "");
});

test("reject malformed responses and links outside the public contract", () => {
  for (const bad of [null, {}, { ...document, version: 2 }, { version: 1, items: [first, first] }]) {
    assert.throws(() => parseFeed(bad));
  }
  for (const url of ["javascript:alert(1)", "//example.org", "https://me@example.org",
    "https://example.org/?id=123", "http://127.1", "http://localhost/", "https://host.local"]) {
    assert.throws(() => parseFeed({ version: 1, items: [{ ...first, url }] }));
  }
  for (const bad of [{ id: "1" }, { title: " " }, { publishedAt: "invalid" }, { summary: {} }]) {
    assert.throws(() => parseFeed({ version: 1, items: [{ ...first, ...bad }] }));
  }
});

test("one unreadable item does not hide the rest of the feed", () => {
  const invalid = { ...second, title: "\uFEFF" };
  const unsafe = { ...second, url: "javascript:alert(1)" };
  const mixed = parseFeed({ version: 1, items: [first, invalid, unsafe, third] });
  assert.deepEqual(mixed.map(item => item.id), [first.id, third.id]);
  assert.throws(() => parseFeed({ version: 1, items: [invalid, unsafe] }));
  assert.deepEqual(parseFeed({ version: 1, items: [] }), []);
});

test("search, domain and view intersect; saved snapshots outlive feed rollover and reload", () => {
  const storage = new Storage();
  const live = parseFeed(document);
  const [a, b] = live;
  const library = new Library(storage);
  library.set("saved", b, true);
  library.set("read", a, true);
  assert.deepEqual(selectStories(live, library, "all", "  ARCTIC ", b.domain), [b]);
  assert.deepEqual(selectStories(live, library, "read", "edition", b.domain), [a]);
  assert.deepEqual(selectStories(live, library, "unread", "ycombinator", ""), [b]);
  assert.deepEqual(selectStories(live, library, "saved", "", "example.org"), []);

  const restored = new Library(storage);
  const next = parseFeed({ version: 1, items: Array.from({ length: 500 }, (_, i) =>
    ({ ...third, id: i.toString(16).padStart(32, "0") })) });
  assert.deepEqual(selectStories(next, restored, "saved", "", ""), [b]);
  assert.deepEqual(selectStories(next, restored, "read", "", ""), []);
  assert.equal(restored.read.has(a.id), true);
  restored.set("saved", b, false);
  restored.set("read", a, false);
  assert.equal(storage.size, 0);
});

test("saved records revalidate story data and ignore forged derived fields", () => {
  const storage = new Storage();
  const [a] = parseFeed(document);
  new Library(storage).set("saved", a, true);
  const key = storage.key(0);
  storage.set(key, JSON.stringify({ ...a, href: "javascript:alert(1)" }));
  assert.equal(new Library(storage).saved.get(a.id).href, "");
  for (const bad of [{ url: "javascript:alert(1)" }, { id: third.id }]) {
    storage.set(key, JSON.stringify({ ...a, ...bad }));
    const restored = new Library(storage);
    assert.ok(restored.warning);
    assert.equal(restored.saved.size, 0);
  }
});

test("stale tabs write only the affected item and flag; sync reads the latest value", () => {
  const storage = new Storage();
  const left = new Library(storage);
  const right = new Library(storage);
  const [a, b] = parseFeed(document);
  left.set("saved", a, true);
  right.set("read", a, true);
  right.set("saved", b, true);
  const restored = new Library(storage);
  assert.equal(restored.saved.size, 2);
  assert.equal(restored.read.has(a.id), true);
  for (const key of storage.keys()) left.sync(key);
  assert.equal(left.saved.has(b.id), true);
  assert.equal(left.read.has(a.id), true);
  storage.clear();
  left.sync(null);
  assert.equal(left.saved.size, 0);
  assert.equal(left.read.size, 0);
});

test("corrupt, blocked or full storage warns without discarding usable state", () => {
  const storage = new Storage();
  const [a, b] = parseFeed(document);
  const writer = new Library(storage);
  writer.set("saved", a, true);
  writer.set("saved", b, true);
  storage.set(storage.key(0), "invalid");
  const library = new Library(storage);
  assert.ok(library.warning);
  assert.deepEqual([...library.saved.values()], [b]);
  storage.setItem = () => { throw new Error("quota"); };
  library.set("read", b, true);
  assert.ok(library.warning);
  assert.equal(library.read.has(b.id), true);
  const blocked = new Library(null);
  blocked.set("saved", a, true);
  assert.ok(blocked.warning);
  assert.equal(blocked.saved.has(a.id), true);
});

test("load only the fixed same-origin document; failed responses never replace results", async () => {
  let live = [];
  live = await loadFeed(async (path, options) => {
    assert.equal(path, "/feed.json");
    assert.equal(options.credentials, "omit");
    assert.equal(options.redirect, "error");
    return Response.json(document);
  });
  for (const response of [new Response("", { status: 503 }), Response.json({ version: 2, items: [] })]) {
    await assert.rejects(async () => { live = await loadFeed(async () => response); });
    assert.equal(live.length, 3);
  }
  assert.deepEqual(await loadFeed(async () => Response.json({ version: 1, items: [] })), []);
});

test("preview requests use only the public ID and return literal text, never bookmarked article data", async () => {
  const item = parseFeed(document)[2];
  const preview = { paragraphs: ["<strong>Text</strong>", "Second paragraph."], truncated: true };
  const controller = new AbortController();
  const result = await loadPreview(item, controller.signal, async (path, options) => {
    assert.equal(path, `/preview/${third.id}`);
    assert.equal(options.method, "GET");
    assert.equal(options.headers["X-MyNews-Preview"], "1");
    assert.equal(options.mode, "same-origin");
    assert.equal(options.credentials, "omit");
    assert.equal(options.redirect, "error");
    assert.equal(options.cache, "no-store");
    return Response.json({ ...preview, url: "https://other.example/" });
  });
  assert.deepEqual(result, preview);
  const storage = new Storage();
  new Library(storage).set("saved", item, true);
  assert.deepEqual(JSON.parse(storage.getItem(storage.key(0))), third);
});

test("unavailable links, non-HTTPS origins, nonstandard ports and invalid IDs never request previews", async () => {
  const signal = new AbortController().signal;
  const unexpected = () => assert.fail("unexpected request");
  for (const url of [first.url, first.url + "/", "https://192.0.2.1/a", "http://example.org/a", "https://example.org:8443/a"]) {
    const [item] = parseFeed({ version: 1, items: [{ ...first, url }] });
    if (url.startsWith(first.url)) assert.equal(item.href, "");
    assert.deepEqual(await loadPreview(item, signal, unexpected), { status: 404 });
  }
  const item = parseFeed(document)[2];
  await assert.rejects(loadPreview({ ...item, id: "../feed.json" }, signal, unexpected), /Invalid story/);
});

test("preview failures keep their status, and closing cancels the request", async () => {
  const item = parseFeed(document)[2];
  const controller = new AbortController();
  for (const status of [404, 429, 502, 503]) {
    const result = await loadPreview(item, controller.signal, async () => new Response("", { status }));
    assert.deepEqual(result, { status });
  }
  await assert.rejects(loadPreview(item, controller.signal, async (_, { signal }) => {
    assert.equal(signal.aborted, false);
    controller.abort();
    signal.throwIfAborted();
  }), { name: "AbortError" });
});

test("preview validates paragraph count, UTF-8 bytes, text and truncation before display", async () => {
  const item = parseFeed(document)[2];
  const load = body => loadPreview(item, new AbortController().signal, async () => Response.json(body));
  const limit = { paragraphs: ["é".repeat(32768)], truncated: false };
  assert.deepEqual(await load(limit), limit);
  assert.deepEqual(await load({ paragraphs: ["\uFEFF", "Prose."], truncated: true }),
    { paragraphs: ["Prose."], truncated: true });
  for (const paragraphs of [null, {}, [], [" "], ["ok", 1], Array(301).fill("a"), [...limit.paragraphs, "a"]]) {
    await assert.rejects(load({ paragraphs, truncated: false }), /Invalid preview/);
  }
  for (const body of [null, {}, { paragraphs: ["text"], truncated: "false" }]) {
    await assert.rejects(load(body), /Invalid preview/);
  }
});
