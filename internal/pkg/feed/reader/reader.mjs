import { Library, loadFeed, loadPreview, selectStories } from "./model.mjs";

const $ = selector => document.querySelector(selector);
const library = new Library();
const stories = $("#stories");
const template = $("#story");
const search = $("#query");
const domain = $("#domain");
const views = document.querySelectorAll(".views button");
const refresh = $("#refresh");
const error = $("#error");
const empty = $("#empty");
const date = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
const monthDay = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric" });
const clock = new Intl.DateTimeFormat(undefined, { hour: "numeric", minute: "2-digit" });
const pastDate = new Intl.DateTimeFormat(undefined, { dateStyle: "medium" });
const rows = new WeakMap();
const preview = $("#preview");
const bookmark = $("#bookmark");
const retry = $("#retry");
const progress = $("#progress");
const original = $("#original");
let live = null;
let view = "all";
let reading = null;

function metadata(container, item, compact = false) {
  const source = container.querySelector("bdi");
  source.textContent = item.domain.replace(/^www\.(?=[^.]+\.)/, "");
  source.title = item.domain;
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
  row.dataset.id = item.id;
  const headline = row.querySelector(".headline");
  headline.textContent = item.title;
  headline.addEventListener("click", () => openPreview(item));
  if (item.summary) row.querySelector("p").textContent = item.summary;
  else row.querySelector("p").remove();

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

function render() {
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
  stories.replaceChildren(...next);
  if (!row) return;
  const selector = focused.matches(".headline") ? ".headline" : focused.matches(".read") ? ".read" : ".saved";
  rowTarget(row.dataset.id, index, selector).focus();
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

async function reload() {
  const restoreFocus = document.activeElement === refresh;
  refresh.disabled = true;
  refresh.title = refresh.querySelector("span").textContent = "Loading…";
  error.hidden = true;
  if (!live) render();
  try {
    live = await loadFeed();
    updateDomains();
  } catch {
    error.textContent = live ? "Refresh failed. Showing the previous feed."
      : "Could not load the feed. Retry or open Saved for local bookmarks.";
    error.hidden = false;
  } finally {
    refresh.disabled = false;
    refresh.title = refresh.querySelector("span").textContent = error.hidden ? "Refresh" : "Retry";
    render();
    if (restoreFocus && document.activeElement === document.body) refresh.focus({ preventScroll: true });
  }
}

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
    502: "Couldn’t load the article. Try again in 30 seconds.",
    503: "Reader busy. Try again shortly.",
  };
  progress.textContent = errors[result.status] ?? "Couldn’t load the article.";
  if (!item.summary) progress.textContent += " No summary available.";
}

function openPreview(item, fromHistory = false) {
  if (reading) return;
  const index = [...stories.children].findIndex(row => row.dataset.id === item.id);
  reading = { item, index, top: window.scrollY, controller: new AbortController(), pushed: fromHistory };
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
  showText(item.summary ? [item.summary] : []);
  progress.textContent = "";
  retry.hidden = true;
  preview.showModal();
  preview.scrollTop = 0;
  library.set("read", item, true);
  fetchArticle(reading);
  render();
}

function dismiss() {
  const { item, index, top, controller } = reading;
  controller.abort();
  reading = null;
  preview.close();
  showText([]);
  window.scrollTo(0, top);
  const target = rowTarget(item.id, index, ".headline");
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
search.addEventListener("input", render);
domain.addEventListener("change", render);
$("#reset").addEventListener("click", () => {
  search.value = domain.value = "";
  switchView("all");
  search.focus();
});
refresh.addEventListener("click", reload);
window.addEventListener("storage", event => {
  if (event.storageArea !== library.storage) return;
  library.sync(event.key);
  updateDomains();
  render();
});
reload().then(restorePreview);
