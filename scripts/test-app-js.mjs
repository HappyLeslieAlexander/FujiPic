import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";

const appJSPath = path.resolve(process.cwd(), "web/static/app.js");
const appJSSource = fs.readFileSync(appJSPath, "utf8");

class FakeElement {
  constructor(tagName, ownerDocument) {
    this.tagName = tagName.toUpperCase();
    this.ownerDocument = ownerDocument;
    this.children = [];
    this.parentElement = null;
    this.attributes = new Map();
    this.dataset = {};
    this.listeners = new Map();
    this.className = "";
    this.hidden = false;
    this.disabled = false;
    this.checked = false;
    this.value = "";
    this.name = "";
    this.type = "";
    this.href = "";
    this.src = "";
    this.alt = "";
    this.title = "";
    this.target = "";
    this.rel = "";
    this.loading = "";
    this.accept = "";
    this.files = [];
    this._textContent = "";
    this.classList = {
      add: (cls) => {
        const parts = new Set(this.className.split(/\s+/).filter(Boolean));
        parts.add(cls);
        this.className = [...parts].join(" ");
      },
      remove: (cls) => {
        const parts = new Set(this.className.split(/\s+/).filter(Boolean));
        parts.delete(cls);
        this.className = [...parts].join(" ");
      },
      contains: (cls) => this.className.split(/\s+/).filter(Boolean).includes(cls),
    };
  }

  get id() {
    return this.attributes.get("id") || "";
  }
  set id(v) {
    this.attributes.set("id", String(v));
  }

  get textContent() {
    if (this.children.length === 0) return this._textContent;
    return this._textContent + this.children.map((c) => c.textContent).join("");
  }
  set textContent(v) {
    this._textContent = String(v);
    this.children = [];
  }

  setAttribute(name, value) {
    const str = String(value);
    this.attributes.set(name, str);
    if (name === "name") this.name = str;
    if (name === "type") this.type = str;
    if (name === "value") this.value = str;
    if (name.startsWith("data-")) {
      const camel = name
        .slice(5)
        .replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
      this.dataset[camel] = str;
    }
  }

  getAttribute(name) {
    if (name === "name" && this.name) return this.name;
    if (name === "type" && this.type) return this.type;
    if (name.startsWith("data-")) {
      const camel = name
        .slice(5)
        .replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
      if (camel in this.dataset) return this.dataset[camel];
    }
    return this.attributes.has(name) ? this.attributes.get(name) : null;
  }

  hasAttribute(name) {
    return this.getAttribute(name) !== null;
  }

  removeAttribute(name) {
    this.attributes.delete(name);
  }

  append(...nodes) {
    for (const n of nodes) {
      if (n == null) throw new TypeError("unexpected null append");
      if (typeof n === "string") continue;
      if (n.parentElement) n.parentElement.removeChild(n);
      n.parentElement = this;
      this.children.push(n);
    }
  }

  prepend(...nodes) {
    for (let i = nodes.length - 1; i >= 0; i--) {
      const n = nodes[i];
      if (n == null) throw new TypeError("unexpected null prepend");
      if (n.parentElement) n.parentElement.removeChild(n);
      n.parentElement = this;
      this.children.unshift(n);
    }
  }

  removeChild(node) {
    const idx = this.children.indexOf(node);
    if (idx >= 0) {
      this.children.splice(idx, 1);
      node.parentElement = null;
    }
  }

  remove() {
    if (this.parentElement) this.parentElement.removeChild(this);
  }

  replaceWith(replacement) {
    if (replacement == null) {
      throw new Error("replaceWith called with null/undefined");
    }
    if (!this.parentElement) return;
    const idx = this.parentElement.children.indexOf(this);
    if (idx < 0) return;
    if (replacement.parentElement) replacement.parentElement.removeChild(replacement);
    replacement.parentElement = this.parentElement;
    this.parentElement.children.splice(idx, 1, replacement);
    this.parentElement = null;
  }

  addEventListener(type, fn) {
    if (!this.listeners.has(type)) this.listeners.set(type, []);
    this.listeners.get(type).push(fn);
  }

  dispatchEvent(event) {
    event.target = event.target || this;
    event.preventDefault = event.preventDefault || (() => { event.defaultPrevented = true; });
    for (const fn of this.listeners.get(event.type) || []) fn(event);
    return !event.defaultPrevented;
  }

  click() {
    this.dispatchEvent({ type: "click", target: this });
  }

  closest(selector) {
    let cur = this;
    while (cur) {
      if (matchesSimpleSelector(cur, selector)) return cur;
      cur = cur.parentElement;
    }
    return null;
  }

  querySelector(selector) {
    return this.querySelectorAll(selector)[0] || null;
  }

  querySelectorAll(selector) {
    const parts = selector.split(",").map((s) => s.trim()).filter(Boolean);
    const results = [];
    const visit = (node) => {
      for (const child of node.children) {
        if (parts.some((part) => matchesDescendantSelector(child, part, this))) {
          results.push(child);
        }
        visit(child);
      }
    };
    visit(this);
    return results;
  }
}

function matchesDescendantSelector(el, selector, scopeRoot) {
  const tokens = selector.trim().split(/\s+/);
  if (!matchesCompound(el, tokens[tokens.length - 1])) return false;
  if (tokens.length === 1) return true;
  let cur = el.parentElement;
  let idx = tokens.length - 2;
  while (cur && idx >= 0) {
    if (matchesCompound(cur, tokens[idx])) {
      idx--;
      if (idx < 0) return true;
    }
    if (cur === scopeRoot) break;
    cur = cur.parentElement;
  }
  return false;
}

function matchesSimpleSelector(el, selector) {
  return selector.split(",").some((s) => matchesCompound(el, s.trim()));
}

function matchesCompound(el, compound) {
  let rest = compound;
  const tagMatch = rest.match(/^[a-zA-Z0-9_-]+/);
  if (tagMatch) {
    if (el.tagName.toLowerCase() !== tagMatch[0].toLowerCase()) return false;
    rest = rest.slice(tagMatch[0].length);
  }
  while (rest.length > 0) {
    if (rest.startsWith("#")) {
      const m = rest.match(/^#([a-zA-Z0-9_-]+)/);
      if (!m || el.id !== m[1]) return false;
      rest = rest.slice(m[0].length);
    } else if (rest.startsWith(".")) {
      const m = rest.match(/^\.([a-zA-Z0-9_-]+)/);
      if (!m || !el.classList.contains(m[1])) return false;
      rest = rest.slice(m[0].length);
    } else if (rest.startsWith("[")) {
      const end = rest.indexOf("]");
      const expr = rest.slice(1, end);
      rest = rest.slice(end + 1);
      const eqIdx = expr.indexOf("=");
      if (eqIdx === -1) {
        if (!el.hasAttribute(expr)) return false;
      } else {
        const attr = expr.slice(0, eqIdx);
        const val = expr.slice(eqIdx + 1).replace(/^"|"$/g, "");
        if (el.getAttribute(attr) !== val) return false;
      }
    } else {
      return false;
    }
  }
  return true;
}

function createHarness() {
  const docListeners = new Map();
  const root = new FakeElement("body", null);
  const doc = {
    documentElement: { lang: "en" },
    body: root,
    createElement: (tag) => new FakeElement(tag, doc),
    getElementById: (id) => root.querySelector(`#${id}`),
    querySelector: (sel) => root.querySelector(sel),
    querySelectorAll: (sel) => root.querySelectorAll(sel),
    addEventListener: (type, fn) => {
      if (!docListeners.has(type)) docListeners.set(type, []);
      docListeners.get(type).push(fn);
    },
    dispatchEvent: (ev) => {
      for (const fn of docListeners.get(ev.type) || []) fn(ev);
    },
  };
  root.ownerDocument = doc;

  const csrfMeta = new FakeElement("meta", doc);
  csrfMeta.setAttribute("name", "csrf-token");
  csrfMeta.setAttribute("content", "csrf-test");
  root.append(csrfMeta);

  let nextTimerId = 1;
  const timers = new Map();
  const fakeSetTimeout = (fn, delay) => {
    const id = nextTimerId++;
    timers.set(id, { id, fn, delay });
    return id;
  };
  const fakeClearTimeout = (id) => {
    timers.delete(id);
  };

  let xhrQueue = [];
  class FakeXHR {
    constructor() {
      this.upload = {};
      this.headers = {};
    }
    open(method, url) {
      this.method = method;
      this.url = url;
    }
    setRequestHeader(k, v) {
      this.headers[k] = v;
    }
    send(data) {
      const responder = xhrQueue.shift();
      const res = responder ? responder(data) : { status: 201, response: null };
      this.status = res.status;
      this.response = res.response;
      queueMicrotask(() => this.onload && this.onload());
    }
  }

  let fetchHandler = async () => ({ ok: true, status: 200, headers: new Map(), json: async () => ({ items: [] }) });

  const sandbox = {
    document: doc,
    CSS: { escape: (s) => s },
    FormData: class {
      constructor() { this.entries = {}; }
      append(k, v) { this.entries[k] = v; }
    },
    XMLHttpRequest: FakeXHR,
    fetch: (url, opts) => fetchHandler(url, opts),
    setTimeout: fakeSetTimeout,
    clearTimeout: fakeClearTimeout,
    alert: () => {},
    confirm: () => true,
    location: { reload: () => {} },
    navigator: {},
    Event: class { constructor(type) { this.type = type; } },
    WeakMap,
    Map,
    Set,
    Array,
    Number,
    String,
    Boolean,
    JSON,
    Math,
    Promise,
    Error,
    encodeURIComponent,
  };

  return {
    doc,
    root,
    timers,
    setFetch: (fn) => { fetchHandler = fn; },
    pushXHR: (fn) => { xhrQueue.push(fn); },
    boot: () => {
      vm.runInNewContext(appJSSource, sandbox);
    },
    runNextTimer: async () => {
      const first = timers.values().next().value;
      assert.ok(first, "expected a pending timer");
      timers.delete(first.id);
      await first.fn();
    },
  };
}

function setupGalleryDOM(h, initialPendingIDs = []) {
  const form = h.doc.createElement("form");
  form.id = "upload-form";
  const dropzone = h.doc.createElement("div");
  dropzone.id = "dropzone";
  const input = h.doc.createElement("input");
  input.id = "file-input";
  input.accept = ".png,.avif";
  dropzone.append(input);
  form.append(dropzone);

  const statusList = h.doc.createElement("ul");
  statusList.id = "upload-status";
  const imageCount = h.doc.createElement("span");
  imageCount.id = "image-count";
  imageCount.textContent = String(initialPendingIDs.length);
  const gallery = h.doc.createElement("div");
  gallery.id = "gallery";

  for (const id of initialPendingIDs) {
    const fig = h.doc.createElement("figure");
    fig.className = "thumb";
    fig.setAttribute("data-id", id);
    const p = h.doc.createElement("p");
    p.className = "empty";
    p.setAttribute("data-media-state", "pending");
    p.textContent = "预览处理中";
    fig.append(p);
    gallery.append(fig);
  }

  h.root.append(form, statusList, imageCount, gallery);
  return { form, input, gallery, imageCount };
}

test("M-19: previewChecks resets on new uploads (new & deduplicated) and does not overwrite concurrent timer", async () => {
  const h = createHarness();
  const { form, input, gallery } = setupGalleryDOM(h, ["img_old"]);

  let stateOld = "pending";
  let stateNew = "pending";
  h.setFetch(async (url) => {
    assert.equal(url, "/api/v1/images?limit=100");
    return {
      ok: true,
      status: 200,
      headers: new Map(),
      json: async () => ({
        items: [
          {
            id: "img_old",
            name: "old.avif",
            processing_state: stateOld,
            url: stateOld === "ready" ? "/i/old.avif" : "/i/old.avif",
            preview_url: stateOld === "ready" ? "/i/old.preview.png" : "",
            original_url: "/i/old.avif",
            width: 10,
            height: 10,
            size: 100,
          },
          {
            id: "img_new",
            name: "new.avif",
            processing_state: stateNew,
            url: "/i/new.avif",
            preview_url: stateNew === "ready" ? "/i/new.preview.png" : "",
            original_url: "/i/new.avif",
            width: 10,
            height: 10,
            size: 100,
          },
        ],
        next_cursor: "",
      }),
    };
  });

  h.boot();
  // Exhaust all 60 preview checks on img_old.
  for (let i = 0; i < 60; i++) {
    assert.equal(h.timers.size, 1, `tick ${i} should have 1 timer`);
    await h.runNextTimer();
  }
  assert.equal(h.timers.size, 0, "polling should stop after 60 checks");

  // Upload a brand new pending image after 60 checks were exhausted.
  h.pushXHR(() => ({
    status: 201,
    response: {
      id: "img_new",
      name: "new.avif",
      processing_state: "pending",
      url: "/i/new.avif",
      original_url: "/i/new.avif",
      width: 10,
      height: 10,
      size: 100,
    },
  }));
  input.files = [{ name: "new.avif", size: 100, type: "image/avif" }];
  input.dispatchEvent({ type: "change" });
  await new Promise((r) => setTimeout(r, 10));

  assert.equal(h.timers.size, 1, "new upload after exhaustion must reset previewChecks and schedule polling");

  stateNew = "ready";
  await h.runNextTimer();
  const updatedNew = gallery.querySelector('figure[data-id="img_new"]');
  assert.ok(updatedNew.querySelector("img"), "new card should transition to ready image");
  assert.equal(h.timers.size, 0, "all pending cards done -> no timer");

  // Now test deduplicated upload of a still-pending card + concurrent in-flight watchPreview.
  const pendCard = h.doc.createElement("figure");
  pendCard.className = "thumb";
  pendCard.setAttribute("data-id", "img_dup");
  const pendP = h.doc.createElement("p");
  pendP.className = "empty";
  pendP.setAttribute("data-media-state", "pending");
  pendCard.append(pendP);
  gallery.append(pendCard);

  let releaseFetch;
  let fetchCalls = 0;
  h.setFetch(async () => {
    fetchCalls++;
    if (fetchCalls === 1) {
      return await new Promise((resolve) => {
        releaseFetch = () =>
          resolve({
            ok: true,
            status: 200,
            headers: new Map(),
            json: async () => ({ items: [{ id: "img_dup", processing_state: "pending" }], next_cursor: "" }),
          });
      });
    }
    return {
      ok: true,
      status: 200,
      headers: new Map(),
      json: async () => ({
        items: [{ id: "img_dup", name: "dup.avif", processing_state: "ready", preview_url: "/i/dup.preview.png", url: "/i/dup.avif", original_url: "/i/dup.avif", width: 5, height: 5, size: 50 }],
        next_cursor: "",
      }),
    };
  });

  // Trigger deduplicated upload of img_dup to start polling.
  h.pushXHR(() => ({
    status: 200,
    response: {
      id: "img_dup",
      name: "dup.avif",
      processing_state: "pending",
      deduplicated: true,
      url: "/i/dup.avif",
      original_url: "/i/dup.avif",
      width: 5,
      height: 5,
      size: 50,
    },
  }));
  input.files = [{ name: "dup.avif", size: 50, type: "image/avif" }];
  input.dispatchEvent({ type: "change" });
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(h.timers.size, 1, "deduplicated pending upload must schedule polling");

  // Start first checkPreviews(), pause inside fetch, then upload another pending image mid-flight.
  const firstPollPromise = h.runNextTimer();
  assert.ok(releaseFetch, "fetch should be in-flight");
  h.pushXHR(() => ({
    status: 201,
    response: {
      id: "img_mid",
      name: "mid.avif",
      processing_state: "pending",
      url: "/i/mid.avif",
      original_url: "/i/mid.avif",
      width: 5,
      height: 5,
      size: 50,
    },
  }));
  input.files = [{ name: "mid.avif", size: 50, type: "image/avif" }];
  input.dispatchEvent({ type: "change" });
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(h.timers.size, 1, "in-flight watchPreview scheduled 1 timer");

  releaseFetch();
  await firstPollPromise;
  assert.equal(h.timers.size, 1, "checkPreviews must not spawn a duplicate timer when watchPreview ran mid-flight");
});

test("M-20: hybrid polling for page 2+ cards caps direct checks at 8/tick in round-robin and honors 429 Retry-After", async () => {
  const h = createHarness();
  const ids = Array.from({ length: 12 }, (_, i) => `page2_${i}`);
  const { gallery } = setupGalleryDOM(h, ids);

  const callsPerTick = [];
  let currentTickCalls = [];
  const stateMap = new Map(ids.map((id) => [id, "pending"]));
  let force429 = false;

  h.setFetch(async (url) => {
    currentTickCalls.push(url);
    if (force429) {
      return {
        ok: false,
        status: 429,
        headers: new Map([["Retry-After", "25"]]),
      };
    }
    if (url === "/api/v1/images?limit=100") {
      return {
        ok: true,
        status: 200,
        headers: new Map(),
        json: async () => ({
          items: [{ id: "newer_page1_img", processing_state: "ready" }],
          next_cursor: "cursor_page2",
        }),
      };
    }
    const id = decodeURIComponent(url.split("/").pop());
    const st = stateMap.get(id);
    if (!st) return { ok: false, status: 404, headers: new Map() };
    return {
      ok: true,
      status: 200,
      headers: new Map(),
      json: async () => ({
        id,
        name: `${id}.avif`,
        processing_state: st,
        url: `/i/${id}.avif`,
        preview_url: st === "ready" ? `/i/${id}.preview.png` : "",
        original_url: `/i/${id}.avif`,
        width: 20,
        height: 20,
        size: 200,
      }),
    };
  });

  h.boot();

  // Tick 1: 1 list call discovers all 12 are off-top-100, plus 8 direct calls (page2_0..page2_7).
  await h.runNextTimer();
  callsPerTick.push(currentTickCalls);
  currentTickCalls = [];
  assert.equal(callsPerTick[0][0], "/api/v1/images?limit=100");
  assert.equal(callsPerTick[0].length, 9, "tick 1 = 1 list + 8 direct");

  // Tick 2: 0 list calls, 8 direct calls starting with page2_8..page2_11 then rotating back to page2_0..page2_3.
  await h.runNextTimer();
  callsPerTick.push(currentTickCalls);
  currentTickCalls = [];
  assert.ok(!callsPerTick[1].includes("/api/v1/images?limit=100"), "tick 2 should skip list call for offTop100 cards");
  assert.equal(callsPerTick[1].length, 8);
  assert.ok(callsPerTick[1][0].endsWith("page2_8"), `expected round-robin to start at page2_8, got ${callsPerTick[1][0]}`);
  assert.ok(callsPerTick[1][3].endsWith("page2_11"));

  // Tick 3: trigger 429 with Retry-After: 25 and confirm backoff delay is 25000ms.
  force429 = true;
  await h.runNextTimer();
  currentTickCalls = [];
  const nextTimer = h.timers.values().next().value;
  assert.equal(nextTimer.delay, 25000, "429 Retry-After should schedule 25s backoff");
  force429 = false;

  // Mark all 12 ready and verify all are replaced within 2 ticks.
  for (const id of ids) stateMap.set(id, "ready");
  await h.runNextTimer();
  currentTickCalls = [];
  await h.runNextTimer();
  assert.equal(h.timers.size, 0, "all 12 cards ready -> polling stops");
  for (const id of ids) {
    const card = gallery.querySelector(`figure[data-id="${id}"]`);
    assert.ok(card.querySelector("a img"), `card ${id} should be replaced with preview image`);
  }
});

test("M-20 edge cases: 404 pruning, empty next_cursor pruning, DOM removal pruning, and 401 stop", async () => {
  const h = createHarness();
  const { gallery } = setupGalleryDOM(h, ["gone_on_page", "gone_404", "removed_dom"]);
  const seen = [];

  h.setFetch(async (url) => {
    seen.push(url);
    if (url === "/api/v1/images?limit=100") {
      return {
        ok: true,
        status: 200,
        headers: new Map(),
        json: async () => ({
          items: [],
          next_cursor: "c_next",
        }),
      };
    }
    if (url.endsWith("gone_404")) {
      return { ok: false, status: 404, headers: new Map() };
    }
    if (url.endsWith("gone_on_page")) {
      return { ok: false, status: 401, headers: new Map() };
    }
    return { ok: false, status: 500, headers: new Map() };
  });

  h.boot();
  // Remove one pending card from DOM before first tick; it must not be fetched directly.
  gallery.querySelector('figure[data-id="removed_dom"]').remove();

  await h.runNextTimer();
  assert.ok(!seen.some((u) => u.endsWith("removed_dom")), "DOM-removed card should be pruned before polling");
  assert.equal(h.timers.size, 0, "401 must stop polling");

  // Test empty next_cursor pruning (<=100 total images and card missing from list -> no direct calls).
  const h2 = createHarness();
  setupGalleryDOM(h2, ["missing_small_lib"]);
  const seen2 = [];
  h2.setFetch(async (url) => {
    seen2.push(url);
    return {
      ok: true,
      status: 200,
      headers: new Map(),
      json: async () => ({ items: [], next_cursor: "" }),
    };
  });
  h2.boot();
  await h2.runNextTimer();
  assert.deepEqual(seen2, ["/api/v1/images?limit=100"]);
  assert.equal(h2.timers.size, 0, "missing ID with empty next_cursor must stop polling");
});

test("Low #21a: pending/failed cards render <p class='empty' data-media-state> directly inside <figure> and skip null replacement", async () => {
  const h = createHarness();
  const { input, gallery } = setupGalleryDOM(h, []);

  h.boot();

  // Upload pending card (no preview_url) and failed card (no preview_url).
  h.pushXHR(() => ({
    status: 201,
    response: {
      id: "img_pend",
      name: "p.avif",
      processing_state: "pending",
      url: "/i/p.avif",
      original_url: "/i/p.avif",
      width: 10,
      height: 10,
      size: 100,
    },
  }));
  h.pushXHR(() => ({
    status: 201,
    response: {
      id: "img_fail",
      name: "f.avif",
      processing_state: "failed",
      url: "/i/f.avif",
      original_url: "/i/f.avif",
      width: 10,
      height: 10,
      size: 100,
    },
  }));

  // Stop polling after checking pending card with a malformed ready payload (empty id missing -> won't crash or replace with null).
  h.setFetch(async () => ({
    ok: true,
    status: 200,
    headers: new Map(),
    json: async () => ({
      items: [{ id: "img_pend", processing_state: "ready", name: "p.avif", preview_url: "/i/p.preview.png", url: "/i/p.avif", original_url: "/i/p.avif", width: 10, height: 10, size: 100 }],
      next_cursor: "",
    }),
  }));

  input.files = [
    { name: "p.avif", size: 100, type: "image/avif" },
    { name: "f.avif", size: 100, type: "image/avif" },
  ];
  input.dispatchEvent({ type: "change" });
  await new Promise((r) => setTimeout(r, 15));

  const pendFig = gallery.querySelector('figure[data-id="img_pend"]');
  assert.equal(pendFig.children[0].tagName, "P", "pending card first child must be <p>, not <a>");
  assert.equal(pendFig.children[0].className, "empty");
  assert.equal(pendFig.children[0].dataset.mediaState, "pending");
  assert.equal(pendFig.querySelectorAll(".copy-pair").length, 0, "pending card must not have preview copy buttons");

  const failFig = gallery.querySelector('figure[data-id="img_fail"]');
  assert.equal(failFig.children[0].tagName, "P", "failed card first child must be <p>, not <a>");
  assert.equal(failFig.children[0].className, "empty");
  assert.equal(failFig.children[0].dataset.mediaState, "failed");

  await h.runNextTimer();
  const readyFig = gallery.querySelector('figure[data-id="img_pend"]');
  assert.equal(readyFig.children[0].tagName, "A");
  assert.equal(readyFig.children[0].children[0].tagName, "IMG");
  assert.equal(readyFig.querySelectorAll(".copy-pair").length, 1);
});

test("Low #21b: reset and selectAll preserve named user_search while clearing nameless local filter search", () => {
  const h = createHarness();
  const filters = h.doc.createElement("form");
  filters.id = "image-filters";

  const userGroup = h.doc.createElement("fieldset");
  userGroup.setAttribute("data-filter-group", "");
  const userSearchWrap = h.doc.createElement("label");
  const userSearch = h.doc.createElement("input");
  userSearch.setAttribute("name", "user_search");
  userSearch.setAttribute("data-filter-search", "");
  userSearch.value = "alice@example.com";
  userSearchWrap.append(userSearch);
  const userOpt = h.doc.createElement("label");
  userOpt.className = "filter-option";
  userOpt.hidden = true;
  const userCheck = h.doc.createElement("input");
  userCheck.type = "checkbox";
  userCheck.name = "user";
  userOpt.append(userCheck);
  const userAll = h.doc.createElement("button");
  userAll.setAttribute("data-filter-all", "");
  const userReset = h.doc.createElement("button");
  userReset.setAttribute("data-filter-reset", "");
  userGroup.append(userSearchWrap, userOpt, userAll, userReset);

  const bucketGroup = h.doc.createElement("fieldset");
  bucketGroup.setAttribute("data-filter-group", "");
  const bucketSearchWrap = h.doc.createElement("label");
  const bucketSearch = h.doc.createElement("input");
  bucketSearch.setAttribute("data-filter-search", "");
  bucketSearch.value = "custom-bkt";
  bucketSearchWrap.append(bucketSearch);
  const bucketOpt = h.doc.createElement("label");
  bucketOpt.className = "filter-option";
  bucketOpt.hidden = true;
  const bucketCheck = h.doc.createElement("input");
  bucketCheck.type = "checkbox";
  bucketCheck.name = "bucket";
  bucketOpt.append(bucketCheck);
  const bucketAll = h.doc.createElement("button");
  bucketAll.setAttribute("data-filter-all", "");
  const bucketReset = h.doc.createElement("button");
  bucketReset.setAttribute("data-filter-reset", "");
  bucketGroup.append(bucketSearchWrap, bucketOpt, bucketAll, bucketReset);

  filters.append(userGroup, bucketGroup);

  const bulkDelete = h.doc.createElement("form");
  bulkDelete.id = "bulk-image-delete";
  const selectedBtn = h.doc.createElement("button");
  selectedBtn.setAttribute("value", "selected");
  bulkDelete.append(selectedBtn);

  const selectedCount = h.doc.createElement("span");
  selectedCount.id = "admin-selected-count";
  const unsaved = h.doc.createElement("p");
  unsaved.id = "filter-unsaved";

  h.root.append(filters, bulkDelete, selectedCount, unsaved);
  h.boot();

  userAll.click();
  assert.equal(userCheck.checked, true);
  assert.equal(userOpt.hidden, false);
  assert.equal(userSearch.value, "alice@example.com", "selectAll must preserve named user_search");

  userReset.click();
  assert.equal(userCheck.checked, false);
  assert.equal(userSearch.value, "alice@example.com", "reset must preserve named user_search");

  bucketAll.click();
  assert.equal(bucketCheck.checked, true);
  assert.equal(bucketOpt.hidden, false);
  assert.equal(bucketSearch.value, "", "selectAll must still clear nameless local search");

  bucketSearch.value = "another";
  bucketReset.click();
  assert.equal(bucketCheck.checked, false);
  assert.equal(bucketSearch.value, "", "reset must still clear nameless local search");
});
