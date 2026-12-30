import test from "node:test";
import assert from "node:assert/strict";
import { Library, parseFeed, selectStories, loadFeed, loadPreview } from "./model.mjs";
import * as reader from "./model.mjs";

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

test("HN discussions keep Open original on preview failure, including saved stories", async () => {
  const url = first.url + "?id=51122670";
  const [item] = parseFeed({ version: 1, items: [{ ...first, url }] });
  const storage = new Storage();
  new Library(storage).set("saved", item, true);
  const saved = new Library(storage).saved.get(first.id);
  for (const story of [item, saved]) {
    const result = await loadPreview(story, null, async path => {
      assert.equal(path, `/preview/${first.id}`);
      return new Response(null, { status: 502 });
    });
    assert.deepEqual(result, { status: 502 });
    assert.equal(story.href, url);
  }
});

test("only canonical HN item queries pass feed and saved snapshot validation", () => {
  const storage = new Storage();
  for (const url of [
    ...["", "0", "01", "-1", "+1", "%31", "1.5", "12345678901", "1&id=1", "1&x", "1#", "1#x"]
      .map(value => `${first.url}?id=${value}`),
    first.url + "/?id=1", "http://news.ycombinator.com/item?id=1", "https://news.ycombinator.com:443/item?id=1",
    "https://news.ycombinator.com.evil.org/item?id=1", "https://me@news.ycombinator.com/item?id=1",
    "https://news.ycombinator.com/%69tem?id=1", "https://news.ycombinator.com/x/../item?id=1",
  ]) {
    const item = { ...first, url, href: first.url + "?id=1" };
    assert.throws(() => parseFeed({ version: 1, items: [item] }), url);
    storage.set(`mynews:v1:saved:${first.id}`, JSON.stringify(item));
    assert.equal(new Library(storage).saved.size, 0, url);
  }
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

test("legacy HN bookmarks borrow only the matching live discussion link", async () => {
  const storage = new Storage();
  const [legacy] = parseFeed(document);
  new Library(storage).set("saved", legacy, true);
  const library = new Library(storage);
  const saved = live => selectStories(live, library, "saved", "", "")[0];
  const url = first.url + "?id=51122670";
  const live = parseFeed({ version: 1, items: [{ ...first, title: "Updated title", url }] });
  const item = saved(live);
  assert.deepEqual(item, { ...legacy, url, href: url });
  assert.strictEqual(saved(live), item);
  assert.strictEqual(saved([{ ...live[0] }]), item);
  assert.deepEqual(await loadPreview(item, null, async path => {
    assert.equal(path, `/preview/${first.id}`);
    return new Response(null, { status: 502 });
  }), { status: 502 });
  const changedURL = first.url + "?id=51124671";
  const changed = saved([{ ...live[0], url: changedURL }]);
  assert.notStrictEqual(changed, item);
  assert.deepEqual(changed, { ...legacy, url: changedURL, href: changedURL });
  assert.equal(item.href, url);
  assert.deepEqual(saved([]), legacy);
  assert.deepEqual(saved([{ ...live[0], id: second.id }]), legacy);
  assert.deepEqual(saved([{ ...live[0], url: third.url }]), legacy);
  assert.deepEqual(saved([{ ...live[0], url: url + "&id=1" }]), legacy);
  assert.deepEqual(new Library(storage).saved.get(first.id), legacy);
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
    assert.equal(path, "/reader.json");
    assert.equal(options.cache, "no-cache");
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

test("reader scores are optional, bounded and preserved with bookmarks", () => {
  const [a, b, c] = parseFeed({ ...document, scores: { [second.id]: 0, [third.id]: 6 } });
  assert.equal(a.score, undefined);
  assert.equal(b.score, 0);
  assert.equal(c.score, 6);
  for (const score of [null, 101, -5, "6%", 3.141]) {
    assert.equal(parseFeed({ ...document, scores: { [first.id]: score } })[0].score, undefined);
  }
  const storage = new Storage();
  new Library(storage).set("saved", c, true);
  assert.deepEqual(new Library(storage).saved.get(c.id), c);
});

test("cards use guarded ID requests and keep only data JPEGs, distinct titles and useful copy", async () => {
  const item = parseFeed(document)[2];
  const data = { site: "Strict", title: "Engineering", description: "Comments", excerpt: "Fresh news",
    thumbnail: "data:image/jpeg;base64,/9j/AA==" };
  const card = await reader.loadCard(item, async (path, options) => {
    assert.equal(path, `/card/${third.id}`);
    assert.equal(options.headers["X-MyNews-Preview"], "1");
    assert.equal(options.mode, "same-origin");
    assert.equal(options.credentials, "omit");
    assert.equal(options.redirect, "error");
    return Response.json(data);
  });
  assert.equal(card.thumbnail, data.thumbnail);
  assert.deepEqual(reader.copyFor(item, card), ["Engineering", "The Arctic"]);
  assert.deepEqual(reader.copyFor({ ...item, summary: "" }, card), ["Engineering", "Fresh news"]);
  assert.deepEqual(reader.copyFor(item, { ...card, title: item.title.toUpperCase(), description: "The Arctic." }),
    ["The Arctic"]);
  assert.deepEqual(reader.copyFor(item, { ...card, description: "Details" }), ["Engineering", "The Arctic", "Details"]);
  for (const thumbnail of ["https://evil.org/", "data:image/svg+xml;base64,a", 7]) {
    const bad = await reader.loadCard(item, async () => Response.json({ ...data, thumbnail }));
    assert.ok(!bad.thumbnail);
  }
  await assert.rejects(reader.loadCard({ ...item, id: "../evil" }, () => assert.fail()));
});

test("refresh skips overlapping requests, initial items, repeats, read stories, failures and backfills", async () => {
  const read = new Set([third.id]);
  const feed = new reader.FeedUpdates(read);
  const failed = async () => { throw Error("offline"); };
  await assert.rejects(feed.refresh(failed));
  const baseline = feed.refresh(async () => [first]);
  assert.equal(await feed.refresh(() => assert.fail("overlap")), undefined);
  assert.deepEqual((await baseline).arrivals, []);
  await assert.rejects(feed.refresh(failed));
  const older = { ...second, id: "d".repeat(32), publishedAt: "2025-02-01T04:05:06Z" };
  const recent = { ...second, id: "e".repeat(32), publishedAt: "2026-03-01T05:05:06Z" };
  const load = async () => [recent, third, second, first, older];
  assert.deepEqual((await feed.refresh(load)).arrivals, [recent, second]);
  read.clear();
  await feed.refresh(async () => []);
  assert.deepEqual((await feed.refresh(load)).arrivals, []);
});

test("a slower source can deliver new unread stories behind the newest headline", async () => {
  const updates = new reader.FeedUpdates(new Set());
  const late = { ...second, publishedAt: "2026-03-01T04:00:00Z" };
  await updates.refresh(async () => [first]);
  assert.deepEqual((await updates.refresh(async () => [first, late])).arrivals, [late]);
  assert.deepEqual((await updates.refresh(async () => [first, late])).arrivals, []);
});

test("alerts require opt-in even when permission exists; group, focus, remember and turn off", async () => {
  const storage = new Storage();
  const sent = [];
  class BrowserNotification {
    static permission = "granted";
    constructor(title, options) { sent.push(this); this.title = title; this.options = options; }
    close() {}
  }
  const alerts = new reader.Alerts(BrowserNotification, storage);
  alerts.send([first]);
  assert.equal(sent.length, 0);
  await alerts.toggle();
  const restored = new reader.Alerts(BrowserNotification, storage);
  let clicked = false;
  restored.send([]);
  restored.send([first, second], () => { clicked = true; });
  assert.equal(sent.length, 1);
  assert.match(sent[0].title, /2/);
  assert.match(sent[0].options.body, /Early edition/);
  sent[0].onclick();
  assert.ok(clicked);
  await restored.toggle();
  new reader.Alerts(BrowserNotification, storage).send([first]);
  assert.equal(sent.length, 1);
});

test("unsupported, dismissed or denied alerts do not auto-prompt or subscribe", async () => {
  const storage = new Storage();
  let prompts = 0;
  const api = { permission: "default", requestPermission() { prompts++; return "default"; } };
  const alerts = new reader.Alerts(api, storage);
  assert.equal(prompts, 0);
  await alerts.toggle();
  assert.equal(alerts.enabled, false);
  api.permission = "denied";
  await alerts.toggle();
  assert.equal(prompts, 1);
  assert.equal(alerts.enabled, false);
  assert.equal(new reader.Alerts(undefined, storage).enabled, false);
});

test("permission reset followed by an explicit new grant enables alerts", async () => {
  const storage = new Storage();
  const api = { permission: "granted", requestPermission() { this.permission = "granted"; return "granted"; } };
  await new reader.Alerts(api, storage).toggle();
  api.permission = "default";
  const alerts = new reader.Alerts(api, storage);
  assert.equal(alerts.enabled, false);
  await alerts.toggle();
  assert.equal(alerts.enabled, true);
});

test("a reader starting empty does not alert when old history is restored", async () => {
  const updates = new reader.FeedUpdates(new Set());
  await updates.refresh(async () => []);
  const old = { ...first, publishedAt: "2001-01-01T00:00:00Z" };
  const recent = { ...second, publishedAt: new Date().toISOString() };
  assert.deepEqual((await updates.refresh(async () => [recent, old])).arrivals, [recent]);
});

test("a temporarily unavailable card can recover without a page reload or retry storm", async () => {
  const item = parseFeed(document)[2];
  let now = 100;
  const queue = new reader.Cards(async () => {
    if (now < 60000) throw Error("offline");
    return { title: "Recovered" };
  }, () => now);
  await Promise.all(queue.fill([item], () => {}));
  assert.equal(queue.fill([item], () => {}).length, 0);
  now += 60000;
  await Promise.all(queue.fill([item], () => {}));
  assert.equal(queue.get(item).title, "Recovered");
});

test("card 502 and missing image each get a bounded chance to recover", async () => {
  const item = parseFeed(document)[2];
  const thumbnail = "data:image/jpeg;base64,/9j/AA==";
  const replies = [new Response(null, { status: 502 }), Response.json({ title: "Partial" }),
    Response.json({ thumbnail })];
  let now = 0;
  const queue = new reader.Cards(story => reader.loadCard(story, async () => replies.shift()), () => now);
  const fill = () => Promise.all(queue.fill([item], () => {}));
  await fill();
  assert.deepEqual(reader.copyFor(item, queue.get(item)), ["The Arctic"]);
  now = 59999;
  assert.equal((await fill()).length, 0);
  now = 60000;
  await fill();
  assert.equal(queue.get(item).title, "Partial");
  assert.equal((await fill()).length, 0);
  now += 60000;
  const recheck = fill();
  assert.equal(queue.get(item).title, "Partial");
  await recheck;
  assert.equal(queue.get(item).title, "Partial");
  assert.equal(queue.get(item).thumbnail, thumbnail);
  now += 60000;
  assert.equal((await fill()).length, 0);
});

test("image recheck keeps text and stops after one retry, even on a bad gateway", async () => {
  const item = parseFeed(document)[2];
  for (const status of [200, 502]) {
    let now = 0;
    let calls = 0;
    const request = async () => ++calls === 1 || status === 200
      ? Response.json({ title: "Useful text" }) : new Response(null, { status });
    const queue = new reader.Cards(story => reader.loadCard(story, request), () => now);
    for (let i = 0; i < 6; i++) {
      await Promise.all(queue.fill([item], () => {}));
      assert.equal(queue.get(item).title, "Useful text");
      now += 60000;
    }
    assert.equal(calls, 2);
  }
});

test("card retries back off after a second failure, then recover in an open tab", async () => {
  const item = parseFeed(document)[2];
  let now = 0;
  let calls = 0;
  const request = async () => ++calls <= 2 ? new Response(null, { status: 502 }) : Response.json({ title: "Back" });
  const queue = new reader.Cards(story => reader.loadCard(story, request), () => now);
  for (let i = 0; i < 10; i++) {
    await Promise.all(queue.fill([item], () => {}));
    now += 60000;
  }
  assert.equal(calls, 2);
  assert.equal(queue.fill([item], () => {}).length, 0);
  now += 60000;
  await Promise.all(queue.fill([item], () => {}));
  assert.equal(queue.get(item)?.title, "Back");
});

test("cards coalesce, respect two slots and a rolling budget, without queueing offscreen work", async () => {
  const pending = [];
  let now = 0;
  const queue = new reader.Cards(item => new Promise(resolve => pending.push({ item, resolve })), () => now);
  const candidates = Array.from({ length: 40 }, (_, n) =>
    ({ ...parseFeed(document)[2], id: n.toString(16).padStart(32, "0") }));
  const applied = [];
  const apply = item => applied.push(item);
  const firstBatch = queue.fill(candidates, apply);
  assert.equal(pending.length, 2);
  assert.equal(queue.fill(candidates, apply).length, 0);
  for (const { resolve } of pending) resolve({});
  await Promise.all(firstBatch);
  assert.equal(pending.length, 2);
  assert.equal(queue.fill([candidates[1]], apply).length, 0);
  for (let i = 1; i < 15; i++) {
    const batch = queue.fill(candidates, apply);
    for (const { resolve } of pending.slice(-2)) resolve({});
    await Promise.all(batch);
  }
  assert.equal(applied.length, 30);
  assert.equal(queue.fill(candidates, apply).length, 0);
  now += 60001;
  const [last] = queue.fill([candidates.at(-1)], apply);
  pending.at(-1).resolve({});
  await last;
  assert.equal(applied.at(-1), candidates.at(-1));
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
