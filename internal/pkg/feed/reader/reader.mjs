import { Alerts, Cards, FeedUpdates, Library, copyFor, loadPreview, selectStories } from "./model.mjs";

const $ = selector => document.querySelector(selector);
const library = new Library();
const stories = $("#stories");
const template = $("#story");
const search = $("#query");
const domain = $("#domain");
const views = document.querySelectorAll(".views button");
const refresh = $("#refresh");
const alerts = new Alerts(window.Notification, library.storage);
const bell = $("#alerts");
const updates = new FeedUpdates(library.read);
const cards = new Cards();
const error = $("#error");
const empty = $("#empty");
const date = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
const monthDay = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric" });
const clock = new Intl.DateTimeFormat(undefined, { hour: "numeric", minute: "2-digit" });
const pastDate = new Intl.DateTimeFormat(undefined, { dateStyle: "medium" });
const rows = new WeakMap();
const items = new WeakMap();
const near = new Set();
const observer = window.IntersectionObserver && new IntersectionObserver(entries => {
  for (const { target, isIntersecting } of entries) {
    if (isIntersecting && target.isConnected) {
      near.add(target);
      const item = items.get(target);
      if (cards.get(item)) enrich(target, item);
    } else near.delete(target);
  }
  fillCards();
}, { rootMargin: "160px 0px" });
const preview = $("#preview");
const bookmark = $("#bookmark");
const retry = $("#retry");
const progress = $("#progress");
const original = $("#original");
let live = null;
let view = "unread";
let reading = null;
let nextRefresh;
let dueAt = 0;
let permissionPending = false;

function fillCards() {
  if (document.hidden || !live?.length) return;
  const targets = reading ? [reading.item] : [...near].map(row => items.get(row));
  const jobs = cards.fill(targets.filter(item => current(item)), item => {
    if (!current(item)) return;
    for (const row of near) {
      const story = items.get(row);
      if (story.id === item.id && story.url === item.url) enrich(row, story);
    }
    if (reading?.item.id === item.id && reading.item.url === item.url) enrich(preview, reading.item);
  });
  for (const job of jobs) job.then(fillCards);
}

function current(item) {
  return live?.some(story => story.id === item.id && story.url === item.url);
}

function enrich(container, item) {
  const card = cards.get(item);
  const domainName = item.domain.replace(/^www\.(?=[^.]+\.)/, "");
  const site = card?.site;
  container.querySelector("bdi").textContent = site && site.toLowerCase() !== domainName.toLowerCase()
    ? `${site} · ${domainName}` : domainName;
  const image = container.querySelector(".thumb");
  image.hidden = !card?.thumbnail;
  if (card?.thumbnail) image.src = card.thumbnail;
  else image.removeAttribute("src");
  const copy = copyFor(item, card);
  container.querySelector(".copy").replaceChildren(...copy.filter(text =>
    container !== preview || !reading?.prose?.some(line => line.startsWith(text.replace(/…$/, "")))
  ).map(text => {
    const p = document.createElement("p");
    if (text === card?.title) p.className = "alternate";
    p.dir = "auto";
    p.textContent = text;
    return p;
  }));
}

function metadata(container, item, compact = false) {
  const source = container.querySelector("bdi");
  source.title = item.domain;
  const score = container.querySelector(".score");
  score.hidden = item.score === undefined;
  score.textContent = score.hidden ? "" : `Score: ${item.score}%`;
  const time = container.querySelector("time");
  const published = new Date(item.publishedAt);
  const now = new Date();
  let format = date;
  if (published.getFullYear() !== now.getFullYear()) format = pastDate;
  else if (compact) format = published.toDateString() === now.toDateString() ? clock : monthDay;
  time.dateTime = item.publishedAt;
  time.textContent = format.format(published);
  time.title = published.toLocaleString();
}

function createRow(item) {
  const row = template.content.firstElementChild.cloneNode(true);
  items.set(row, item);
  row.dataset.id = item.id;
  const headline = row.querySelector(".headline");
  headline.textContent = item.title;
  headline.addEventListener("click", () => openPreview(item));

  for (const flag of ["read", "saved"]) {
    row.querySelector(`.${flag}`).addEventListener("click", () => {
      library.set(flag, item, !library[flag].has(item.id));
      if (flag === "saved") updateDomains();
      render();
    });
  }
  return row;
}

function storyRow(item) {
  if (!rows.has(item)) rows.set(item, createRow(item));
  const row = rows.get(item);
  metadata(row, item, true);
  const read = library.read.has(item.id);
  const saved = library.saved.has(item.id);
  row.classList.toggle("seen", read);
  action(".read", read, read ? "Mark unread" : "Mark read");
  action(".saved", saved, saved ? "Remove bookmark" : "Save story");
  return row;

  function action(selector, active, label) {
    const button = row.querySelector(selector);
    button.classList.toggle("active", active);
    button.title = label;
    button.setAttribute("aria-label", `${label}: ${item.title}`);
  }
}

function updateDomains() {
  const selected = domain.value;
  const names = new Set([...(live ?? []), ...library.saved.values()].map(item => item.domain));
  if (selected) names.add(selected);
  domain.replaceChildren(new Option("All domains", ""), ...[...names].sort().map(name => new Option(name, name)));
  domain.value = selected;
}

function render(preserve = false) {
  const unread = live?.filter(item => !library.read.has(item.id)).length;
  document.title = unread ? `(${unread}) MyNews` : "MyNews";
  if (reading) {
    const saved = library.saved.has(reading.item.id);
    bookmark.classList.toggle("active", saved);
    bookmark.title = saved ? "Remove bookmark" : "Save story";
    bookmark.setAttribute("aria-label", saved ? "Saved. Remove bookmark" : "Save story");
    bookmark.querySelector("span").textContent = saved ? "Saved" : "Save";
  }
  const visible = selectStories(live ?? [], library, view, search.value, domain.value);
  const unavailable = live === null && view !== "saved";
  $("#count").textContent = unavailable ? (error.hidden ? "Loading…" : "Unavailable")
    : `${visible.length} ${visible.length === 1 ? "story" : "stories"}`;
  if ($("#warning").textContent !== library.warning) {
    $("#warning").hidden = !library.warning;
    $("#warning").textContent = library.warning;
  }
  empty.hidden = unavailable || visible.length > 0;
  if (!empty.hidden) showEmpty();

  // Keep the same action focused, or move to the next row if this one left the view.
  const focused = document.activeElement;
  const row = focused.closest("#stories li");
  const index = row && [...stories.children].indexOf(row);
  const next = visible.map(storyRow);
  // Keep unchanged nodes mounted, including focus and intersection state.
  const wanted = new Set(next);
  const previous = [...stories.children];
  const anchor = preserve && window.scrollY > 0 &&
    previous.find(node => wanted.has(node) && node.getBoundingClientRect().bottom > 0);
  const before = anchor && anchor.getBoundingClientRect().top;
  for (const node of previous) {
    if (wanted.has(node)) continue;
    observer?.unobserve(node);
    near.delete(node);
    node.remove();
  }
  next.forEach((node, at) => {
    if (stories.children[at] === node) return;
    enrich(node, items.get(node));
    stories.insertBefore(node, stories.children[at] ?? null);
    observer?.observe(node);
  });
  if (anchor) {
    const delta = anchor.getBoundingClientRect().top - before;
    window.scrollBy(0, delta);
    if (reading) reading.top = window.scrollY;
  }
  if (!row) return;
  const selector = focused.matches(".headline") ? ".headline" : focused.matches(".read") ? ".read" : ".saved";
  rowTarget(row.dataset.id, index, selector).focus({ preventScroll: preserve });
}

function rowTarget(id, index, selector) {
  const row = stories.querySelector(`[data-id="${id}"]`) ?? stories.children[Math.min(index, stories.children.length - 1)];
  return row?.querySelector(selector) ?? (!empty.hidden && !$("#reset").hidden ? $("#reset") : search);
}

function showEmpty() {
  const filtered = search.value.trim() || domain.value;
  const states = {
    all: ["No stories yet", "Refresh later to check for new stories."],
    unread: ["All caught up", "No unread stories in this feed."],
    read: ["No read stories", "Open a headline or mark a story as read."],
    saved: ["No saved stories", "Use the bookmark button to keep a story in this browser."],
  };
  const [title, detail] = filtered
    ? ["No matching stories", "Try a different search or domain."]
    : states[view];
  empty.querySelector("h2").textContent = title;
  empty.querySelector("p").textContent = detail;
  $("#reset").hidden = !filtered && view === "all";
}

function switchView(name) {
  view = name;
  for (const button of views) button.setAttribute("aria-pressed", String(button.value === view));
  render();
}

async function reload(automatic = false) {
  if (updates.busy) return;
  clearTimeout(nextRefresh);
  dueAt = Date.now() + 60000;
  const restoreFocus = document.activeElement === refresh;
  if (!automatic) {
    refresh.disabled = true;
    refresh.title = refresh.querySelector("span").textContent = "Loading…";
  }
  if (!live) render();
  try {
    const { items: incoming, arrivals } = await updates.refresh();
    const old = new Map(live?.map(item => [item.id, item]));
    live = incoming.map(item => {
      const prev = old.get(item.id);
      return prev && Object.keys(item).every(key => item[key] === prev[key]) &&
        prev.score === item.score ? prev : item;
    });
    error.hidden = true;
    if (live.some(item => old.get(item.id) !== item) || live.length !== old.size) updateDomains();
    alerts.send(arrivals, showArrivals);
    updateBell();
  } catch {
    error.textContent = live ? "Refresh failed. Showing the previous feed."
      : "Could not load the feed. Retry or open Saved for local bookmarks.";
    error.hidden = false;
  } finally {
    nextRefresh = setTimeout(() => reload(true), Math.max(1000, dueAt - Date.now()));
    refresh.disabled = false;
    refresh.title = refresh.querySelector("span").textContent = error.hidden ? "Refresh" : "Retry";
    render(true);
    fillCards();
    if (restoreFocus && document.activeElement === document.body) refresh.focus({ preventScroll: true });
  }
}

function showArrivals() {
  window.focus();
  if (reading) {
    preview.addEventListener("close", showArrivals, { once: true });
    requestClose();
    return;
  }
  search.value = domain.value = "";
  switchView("unread");
  window.scrollTo(0, 0);
  (stories.querySelector(".headline") ?? search).focus({ preventScroll: true });
}

function updateBell() {
  const denied = alerts.api?.permission === "denied";
  const disabled = !alerts.api || denied || alerts.unavailable;
  const label = denied ? "Notifications blocked. Allow them in browser settings."
    : disabled ? "Notifications unavailable in this browser."
    : alerts.enabled ? "Turn off notifications" : "Turn on notifications for new unread stories";
  bell.disabled = disabled || permissionPending;
  bell.setAttribute("aria-label", label);
  bell.title = label;
  bell.setAttribute("aria-pressed", String(alerts.enabled));
  bell.querySelector("span").textContent = alerts.enabled ? "Alerts on" : "Alerts";
  const notice = $("#notice");
  if (alerts.unavailable) notice.hidden = false;
  if (!notice.hidden) notice.textContent = disabled ? label : alerts.enabled
    ? "Alerts on for new unread stories while the reader is open." : "Alerts off.";
}

bell.addEventListener("click", async () => {
  permissionPending = true;
  bell.disabled = true;
  await alerts.toggle();
  permissionPending = false;
  $("#notice").hidden = false;
  updateBell();
  if (document.activeElement === document.body && !bell.disabled) bell.focus({ preventScroll: true });
});

function showText(paragraphs) {
  $("#text").replaceChildren(...paragraphs.map(text => {
    const paragraph = document.createElement("p");
    paragraph.dir = "auto";
    paragraph.textContent = text;
    return paragraph;
  }));
}

async function fetchArticle(session) {
  if (document.activeElement === retry) $("#preview-title").focus({ preventScroll: true });
  retry.hidden = true;
  progress.textContent = "Loading article…";
  const { item, controller } = session;
  let result;
  try {
    result = await loadPreview(item, controller.signal);
  } catch {
    result = { status: 0 };
  }
  if (session !== reading || controller.signal.aborted) return;
  if (result.paragraphs) {
    session.prose = result.paragraphs;
    enrich(preview, item);
    showText(result.paragraphs);
    const words = result.paragraphs.join(" ").split(/\s+/).length;
    progress.textContent = `${Math.ceil(words / 220)} min read`;
    $("#truncated").hidden = !result.truncated;
    return;
  }
  retry.hidden = result.status === 404;
  const errors = {
    404: item.href ? "Preview unavailable or expired." : "No public link for this story.",
    429: "Too many requests. Try again in a minute.",
    502: "Couldn’t load the article. Try again later.",
    503: "Reader busy. Try again shortly.",
  };
  progress.textContent = errors[result.status] ?? "Couldn’t load the article.";
}

function openPreview(item, fromHistory = false) {
  if (reading) return;
  const index = [...stories.children].findIndex(row => row.dataset.id === item.id);
  const successor = stories.children[index + 1]?.dataset.id ?? stories.children[index - 1]?.dataset.id;
  reading = { item, index, successor, top: window.scrollY, controller: new AbortController(), pushed: fromHistory };
  if (!fromHistory) {
    try {
      history.pushState({ myNewsPreview: item.id }, "");
      reading.pushed = true;
    } catch {
      // Sandboxed browsers may disallow history entries. Close locally instead.
    }
  }
  metadata(preview, item);
  $("#preview-title").textContent = item.title;
  original.hidden = !item.href;
  if (item.href) original.href = item.href;
  else original.removeAttribute("href");
  $("#truncated").hidden = true;
  showText([]);
  enrich(preview, item);
  fillCards();
  progress.textContent = "";
  retry.hidden = true;
  preview.showModal();
  preview.scrollTop = 0;
  library.set("read", item, true);
  fetchArticle(reading);
  render();
}

function dismiss() {
  const { item, index, successor, top, controller } = reading;
  controller.abort();
  reading = null;
  fillCards();
  preview.close();
  showText([]);
  window.scrollTo(0, top);
  const target = stories.querySelector(`[data-id="${item.id}"] .headline`) ?? rowTarget(successor, index, ".headline");
  target.focus({ preventScroll: true });
  const bounds = target.getBoundingClientRect();
  if (bounds.bottom <= 0 || bounds.top >= innerHeight) target.scrollIntoView({ block: "nearest" });
}

function requestClose() {
  if (!reading || reading.controller.signal.aborted) return;
  if (reading.pushed && history.state?.myNewsPreview === reading.item.id) {
    // Let popstate finish closing before another story can take this entry.
    reading.controller.abort();
    try {
      history.back();
      return;
    } catch {
      // Allow closing even if the browser blocks history traversal.
    }
  }
  dismiss();
}

function restorePreview() {
  const id = history.state?.myNewsPreview;
  if (!id || reading) return;
  const item = live?.find(story => story.id === id) ?? library.saved.get(id);
  if (item) openPreview(item, true);
  else if (live) history.replaceState(null, "");
}

window.addEventListener("popstate", () => {
  if (reading) dismiss();
  else restorePreview();
});
preview.addEventListener("cancel", event => {
  event.preventDefault();
  requestClose();
});
preview.addEventListener("close", () => {
  // Some platform close requests cannot be canceled. Ignore old close events after reopening.
  if (!preview.open) requestClose();
});
let backdrop = false;
preview.addEventListener("pointerdown", event => { backdrop = event.target === preview; });
preview.addEventListener("click", event => {
  if (backdrop && event.target === preview) requestClose();
});
$("#close").addEventListener("click", requestClose);
$("#size").addEventListener("click", event => {
  event.currentTarget.setAttribute("aria-pressed", String(preview.classList.toggle("large")));
});
bookmark.addEventListener("click", () => {
  const { item } = reading;
  library.set("saved", item, !library.saved.has(item.id));
  updateDomains();
  render();
});
retry.addEventListener("click", () => fetchArticle(reading));

for (const button of views) button.addEventListener("click", () => switchView(button.value));
search.addEventListener("input", () => render());
domain.addEventListener("change", () => render());
$("#reset").addEventListener("click", () => {
  search.value = domain.value = "";
  switchView("all");
  search.focus();
});
refresh.addEventListener("click", () => reload());
window.addEventListener("storage", event => {
  if (event.storageArea !== library.storage) return;
  library.sync(event.key);
  alerts.sync(event.key);
  updateBell();
  updateDomains();
  render();
});
document.addEventListener("visibilitychange", () => {
  if (document.hidden) return;
  updateBell();
  fillCards();
  if (Date.now() >= dueAt) reload(true);
});
updateBell();
reload().then(restorePreview);
