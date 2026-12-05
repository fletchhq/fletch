"use strict";
// Fletch dev dashboard. Dependency-free; every value that comes from the app
// is set with textContent or an attribute, never parsed as HTML. Mail HTML is
// shown only in a sandboxed frame served by /api/mail/{id}/html.

const K = {
  theme: "fletch.devdash.theme",
  rail: "fletch.devdash.rail",
  sql: "fletch.devdash.sql",
  seen: "fletch.devdash.mail.seen",
  level: "fletch.devdash.logs.level",
};
const ls = {
  get(k, d) { try { const v = localStorage.getItem(k); return v === null ? d : v; } catch { return d; } },
  set(k, v) { try { localStorage.setItem(k, v); } catch { /* storage may be blocked */ } },
};
const $ = (sel, root = document) => root.querySelector(sel);

// The DOM turns a null child into the text "null"; skip empty children here, as el() does.
for (const m of ["replaceChildren", "append", "prepend"]) {
  const native = Element.prototype[m];
  Element.prototype[m] = function (...kids) { return native.apply(this, kids.flat(Infinity).filter((c) => c != null && c !== false)); };
}

// ---------------------------------------------------------------- dom helpers

function add(node, kids) {
  for (const c of kids.flat(Infinity)) {
    if (c == null || c === false) continue;
    node.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
}
function el(tag, attrs, ...kids) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === "class") n.className = v;
    else if (k === "dataset") Object.assign(n.dataset, v);
    else if (k.startsWith("on")) n.addEventListener(k.slice(2), v);
    else if (v === true) n.setAttribute(k, "");
    else n.setAttribute(k, v);
  }
  add(n, kids);
  return n;
}
const SVGNS = "http://www.w3.org/2000/svg";
function icon(name, size) {
  const s = document.createElementNS(SVGNS, "svg");
  s.setAttribute("class", "ic" + (size ? " ic--" + size : ""));
  s.setAttribute("aria-hidden", "true");
  const u = document.createElementNS(SVGNS, "use");
  u.setAttribute("href", "#i-" + name);
  s.append(u);
  return s;
}
function btn(label, o = {}) {
  const b = el("button", {
    type: "button", class: "btn" + (o.cls ? " " + o.cls : ""), title: o.title, disabled: o.disabled,
    "aria-label": o.label, onclick: o.onclick,
  }, o.icon ? icon(o.icon) : null, label);
  return b;
}
const iconBtn = (name, label, onclick, cls = "btn--ghost") =>
  btn(null, { icon: name, label, title: label, onclick, cls: "btn--icon " + cls });
function pill(text, tone, cls) {
  return el("span", { class: "pill" + (tone ? " pill--" + tone : "") + (cls ? " " + cls : "") }, text);
}
// activate makes a keydown handler that runs fn on Enter or Space, for
// clickable rows; keys pressed on a control inside the row are left alone.
function activate(fn) {
  return (e) => {
    if (e.target !== e.currentTarget) return;
    if (e.key === "Enter" || e.key === " ") { e.preventDefault(); fn(); }
  };
}

// wireTabs ties a tablist to the panel it controls. syncTabs, run on every
// change below #view, keeps ids, aria-controls, and the roving tabindex
// right after a strip is redrawn.
let tabSeq = 0;
function wireTabs(list, panel) {
  const n = ++tabSeq;
  list.id = list.id || "tablist-" + n;
  panel.id = panel.id || "tabpanel-" + n;
  panel.setAttribute("role", "tabpanel");
  list.dataset.controls = panel.id;
  syncTabs(list);
}
function syncTabs(list) {
  const tabs = [...list.querySelectorAll('[role="tab"]')];
  const panel = document.getElementById(list.dataset.controls || "");
  const on = tabs.find((t) => t.getAttribute("aria-selected") === "true") || tabs.find((t) => !t.disabled);
  tabs.forEach((t, i) => {
    t.id = t.id || `${list.id}-tab-${i}`;
    if (panel) t.setAttribute("aria-controls", panel.id);
    t.tabIndex = t === on ? 0 : -1;
  });
  if (panel && on) panel.setAttribute("aria-labelledby", on.id);
}
function syncAllTabs() {
  document.querySelectorAll('[role="tablist"]').forEach((l) => { if (l.id) syncTabs(l); });
}
document.addEventListener("keydown", (e) => {
  const tab = e.target.closest && e.target.closest('[role="tab"]');
  const list = tab && tab.closest('[role="tablist"]');
  if (!list || e.metaKey || e.ctrlKey || e.altKey) return;
  const tabs = [...list.querySelectorAll('[role="tab"]')].filter((t) => !t.disabled);
  const i = tabs.indexOf(tab);
  let to = -1;
  if (e.key === "ArrowRight") to = (i + 1) % tabs.length;
  else if (e.key === "ArrowLeft") to = (i - 1 + tabs.length) % tabs.length;
  else if (e.key === "Home") to = 0;
  else if (e.key === "End") to = tabs.length - 1;
  if (to < 0) return;
  e.preventDefault();
  tabs[to].click();
  const all = () => [...list.querySelectorAll('[role="tab"]')].filter((t) => !t.disabled);
  const focus = () => { const t = all()[to]; if (t) t.focus(); };
  focus();
  Promise.resolve().then(focus);
});
new MutationObserver(() => syncAllTabs()).observe(document.documentElement, { subtree: true, childList: true, attributes: true, attributeFilter: ["aria-selected"] });
const dotPill = (text, tone) => el("span", { class: "pill pill--" + tone }, el("span", { class: "statusdot" }), text);
function searchBox(placeholder, onInput, value = "") {
  const input = el("input", { class: "input input--mono", type: "search", placeholder, "aria-label": placeholder, "data-search": "", value });
  input.addEventListener("input", () => onInput(input.value));
  return el("span", { class: "searchwrap" }, icon("search", 12), input);
}
const spacer = () => el("span", { class: "spacer" });
const empty = (title, ...hint) => el("div", { class: "empty" }, el("h2", {}, title), hint.length ? el("p", {}, ...hint) : null);
const code = (t) => el("code", {}, t);
function banner(kind, ...kids) {
  return el("div", { class: "banner" + (kind ? " banner--" + kind : ""), role: kind === "err" ? "alert" : null },
    icon(kind === "err" || kind === "warn" ? "alert" : "check"), el("div", { style: "min-width:0;flex:1" }, ...kids));
}
const loadbar = () => el("div", { class: "loadbar", role: "progressbar", "aria-label": "Loading" });
function errorBanner(e, retry) {
  return el("div", { class: "stack" }, banner("err", el("span", { class: "mono" }, e.message || String(e))),
    retry ? el("div", {}, btn("Retry", { icon: "refresh", onclick: retry })) : null);
}
function debounce(fn, ms) {
  let t;
  return (...a) => { clearTimeout(t); t = setTimeout(() => fn(...a), ms); };
}

// ------------------------------------------------------------------ formatting

const pad = (n, w = 2) => String(n).padStart(w, "0");
const nf = new Intl.NumberFormat();
const num = (n) => (n == null ? "" : nf.format(n));
function clock(iso, ms = true) {
  const d = new Date(iso);
  if (isNaN(d)) return "";
  return pad(d.getHours()) + ":" + pad(d.getMinutes()) + ":" + pad(d.getSeconds()) + (ms ? "." + pad(d.getMilliseconds(), 3) : "");
}
function dur(ms) {
  if (ms == null) return "";
  if (ms < 1) return Math.round(ms * 1000) + " µs";
  if (ms < 10) return ms.toFixed(1) + " ms";
  if (ms < 1000) return Math.round(ms) + " ms";
  return (ms / 1000).toFixed(2) + " s";
}
function bytes(n) {
  if (n == null) return "";
  if (n < 1024) return n + " B";
  const u = ["KiB", "MiB", "GiB", "TiB"];
  let i = -1;
  do { n /= 1024; i++; } while (n >= 1024 && i < u.length - 1);
  return n.toFixed(1) + " " + u[i];
}
function uptime(s) {
  s = Math.max(0, Math.floor(s));
  const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), x = s % 60;
  return h ? `${h}h ${m}m ${x}s` : m ? `${m}m ${x}s` : `${x}s`;
}
function rel(iso) {
  const s = Math.round((new Date(iso) - Date.now()) / 1000);
  if (isNaN(s)) return "";
  const a = Math.abs(s);
  const t = a < 60 ? a + "s" : a < 3600 ? Math.floor(a / 60) + "m" : a < 86400 ? Math.floor(a / 3600) + "h " + Math.floor((a % 3600) / 60) + "m" : Math.floor(a / 86400) + "d";
  return s >= 0 ? (a < 2 ? "now" : "in " + t) : t + " ago";
}
const abs = (iso) => { const d = new Date(iso); return isNaN(d) ? "" : d.toLocaleString(); };
const baseName = (p) => (p || "").split(/[\\/]/).slice(-2).join("/");
const methodTone = { GET: "ok", POST: "info", PUT: "warn", PATCH: "warn", DELETE: "err" };
const statusTone = (s) => (s >= 500 ? "err" : s >= 400 ? "warn" : s >= 300 ? "info" : s >= 200 ? "ok" : "acc");

async function copyText(text) {
  try { await navigator.clipboard.writeText(text); return true; } catch { /* fall back below */ }
  const ta = el("textarea", { style: "position:fixed;opacity:0" });
  ta.value = text;
  document.body.append(ta);
  ta.select();
  let ok = false;
  try { ok = document.execCommand("copy"); } catch { ok = false; }
  ta.remove();
  return ok;
}
function copyBtn(getText, label = "Copy") {
  const b = iconBtn("copy", label, async () => {
    const ok = await copyText(getText());
    b.replaceChildren(icon(ok ? "check" : "alert"));
    setTimeout(() => b.replaceChildren(icon("copy")), 1200);
  });
  return b;
}

// ------------------------------------------------------------------ API client

let csrf = "";
async function request(path, opts = {}) {
  const res = await fetch("/api/" + path, { cache: "no-store", credentials: "same-origin", ...opts });
  const t = res.headers.get("X-Fletch-CSRF-Token");
  if (t) csrf = t;
  return res;
}
async function readJSON(res) {
  const text = await res.text();
  let body = null;
  try { body = text ? JSON.parse(text) : null; } catch { body = null; }
  if (!res.ok) {
    const e = new Error((body && body.error) || text.trim().slice(0, 200) || res.statusText);
    e.status = res.status;
    e.body = body;
    e.code = body && body.code;
    throw e;
  }
  return body;
}
const get = async (path) => readJSON(await request(path));
async function send(path, body, method = "POST", retry = true) {
  if (!csrf) await request("panels");
  const res = await request(path, {
    method,
    headers: { "X-Fletch-CSRF": csrf, "Content-Type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (res.status === 403 && retry) {
    const j = await res.clone().json().catch(() => null);
    if (j && j.code === "csrf") { await request("panels"); return send(path, body, method, false); }
  }
  return readJSON(res);
}
const enc = encodeURIComponent;

// -------------------------------------------------------------- store and bus

const store = {
  overview: null,
  panels: [],
  requests: [],
  logs: [],
  dumps: [],
  mail: { provider: "", inbox: true, total: 0, messages: [] },
  failedJobs: 0,
};
const subs = new Map();
function on(type, fn) {
  if (!subs.has(type)) subs.set(type, new Set());
  subs.get(type).add(fn);
  return () => subs.get(type).delete(fn);
}
function emit(type, data) {
  for (const f of [...(subs.get(type) || [])]) {
    try { f(data); } catch (e) { console.error(e); }
  }
}
function ring(arr, item, cap) {
  if (arr.some((x) => x.id === item.id)) return false;
  arr.unshift(item);
  if (arr.length > cap) arr.length = cap;
  return true;
}
const seen = new Set((() => { try { return JSON.parse(ls.get(K.seen, "[]")); } catch { return []; } })());
function markSeen(id) {
  if (seen.has(id)) return;
  seen.add(id);
  ls.set(K.seen, JSON.stringify([...seen].slice(-500)));
  updateBadges();
}
const unread = () => store.mail.messages.filter((m) => !seen.has(m.id)).length;

// ----------------------------------------------------------------- JSON views

const ISO = /^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}/;
const TOKEN = /("(?:\\.|[^"\\])*")(\s*:)?|\b(?:true|false)\b|\bnull\b|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|[{}\[\],:]/g;
function jsonInline(v, max = 240) {
  let s;
  try { s = JSON.stringify(v); } catch { s = String(v); }
  const cut = s.length > max;
  if (cut) s = s.slice(0, max);
  const out = el("span", {});
  let last = 0;
  for (const m of s.matchAll(TOKEN)) {
    if (m.index > last) out.append(s.slice(last, m.index));
    const t = m[0];
    let cls = "p";
    if (m[1]) cls = m[2] ? "k" : "s";
    else if (t === "true" || t === "false") cls = "b";
    else if (t === "null") cls = "nl";
    else if (/^-?\d/.test(t)) cls = "n";
    out.append(el("span", { class: cls }, t));
    last = m.index + t.length;
  }
  if (last < s.length) out.append(s.slice(last));
  if (cut) out.append(el("span", { class: "p" }, "…"));
  return out;
}

// Tree viewer for dumps, job payloads, JSON cells and custom panels.
function leaf(v) {
  if (v === null || v === undefined) return el("span", { class: "nl" }, "null");
  if (typeof v === "number") return el("span", { class: "n" }, String(v));
  if (typeof v === "boolean") return el("span", { class: "b" }, String(v));
  const s = String(v);
  if (s.length > 512) {
    const span = el("span", { class: "s" }, JSON.stringify(s.slice(0, 512)), " ");
    const more = el("button", { type: "button", class: "tree__more", onclick: () => span.replaceChildren(JSON.stringify(s)) }, "… " + num(s.length - 512) + " more");
    span.append(more);
    return span;
  }
  return el("span", { class: "s" }, JSON.stringify(s));
}
function treeNode(key, v, level, max) {
  const row = el("div", { class: "tree__row" });
  const k = key == null ? [] : [el("span", { class: "k" }, String(key)), el("span", { class: "p" }, ": ")];
  if (v === null || typeof v !== "object") {
    row.append(el("span", { class: "tree__sp" }), ...k, leaf(v));
    return row;
  }
  const isArr = Array.isArray(v);
  const entries = isArr ? v.map((x, i) => [i, x]) : Object.entries(v);
  if (!entries.length) {
    row.append(el("span", { class: "tree__sp" }), ...k, el("span", { class: "p" }, isArr ? "[]" : "{}"));
    return row;
  }
  const shape = isArr ? `[ ${entries.length} ${entries.length === 1 ? "item" : "items"} ]` : `{ ${entries.length} ${entries.length === 1 ? "field" : "fields"} }`;
  const wrap = el("div", {});
  let kids = null;
  const caret = el("button", { type: "button", class: "tree__caret", "aria-expanded": "false", "aria-label": "Expand" }, icon("chevron-right", 12));
  const toggle = (open) => {
    caret.setAttribute("aria-expanded", String(open));
    if (open && !kids) {
      kids = el("div", { class: "tree__kids" }, entries.map(([ck, cv]) => treeNode(ck, cv, level + 1, max)));
      wrap.append(kids);
    }
    if (kids) kids.hidden = !open;
  };
  caret.addEventListener("click", () => toggle(caret.getAttribute("aria-expanded") !== "true"));
  row.append(caret, ...k, el("span", { class: "p" }, shape));
  wrap.append(row);
  if (level < max) toggle(true);
  return wrap;
}
function tree(value, max = 2) {
  return el("div", { class: "tree" }, treeNode(null, value, 0, max));
}

// -------------------------------------------------------------------- tables

function b64size(s) { return Math.floor((s.length * 3) / 4) - (s.endsWith("==") ? 2 : s.endsWith("=") ? 1 : 0); }
function hexHead(b64) {
  try { return "0x" + [...atob(b64.slice(0, 8))].slice(0, 4).map((c) => pad(c.charCodeAt(0).toString(16))).join(""); } catch { return "0x"; }
}
// cell -> {cls, content, expand}: expand is the value shown in the detail row.
function cellOf(v) {
  if (v === null || v === undefined) return { cls: "c-null", content: "NULL" };
  if (typeof v === "number") return { cls: "c-num", content: String(v) };
  if (typeof v === "boolean") return { cls: "c-bool", content: String(v) };
  if (typeof v === "string") {
    if (ISO.test(v)) return { cls: "c-dim", content: v };
    const multi = v.includes("\n") || v.length > 80;
    return { cls: "c-str c-cell" + (multi ? " c-expand" : ""), content: v, expand: multi ? v : undefined };
  }
  if (typeof v === "object" && !Array.isArray(v) && Object.keys(v).length === 1 && typeof v.base64 === "string") {
    return { cls: "c-dim", content: `${hexHead(v.base64)}… (${bytes(b64size(v.base64))})` };
  }
  return { cls: "c-mono c-cell c-expand", content: jsonInline(v), expand: v };
}
function detailRow(cols, expand) {
  const body = typeof expand === "string" ? el("pre", { class: "pre", style: "padding:0;background:none" }, expand) : tree(expand, 2);
  return el("tr", { class: "detail" }, el("td", { colspan: cols }, body));
}
// columns: [{name, cls?, numeric?}] or strings; rows: arrays of values.
function gridTable(columns, rows, o = {}) {
  const cols = columns.map((c, i) => {
    const col = typeof c === "string" ? { name: c } : { ...c };
    const vals = rows.map((r) => r[i]).filter((v) => v !== null && v !== undefined);
    if (vals.length && vals.every((v) => typeof v === "number")) col.cls = (col.cls || "c-fit") + " c-r";
    return col;
  });
  const head = el("tr", {}, cols.map((c) => {
    const th = el("th", { class: c.cls || "c-fit", "aria-sort": o.onSort ? (o.sort === c.name ? (o.dir === "desc" ? "descending" : "ascending") : "none") : null }, c.label || c.name);
    if (o.onSort) {
      th.tabIndex = 0;
      th.addEventListener("click", () => o.onSort(c.name));
      th.addEventListener("keydown", (e) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); o.onSort(c.name); } });
    }
    return th;
  }));
  const body = el("tbody", {});
  for (const r of rows) {
    const tr = el("tr", {});
    r.forEach((v, i) => {
      const c = cellOf(v);
      const td = el("td", { class: c.cls }, c.content);
      if (c.expand !== undefined) {
        td.title = "Click to expand";
        td.addEventListener("click", () => {
          if (tr._detail) { tr._detail.remove(); tr._detail = null; return; }
          tr._detail = detailRow(cols.length, c.expand);
          tr.after(tr._detail);
        });
      }
      tr.append(td);
    });
    body.append(tr);
  }
  return el("div", { class: "tblwrap" }, el("table", { class: "tbl" }, el("thead", {}, head), body));
}
// Generic table for any list of objects (custom panels, jobs, routes).
function objectTable(items, o = {}) {
  const cols = [];
  for (const it of items) for (const k of Object.keys(it)) if (!cols.includes(k)) cols.push(k);
  return { cols, node: gridTable(cols.map((c) => ({ name: c, cls: "c-fit" })), items.map((it) => cols.map((c) => it[c])), o) };
}

// ------------------------------------------------------------------- drawer

let drawerClose = null;
function openDrawer(head, body, onClose) {
  const d = $("#drawer");
  if (drawerClose && drawerClose !== onClose) drawerClose();
  drawerClose = onClose || null;
  d.replaceChildren(
    el("div", { class: "drawer__head" }, el("div", { style: "display:flex;align-items:center;gap:8px;min-width:0;flex:1" }, head), iconBtn("x", "Close details", closeDrawer)),
    el("div", { class: "drawer__body" }, body));
  d.hidden = false;
  $("#main").dataset.drawer = "open";
}
function closeDrawer() {
  const d = $("#drawer");
  if (d.hidden) return;
  d.hidden = true;
  d.replaceChildren();
  delete $("#main").dataset.drawer;
  const f = drawerClose;
  drawerClose = null;
  if (f) f();
}
function kv(pairs) {
  const dl = el("dl", { class: "kv" });
  for (const [k, v] of pairs) {
    if (v == null || v === "") continue;
    dl.append(el("dt", {}, k), el("dd", {}, v));
  }
  return dl;
}
const section = (title, ...kids) => el("div", { class: "section" }, el("h2", { class: "section__h" }, title), ...kids);

// ----------------------------------------------------------- shared controls

function toast(message, kind = "err") {
  let host = $("#toasts");
  if (!host) { host = el("div", { id: "toasts", class: "toasts" }); document.body.append(host); }
  const t = el("div", { class: "toast toast--" + kind, role: "alert" }, message);
  host.append(t);
  setTimeout(() => t.remove(), 6000);
}
// A destructive button that turns into an inline confirm naming what it affects.
function confirmAction(o) {
  const host = el("span", { class: "confirm" });
  const reset = () => {
    host.removeAttribute("data-open");
    host.replaceChildren(o.iconOnly
      ? iconBtn(o.icon || "trash", o.label, ask, "btn--danger")
      : btn(o.label, { icon: o.icon, cls: "btn--danger", onclick: ask, disabled: o.disabled && o.disabled() }));
  };
  function ask() {
    host.setAttribute("data-open", "");
    const cancel = btn("Cancel", { onclick: reset });
    host.replaceChildren(
      el("span", {}, o.prompt()), cancel,
      btn(o.confirmLabel || "Confirm", {
        cls: "btn--danger",
        onclick: async () => {
          try { await o.onConfirm(); } catch (e) { toast(e.message); }
          reset();
        },
      }));
    cancel.focus();
  }
  host._reset = reset;
  reset();
  return host;
}
function seg(options, value, onChange) {
  const box = el("div", { class: "seg", role: "group", style: "width:auto" });
  const draw = (v) => box.replaceChildren(...options.map(([val, label, ic]) =>
    el("button", { type: "button", class: "seg__btn", "aria-pressed": String(val === v), style: "padding:0 10px", onclick: () => { draw(val); onChange(val); } }, ic ? icon(ic, 12) : null, label)));
  draw(value);
  return box;
}

// -------------------------------------------------------------------- shell

const NAV = [
  ["App", [["overview", "Overview", "overview"], ["routes", "Routes", "routes"], ["config", "Config", "lock"]]],
  ["Data", [["database", "Database", "database"], ["storage", "Storage", "storage"], ["jobs", "Jobs", "jobs"], ["events", "Events", "events"], ["mail", "Mail", "mail"]]],
  ["Runtime", [["requests", "Requests", "requests"], ["logs", "Logs", "logs"], ["dumps", "Dumps", "dumps"], ["commands", "Commands", "terminal"]]],
];
const FIXED = new Set(["overview", "routes", "requests", "jobs", "mail", "commands"]);
const badges = { database: null };

function navItem(view, href, label, ic) {
  return el("li", {}, el("a", { class: "navitem", href, "data-view": view, title: label },
    icon(ic), el("span", { class: "navitem__label" }, label), el("span", { class: "cnt", hidden: true })));
}
function buildNav() {
  const nav = $("#nav");
  nav.replaceChildren();
  const custom = store.panels.filter((p) => !FIXED.has(p.id));
  const groups = [...NAV];
  if (custom.length) groups.push(["Panels", custom.map((p) => ["p:" + p.id, p.title || p.id, "panels"])]);
  groups.forEach(([name, items], gi) => {
    nav.append(el("div", { class: "navgroup" },
      el("div", { class: "navgroup__label", id: "g-" + gi }, name),
      el("ul", { "aria-labelledby": "g-" + gi }, items.map(([id, label, ic]) =>
        navItem(id, "#" + (id.startsWith("p:") ? "p/" + id.slice(2) : id), label, ic)))));
  });
  updateBadges();
}
function setBadge(view, text, kind) {
  const c = $(`.navitem[data-view="${view}"] .cnt`);
  if (!c) return;
  if (text == null || text === "" || text === 0) { c.hidden = true; return; }
  c.hidden = false;
  c.textContent = typeof text === "number" ? (text >= 1000 ? (text / 1000).toFixed(1).replace(".0", "") + "k" : String(text)) : text;
  c.className = "cnt" + (kind ? " cnt--" + kind : "");
}
function updateBadges() {
  const o = store.overview;
  if (o) { setBadge("routes", o.routes); setBadge("commands", o.commands); }
  setBadge("requests", store.requests.length);
  setBadge("logs", store.logs.length);
  setBadge("dumps", store.dumps.length, "hot");
  const u = unread();
  setBadge("mail", u ? `${u}/${store.mail.total}` : store.mail.total, u ? "hot" : "");
  setBadge("jobs", store.failedJobs, "err");
  setBadge("database", badges.database);
}
function applyOverview(o) {
  $("#appname").textContent = o.app;
  $("#appname").title = o.app;
  $("#railver").textContent = `fletch ${o.version} · ${o.go_version}`;
  document.title = `${o.app} · Fletch dev`;
  const a = $("#appurl");
  if (o.app_url) {
    a.hidden = false;
    a.href = o.app_url;
    a.replaceChildren(o.app_url.startsWith("https:") ? icon("lock", 12) : null, el("span", { class: "truncate" }, o.app_url.replace(/^https?:\/\//, "")));
    a.title = o.app_url;
  }
  updateBadges();
}
async function refreshOverview() {
  const o = await get("overview");
  if (o.csrf_token) csrf = o.csrf_token;
  store.overview = o;
  applyOverview(o);
  emit("overview", o);
  return o;
}
let jobsProbe = true;
async function refreshJobBadge() {
  if (!jobsProbe) return;
  try {
    const j = await get("jobs?limit=1");
    if (!j.managed) { jobsProbe = false; return; }
    store.failedJobs = (j.counts && j.counts.failed) || 0;
    updateBadges();
  } catch (e) { if (e.status === 404 || e.status === 501) jobsProbe = false; }
}
async function refreshMail() {
  try {
    const m = await get("mail");
    store.mail = m;
    emit("mail", m);
    updateBadges();
  } catch { /* the mail panel reports its own errors */ }
}
async function primeStores() {
  const [rq, lg, dp] = await Promise.allSettled([get("requests"), get("logs"), get("dumps")]);
  if (rq.status === "fulfilled") store.requests = rq.value || [];
  if (lg.status === "fulfilled") store.logs = (lg.value.entries || []);
  if (dp.status === "fulfilled") store.dumps = (dp.value.entries || []);
  await refreshMail();
  updateBadges();
  emit("reset");
}

// ------------------------------------------------------------------- theme

function applyTheme(v) {
  if (v === "system") document.documentElement.removeAttribute("data-theme");
  else document.documentElement.setAttribute("data-theme", v);
  for (const b of document.querySelectorAll("[data-theme-set]")) b.setAttribute("aria-pressed", String(b.dataset.themeSet === v));
}

// ------------------------------------------------------------- live stream

let es = null, retries = 0, retryTimer = null, firstHello = true;
function setConn(state, title) {
  const c = $("#conn");
  c.className = "conn" + (state === "live" ? " conn--live" : state === "down" ? " conn--down" : "");
  c.title = title;
  $("#connlabel").textContent = title;
}
function parse(e) { try { return JSON.parse(e.data); } catch { return null; } }
function connect() {
  clearTimeout(retryTimer);
  setConn("connecting", "connecting");
  es = new EventSource("/api/events");
  es.onopen = () => { retries = 0; setConn("live", "live"); };
  es.addEventListener("hello", () => {
    if (!firstHello) primeStores();
    firstHello = false;
  });
  es.addEventListener("request", (e) => { const r = parse(e); if (r && ring(store.requests, r, 200)) { emit("request", r); updateBadges(); } });
  es.addEventListener("log", (e) => { const r = parse(e); if (r && ring(store.logs, r, 500)) { emit("log", r); updateBadges(); } });
  es.addEventListener("dump", (e) => { const r = parse(e); if (r && ring(store.dumps, r, 200)) { emit("dump", r); updateBadges(); } });
  es.addEventListener("mail", debounce(refreshMail, 120));
  es.onerror = () => {
    es.close();
    clearTimeout(retryTimer);
    let wait = Math.min(10, 2 ** retries++);
    const tick = () => {
      if (wait <= 0) { connect(); return; }
      setConn("down", `reconnecting in ${wait}s`);
      wait--;
      retryTimer = setTimeout(tick, 1000);
    };
    tick();
  };
}

// ------------------------------------------------------------------- router

const VIEWS = {};
let ctx = null;
function setActive(id) {
  for (const a of document.querySelectorAll(".navitem")) {
    if (a.dataset.view === id) a.setAttribute("aria-current", "page"); else a.removeAttribute("aria-current");
  }
}
function teardown() {
  if (ctx) { ctx.dead = true; for (const f of ctx.cleanups) f(); ctx = null; }
  $("#viewtools").replaceChildren();
}
async function mount(id, sub) {
  teardown();
  closeDrawer();
  const v = id === "p:ai" ? aiPanelView("ai") : id.startsWith("p:") ? customPanelView(id.slice(2)) : VIEWS[id];
  const root = $("#view");
  root.replaceChildren();
  root.className = "view" + (v.cls ? " " + v.cls : "");
  root.removeAttribute("data-detail");
  const c = ctx = {
    id, sub, root, dead: false, cleanups: [],
    on(type, fn) { this.cleanups.push(on(type, fn)); },
    every(ms, fn) { const t = setInterval(() => { if (!document.hidden) fn(); }, ms); this.cleanups.push(() => clearInterval(t)); },
    meta(t) { $("#viewmeta").textContent = t || ""; },
    tools(...nodes) { $("#viewtools").replaceChildren(...nodes.flat().filter(Boolean)); },
  };
  $("#viewtitle").textContent = v.title;
  c.meta("");
  setActive(id);
  $("#app").removeAttribute("data-nav");
  try { await v.mount(c); } catch (e) {
    if (c.dead) return;
    root.className = "view";
    root.replaceChildren(errorBanner(e, () => mount(id, sub)));
  }
}
function route() {
  const h = location.hash.slice(1);
  const i = h.indexOf("/");
  let id = i < 0 ? h : h.slice(0, i);
  let sub = i < 0 ? "" : h.slice(i + 1);
  try { sub = decodeURIComponent(sub); } catch { /* a hand-typed malformed escape stays as typed */ }
  if (id === "p") { id = "p:" + sub; sub = ""; }
  if (!id.startsWith("p:") && !VIEWS[id]) id = "overview";
  if (ctx && ctx.id === id && ctx.onSub) { ctx.sub = sub; ctx.onSub(sub); return; }
  mount(id, sub);
}

// ----------------------------------------------------------------- overview

const statusTones = { ok: "ok", warn: "warn", error: "err", off: "" };
VIEWS.overview = {
  title: "Overview",
  async mount(c) {
    c.root.append(loadbar());
    const draw = (o) => {
      c.meta(`${o.mode} · pid ${o.pid}`);
      const st = o.status || {};
      const names = { db: "DB", queue: "Queue", mail: "Mail", tls: "TLS" };
      const pills = Object.keys(names).filter((k) => st[k]).map((k) => {
        const s = st[k];
        const p = dotPill(`${names[k]} ${s.label}${s.detail && k === "queue" ? " · " + s.detail : ""}`, statusTones[s.state] ?? "");
        if (s.detail) p.title = s.detail;
        return p;
      });
      const m = o.memory || {};
      const https = (o.app_url || "").startsWith("https:");
      const metric = (k, v, s) => el("div", { class: "card metric" }, el("div", { class: "metric__k" }, k), el("div", { class: "metric__v" }, v), el("div", { class: "metric__s" }, s || " "));
      const subs = Object.entries(o.subsystems || {}).sort(([a], [b]) => a.localeCompare(b));
      const hero = el("div", { class: "card hero" },
        el("div", { class: "hero__top" },
          o.app_url ? el("a", { class: "urlpill", href: o.app_url, target: "_blank", rel: "noopener", style: "height:32px" },
            https ? icon("lock", 14) : null, o.app_url, icon("external", 12)) : null,
          pill("DEV", "acc", "pill--lg"),
          el("span", { class: "pill pill--lg" }, icon("clock", 12), "up " + uptime(o.uptime_seconds))),
        el("div", { class: "hero__meta" },
          el("span", {}, "fletch ", el("b", {}, o.version)),
          el("span", {}, "go ", el("b", {}, (o.go_version || "").replace(/^go/, ""))),
          el("span", {}, "pid ", el("b", {}, String(o.pid))),
          el("span", {}, "started ", el("b", {}, clock(o.started, false))),
          el("span", { class: "truncate", title: o.working_dir }, "cwd ", el("b", {}, o.working_dir)),
          o.tls && o.tls.enabled ? el("span", { class: "truncate", title: (o.tls.hosts || []).join(", ") }, "tls ", el("b", {}, (o.tls.hosts || []).join(" "))) : null,
          o.tls && o.tls.ca_file ? el("span", { class: "truncate", title: o.tls.ca_file }, "ca ", el("b", {}, o.tls.ca_file)) : null),
        el("div", { class: "hero__pills" }, pills));
      const metrics = el("div", { class: "metrics" },
        metric("Goroutines", num(o.goroutines)),
        metric("Heap in use", bytes(m.heap_alloc_bytes), "sys " + bytes(m.sys_bytes)),
        metric("GC cycles", num(m.num_gc)),
        metric("Requests", num(o.requests), `${num(o.routes)} routes · ${num(o.live_pages)} live`));
      const table = subs.length
        ? el("div", { class: "tblwrap" }, el("table", { class: "tbl" },
          el("thead", {}, el("tr", {}, el("th", { class: "c-fit" }, "Subsystem"), el("th", { class: "c-fit" }, "Provider"), el("th", { class: "c-flex" }, "Settings"))),
          el("tbody", {}, subs.map(([name, s]) => {
            const settings = Object.entries(s.settings || {}).map(([k, v]) => `${k}=${v}`);
            if (s.store) settings.push("store=" + s.store);
            if (s.processor) settings.push("processor=" + s.processor);
            const text = settings.join("  ");
            return el("tr", {}, el("td", {}, name), el("td", { class: "c-mono" }, s.provider || ""), el("td", { class: "c-dim c-flex", title: text }, text));
          }))))
        : empty("No subsystems registered.");
      c.root.replaceChildren(hero, metrics, el("div", { class: "section" }, el("h2", { class: "section__h" }, "Subsystems"), table));
    };
    if (store.overview) draw(store.overview);
    c.on("overview", draw);
    const o = await refreshOverview();
    if (!store.overview || c.dead) return;
    if (!c.root.querySelector(".hero")) draw(o);
  },
};

// ------------------------------------------------------------------- routes

VIEWS.routes = {
  title: "Routes",
  cls: "view--flush",
  async mount(c) {
    c.root.append(loadbar());
    const routes = await get("routes");
    if (c.dead) return;
    let q = "", kind = "all", selected = null;
    const live = routes.filter((r) => r.kind === "live").length;
    const mounts = routes.filter((r) => r.kind === "mount").length;
    c.meta(`${routes.length} routes`);
    const body = el("tbody");
    const wrap = el("div", { class: "tblwrap fill" }, el("table", { class: "tbl" },
      el("thead", {}, el("tr", {}, el("th", { class: "c-fit" }, "Method"), el("th", { class: "c-flex" }, "Path"), el("th", { class: "c-fit" }, "Name"), el("th", { class: "c-fit" }, "Kind"), el("th", { class: "c-fit hide-md" }, "Handler"))), body));
    const matches = (r) => {
      if (kind === "GET" && r.method !== "GET") return false;
      if (kind === "POST" && r.method !== "POST") return false;
      if (kind === "live" && r.kind !== "live") return false;
      return !q || `${r.method} ${r.path} ${r.name || ""} ${r.kind} ${r.handler || ""}`.toLowerCase().includes(q);
    };
    const open = (r, tr) => {
      body.querySelectorAll("tr[aria-selected]").forEach((x) => x.removeAttribute("aria-selected"));
      tr.setAttribute("aria-selected", "true");
      openDrawer([pill(r.method || "*", methodTone[r.method], "pill--m"), el("span", { class: "mono truncate" }, r.path)],
        [kv([["Method", r.method || "*"], ["Path", r.path], ["Name", r.name], ["Kind", r.kind], ["Handler", r.handler], ["Link", r.link]])],
        () => { tr.removeAttribute("aria-selected"); tr.focus(); });
    };
    const draw = () => {
      const rows = routes.filter(matches).map((r) => {
        const tr = el("tr", { class: "clickable", tabindex: "0" },
          el("td", {}, pill(r.method || "*", methodTone[r.method], "pill--m")),
          el("td", { class: "c-flex c-mono" }, r.link ? el("a", { href: r.link, target: "_blank", rel: "noopener", onclick: (e) => e.stopPropagation() }, r.path, " ", icon("external", 12)) : r.path),
          el("td", { class: "c-mono c-fit c-dim" }, r.name || ""),
          el("td", {}, pill(r.kind, r.kind === "live" ? "acc" : "")),
          el("td", { class: "c-dim c-fit hide-md" }, r.handler || ""));
        tr.addEventListener("click", () => open(r, tr));
        tr.addEventListener("keydown", activate(() => open(r, tr)));
        return tr;
      });
      body.replaceChildren(...rows);
      if (!rows.length) body.append(el("tr", {}, el("td", { colspan: 5 }, empty(routes.length ? "No routes match the filter." : "No routes registered yet."))));
    };
    draw();
    c.root.replaceChildren(
      el("div", { class: "pane__bar" },
        searchBox("Filter routes", (v) => { q = v.toLowerCase(); draw(); }),
        seg([["all", "All"], ["GET", "GET"], ["POST", "POST"], ["live", "Live"]], "all", (v) => { kind = v; draw(); }),
        spacer(), el("span", { class: "note" }, `${routes.length} routes · ${live} live · ${mounts} mount`)),
      wrap);
  },
};

// ----------------------------------------------------------------- requests

VIEWS.requests = {
  title: "Requests",
  cls: "view--flush",
  async mount(c) {
    let q = "", paused = false, pending = 0, selectedId = null;
    const body = el("tbody");
    const wrap = el("div", { class: "tblwrap fill" }, el("table", { class: "tbl" },
      el("thead", {}, el("tr", {},
        el("th", { class: "c-fit" }, "Time"), el("th", { class: "c-fit" }, "Method"), el("th", { class: "c-flex" }, "Path"),
        el("th", { class: "c-fit" }, "Status"), el("th", { class: "c-fit c-r" }, "Duration"),
        el("th", { class: "c-fit c-r hide-md" }, "Size"), el("th", { class: "c-fit hide-lg" }, "Request ID"))), body));
    const matches = (r) => !q || `${r.method} ${r.path} ${r.status}`.toLowerCase().includes(q);
    const hdrs = (h) => kv(Object.entries(h || {}).sort(([a], [b]) => a.localeCompare(b)).map(([k, v]) => [k, (v || []).join(", ")]));
    const show = (r, tr) => {
      selectedId = r.id;
      body.querySelectorAll("tr[aria-selected]").forEach((x) => x.removeAttribute("aria-selected"));
      tr.setAttribute("aria-selected", "true");
      const sections = [
        section("Summary", kv([["Time", abs(r.time)], ["Duration", dur(r.duration_ms)], ["Size", bytes(r.bytes)], ["Request ID", r.request_id], ["Remote", r.remote_addr]])),
      ];
      if (r.error || r.panic || r.stack) {
        sections.push(section("Error", kv([["Error", r.error], ["Panic", r.panic]]), r.stack ? el("pre", { class: "pre errstack" }, r.stack) : null));
      }
      if (r.query && Object.keys(r.query).length) sections.push(section("Query params", hdrs(r.query)));
      sections.push(section("Request headers", hdrs(r.request_headers)), section("Response headers", hdrs(r.response_headers)));
      openDrawer([pill(r.method, methodTone[r.method], "pill--m"), el("span", { class: "mono truncate", title: r.path }, r.path), pill(String(r.status), statusTone(r.status), "pill--s")],
        sections, () => { selectedId = null; tr.removeAttribute("aria-selected"); if (tr.isConnected) tr.focus(); });
    };
    const rowFor = (r, flash) => {
      const tr = el("tr", { class: "clickable" + (flash ? " flash" : ""), tabindex: "0", dataset: { id: r.id }, "aria-selected": r.id === selectedId ? "true" : null },
        el("td", { class: "c-fit c-dim", title: abs(r.time) }, clock(r.time)),
        el("td", {}, pill(r.method, methodTone[r.method], "pill--m")),
        el("td", { class: "c-flex c-mono", title: r.path }, r.path),
        el("td", {}, pill(String(r.status), statusTone(r.status), "pill--s")),
        el("td", { class: "c-fit c-r c-mono" }, dur(r.duration_ms)),
        el("td", { class: "c-fit c-r c-mono hide-md" }, bytes(r.bytes)),
        el("td", { class: "c-fit c-dim hide-lg" }, r.request_id || ""));
      tr.addEventListener("click", () => show(r, tr));
      tr.addEventListener("keydown", activate(() => show(r, tr)));
      return tr;
    };
    const countNote = el("span", { class: "note" });
    const draw = () => {
      const rows = store.requests.filter(matches).map((r) => rowFor(r, false));
      body.replaceChildren(...rows);
      if (!rows.length) {
        body.append(el("tr", {}, el("td", { colspan: 7 }, store.requests.length
          ? empty("No requests match the filter.")
          : empty("No requests yet", "Open the app at ", code(store.overview ? store.overview.app_url : "the app URL"), "; every request it serves shows up here."))));
      }
      countNote.textContent = `${store.requests.length} kept · newest first`;
    };
    const pauseBtn = btn("Pause", { icon: "pause", onclick: () => {
      paused = !paused;
      if (!paused) { pending = 0; draw(); }
      drawPause();
    } });
    const drawPause = () => {
      pauseBtn.replaceChildren(icon(paused ? "play" : "pause"), paused ? "Resume" : "Pause", paused && pending ? pill(`${pending} new`, "acc") : null);
    };
    c.on("request", (r) => {
      if (paused) { pending++; drawPause(); return; }
      if (!matches(r)) return;
      const first = body.firstElementChild;
      if (first && !first.dataset.id) body.replaceChildren();
      body.prepend(rowFor(r, true));
      while (body.children.length > 200) body.lastElementChild.remove();
      countNote.textContent = `${store.requests.length} kept · newest first`;
    });
    c.on("reset", draw);
    c.root.append(
      el("div", { class: "pane__bar" },
        searchBox("Filter method, path, status", (v) => { q = v.toLowerCase(); draw(); }),
        spacer(), countNote, pauseBtn,
        confirmAction({
          label: "Clear", icon: "trash", prompt: () => `Clear ${store.requests.length} requests?`, confirmLabel: "Clear",
          onConfirm: async () => { await send("requests/clear"); store.requests = []; closeDrawer(); draw(); updateBadges(); },
        })),
      wrap);
    draw();
  },
};

// --------------------------------------------------------------------- logs

const LEVEL_RANK = { DEBUG: 0, INFO: 1, WARN: 2, ERROR: 3 };
const LEVEL_TONE = { DEBUG: "", INFO: "info", WARN: "warn", ERROR: "err" };
VIEWS.logs = {
  title: "Logs",
  cls: "view--flush",
  async mount(c) {
    let level = ls.get(K.level, "ALL");
    if (level !== "ALL" && !(level in LEVEL_RANK)) level = "ALL";
    let q = "", paused = false, missed = 0, atBottom = true;
    const list = el("div", { class: "fill logs", role: "log", "aria-live": "off" });
    const chip = el("button", { type: "button", class: "chip", hidden: true, onclick: () => { list.scrollTop = list.scrollHeight; } });
    const text = (e) => (e.message + " " + Object.entries(e.attrs || {}).map(([k, v]) => k + " " + v).join(" ")).toLowerCase();
    const passes = (e) => (level === "ALL" || (LEVEL_RANK[e.level] ?? 1) >= LEVEL_RANK[level]) && (!q || text(e).includes(q));
    const lineFor = (e) => {
      const m = el("div", { class: "logline__m" }, e.message);
      for (const [k, v] of Object.entries(e.attrs || {})) {
        const s = typeof v === "string" ? v : JSON.stringify(v);
        const val = el("i", { title: e.source || "" }, s.length > 80 ? s.slice(0, 80) + "…" : s);
        const a = el("span", { class: "attr" + (s.length > 80 ? " attr--long" : "") }, el("b", {}, k), "=", val);
        if (s.length > 80) a.addEventListener("click", () => { val.textContent = val.textContent.endsWith("…") ? s : s.slice(0, 80) + "…"; }, false);
        m.append(a);
      }
      return el("div", { class: "logline", title: e.source ? e.source : null },
        el("span", { class: "logline__t", title: abs(e.time) }, clock(e.time)),
        pill(e.level, LEVEL_TONE[e.level], "pill--s"), m);
    };
    const stick = () => { list.scrollTop = list.scrollHeight; };
    const draw = () => {
      const items = store.logs.filter(passes).reverse();
      list.replaceChildren(...items.map(lineFor));
      if (!items.length) list.append(store.logs.length ? empty("No log lines match the filter.") : empty("No log lines yet", "The dashboard captures every ", code("slog"), " record, including Debug."));
      missed = 0; chip.hidden = true;
      stick();
    };
    list.addEventListener("scroll", () => {
      atBottom = list.scrollHeight - list.scrollTop - list.clientHeight < 24;
      if (atBottom) { missed = 0; chip.hidden = true; }
    });
    chip.addEventListener("click", stick);
    c.on("log", (e) => {
      if (paused) { missed++; pauseBtn.replaceChildren(icon("play"), "Resume", pill(`${missed} new`, "acc")); return; }
      if (!passes(e)) return;
      if (!list.querySelector(".logline")) list.replaceChildren();
      list.append(lineFor(e));
      while (list.children.length > 500) list.firstElementChild.remove();
      if (atBottom) stick(); else { missed++; chip.hidden = false; chip.textContent = `${missed} new`; }
    });
    c.on("reset", draw);
    const pauseBtn = btn("Pause", { icon: "pause", onclick: () => {
      paused = !paused;
      pauseBtn.replaceChildren(icon(paused ? "play" : "pause"), paused ? "Resume" : "Pause");
      if (!paused) draw();
    } });
    c.meta(`slog · ${store.logs.length} kept`);
    c.root.append(
      el("div", { class: "pane__bar" },
        seg([["ALL", "All"], ["DEBUG", "Debug"], ["INFO", "Info"], ["WARN", "Warn"], ["ERROR", "Error"]], level, (v) => { level = v; ls.set(K.level, v); draw(); }),
        searchBox("Search message or attr", (v) => { q = v.toLowerCase(); draw(); }),
        spacer(), pauseBtn,
        confirmAction({
          label: "Clear", icon: "trash", prompt: () => `Clear ${store.logs.length} log lines?`, confirmLabel: "Clear",
          onConfirm: async () => { await send("logs/clear"); store.logs = []; draw(); updateBadges(); },
        })),
      el("div", { class: "feedwrap" }, list, chip));
    draw();
  },
};

// ------------------------------------------------------------------- events

const EVENT_KINDS = [["all", "All"], ["publish", "Publish"], ["deliver", "Deliver"], ["decode_error", "Decode errors"], ["error", "Errors"]];
const EVENT_TONE = { publish: "info", deliver: "ok", decode_error: "warn", subscribe: "acc", unsubscribe: "" };
const EVENT_LABEL = { publish: "publish", deliver: "deliver", decode_error: "decode", subscribe: "subscribe", unsubscribe: "unsub" };
const EVENT_CAPS = ["groups", "patterns", "tx", "outbox"];
VIEWS.events = {
  title: "Events",
  cls: "view--flush",
  async mount(c) {
    let info = await get("pubsub");
    if (c.dead) return;
    let events = info.events || [];
    let kind = "all", q = "", paused = false, pending = 0, selectedId = null, live = false;
    const body = el("tbody");
    const wrap = el("div", { class: "tblwrap fill" }, el("table", { class: "tbl" },
      el("thead", {}, el("tr", {},
        el("th", { class: "c-fit" }, "Time"), el("th", { class: "c-fit" }, "Kind"), el("th", { class: "c-flex" }, "Topic"),
        el("th", { class: "c-fit hide-md" }, "Delivery"), el("th", { class: "c-fit hide-lg" }, "ID"),
        el("th", { class: "c-fit c-r hide-md" }, "Subs"), el("th", { class: "c-fit c-r" }, "Latency"), el("th", { class: "c-fit" }, "Error"))), body));
    const matches = (e) => (kind === "all" || (kind === "error" ? !!e.error : e.kind === kind))
      && (!q || `${e.kind} ${e.topic || ""} ${e.pattern || ""} ${e.mode || ""} ${e.message_id || ""} ${e.error || ""}`.toLowerCase().includes(q));
    const topicOf = (e) => e.topic || e.pattern || "";
    const prettyPayload = (e) => {
      if (e.payload === undefined) return "";
      if (e.payload_json) return JSON.stringify(e.payload, null, 2);
      return typeof e.payload === "string" ? e.payload : JSON.stringify(e.payload);
    };

    const topicList = el("datalist", { id: "events-topics" });
    const refreshTopics = () => {
      const names = new Set();
      for (const t of info.topics || []) if (!/[*>]/.test(t)) names.add(t);
      for (const e of events) if (e.topic) names.add(e.topic);
      topicList.replaceChildren(...[...names].sort().map((t) => el("option", { value: t })));
    };

    const topicIn = el("input", { class: "input input--mono", id: "ev-topic", list: "events-topics", placeholder: "orders.created", spellcheck: "false", autocomplete: "off", style: "width:min(100%,320px)" });
    const payloadIn = el("textarea", { class: "textarea", id: "ev-payload", spellcheck: "false", rows: "4", "aria-label": "JSON payload", placeholder: '{"id": 1}' });
    payloadIn.value = "{}";
    const metaRows = el("div", { class: "stack", style: "padding:0;gap:4px" });
    const addMeta = (k = "", v = "") => {
      const row = el("div", { class: "metarow" },
        el("input", { class: "input input--mono", placeholder: "meta key", "aria-label": "Meta key", spellcheck: "false", value: k }),
        el("input", { class: "input input--mono", placeholder: "value", "aria-label": "Meta value", spellcheck: "false", value: v }),
        iconBtn("x", "Remove meta row", () => row.remove()));
      metaRows.append(row);
    };
    const formMsg = el("span", { class: "note", role: "status", "aria-live": "polite" });
    const publishBtn = btn("Publish", { icon: "play", cls: "btn--primary", onclick: async () => {
      const topic = topicIn.value.trim();
      if (!topic) { formMsg.textContent = "Enter a topic."; topicIn.focus(); return; }
      let payload;
      try { payload = JSON.parse(payloadIn.value); } catch (e) { formMsg.textContent = "Payload is not valid JSON: " + e.message; payloadIn.focus(); return; }
      const meta = {};
      for (const row of metaRows.children) {
        const [k, v] = row.querySelectorAll("input");
        if (k.value.trim()) meta[k.value.trim()] = v.value;
      }
      publishBtn.disabled = true;
      try {
        const r = await send("pubsub/publish", { topic, payload, meta });
        formMsg.textContent = "Published " + r.id;
      } catch (e) { formMsg.textContent = e.message; }
      publishBtn.disabled = false;
    } });
    const form = el("div", { class: "card eventform", hidden: true },
      el("div", { class: "eventform__grid" },
        el("label", { for: "ev-topic" }, "Topic"), topicIn,
        el("label", { for: "ev-payload" }, "Payload"), payloadIn,
        el("span", { class: "eventform__l" }, "Meta"), el("div", { class: "stack", style: "padding:0;gap:4px" }, metaRows, el("div", {}, btn("Add meta", { icon: "panels", onclick: () => addMeta() })))),
      el("div", { class: "eventform__foot" }, publishBtn, formMsg), topicList);
    const formBtn = btn("Publish test event", { icon: "play", onclick: () => {
      form.hidden = !form.hidden;
      formBtn.setAttribute("aria-expanded", String(!form.hidden));
      if (!form.hidden) topicIn.focus();
    } });
    formBtn.setAttribute("aria-expanded", "false");

    const show = (e, tr) => {
      selectedId = e.id;
      body.querySelectorAll("tr[aria-selected]").forEach((x) => x.removeAttribute("aria-selected"));
      if (tr) tr.setAttribute("aria-selected", "true");
      const payload = prettyPayload(e);
      const sections = [
        section("Summary", kv([
          ["Time", abs(e.time)], ["Kind", e.kind], ["Topic", e.topic], ["Pattern", e.pattern], ["Delivery", e.mode],
          ["Message ID", e.message_id], ["Subscribers", e.kind === "publish" || e.kind === "subscribe" || e.kind === "unsubscribe" ? String(e.subscribers) : ""],
          ["Latency", e.kind === "publish" || e.kind === "deliver" ? dur(e.duration_ms) : ""], ["Transaction", e.tx ? "yes (outbox or tx publish)" : ""],
          ["Trace ID", e.trace]])),
      ];
      if (e.error) sections.push(section("Error", el("pre", { class: "pre errstack" }, e.error)));
      if (payload) {
        sections.push(section("Payload",
          el("div", { class: "note" }, `${bytes(e.payload_size)}${e.truncated ? " · cut at " + bytes(65536) : ""}${e.payload_json ? "" : " · not JSON"}`),
          el("pre", { class: "pre" }, payload), el("div", {}, copyBtn(() => payload, "Copy payload"))));
      }
      const meta = Object.entries(e.meta || {}).sort(([a], [b]) => a.localeCompare(b));
      if (meta.length) sections.push(section("Metadata", kv(meta)));
      if (e.topic && e.kind !== "subscribe" && e.kind !== "unsubscribe") {
        sections.push(section("Replay", btn("Load into publish form", { icon: "refresh", onclick: () => {
          topicIn.value = e.topic;
          payloadIn.value = e.payload_json ? JSON.stringify(e.payload, null, 2) : "{}";
          metaRows.replaceChildren();
          for (const [k, v] of Object.entries(e.meta || {})) addMeta(k, v);
          form.hidden = false;
          formBtn.setAttribute("aria-expanded", "true");
          closeDrawer();
          topicIn.focus();
        } })));
      }
      openDrawer([pill(EVENT_LABEL[e.kind] || e.kind, e.error ? "err" : EVENT_TONE[e.kind], "pill--m"), el("span", { class: "mono truncate", title: topicOf(e) }, topicOf(e))],
        sections, () => { selectedId = null; if (tr) { tr.removeAttribute("aria-selected"); if (tr.isConnected) tr.focus(); } });
    };
    const rowFor = (e, flash) => {
      const tr = el("tr", { class: "clickable" + (flash ? " flash" : ""), tabindex: "0", dataset: { id: String(e.id) }, "aria-selected": e.id === selectedId ? "true" : null },
        el("td", { class: "c-fit c-dim", title: abs(e.time) }, clock(e.time)),
        el("td", {}, pill(EVENT_LABEL[e.kind] || e.kind, EVENT_TONE[e.kind], "pill--m")),
        el("td", { class: "c-flex c-mono", title: topicOf(e) }, topicOf(e)),
        el("td", { class: "c-fit c-dim hide-md" }, e.mode || "—"),
        el("td", { class: "c-fit c-dim hide-lg", title: e.message_id || "" }, (e.message_id || "").slice(0, 8)),
        el("td", { class: "c-fit c-r c-mono hide-md" }, e.kind === "deliver" || e.kind === "decode_error" ? "" : String(e.subscribers)),
        el("td", { class: "c-fit c-r c-mono" }, e.kind === "publish" || e.kind === "deliver" ? dur(e.duration_ms) : ""),
        el("td", { class: "c-fit" }, e.error ? el("span", { class: "pill pill--err pill--s", title: e.error }, "error") : null));
      tr.addEventListener("click", () => show(e, tr));
      tr.addEventListener("keydown", activate(() => show(e, tr)));
      return tr;
    };
    const countNote = el("span", { class: "note" });
    const draw = () => {
      refreshTopics();
      const rows = events.filter(matches).map((e) => rowFor(e, false));
      body.replaceChildren(...rows);
      if (!rows.length) {
        body.append(el("tr", {}, el("td", { colspan: 8 }, events.length
          ? empty("No events match the filter.")
          : empty("No events yet", "Publish with ", code("pubsub.Publish(ctx, a.PubSub(), topic, data)"), " or use Publish test event above."))));
      }
      countNote.textContent = `${events.length} kept of ${info.capacity} · newest first`;
      c.meta(`${info.provider} · ${events.length} events`);
    };

    const liveDot = el("span", { class: "pill", role: "status" });
    const drawLive = () => {
      liveDot.className = "pill pill--" + (paused ? "warn" : live ? "ok" : "err");
      liveDot.replaceChildren(el("span", { class: "statusdot" }), paused ? "Paused" : live ? "Live" : "Offline");
    };
    const pauseBtn = btn("Pause", { icon: "pause", onclick: async () => {
      paused = !paused;
      if (!paused) { pending = 0; try { info = await get("pubsub"); events = info.events || []; } catch { /* the stream keeps the list current */ } draw(); }
      drawPause(); drawLive();
    } });
    const drawPause = () => {
      pauseBtn.replaceChildren(icon(paused ? "play" : "pause"), paused ? "Resume" : "Pause", paused && pending ? pill(`${pending} new`, "acc") : null);
    };

    const stream = new EventSource("/api/pubsub/stream");
    c.cleanups.push(() => stream.close());
    stream.onopen = () => { live = true; drawLive(); };
    stream.onerror = () => { live = false; drawLive(); };
    stream.addEventListener("pubsub", (m) => {
      const e = parse(m);
      if (!e || events.some((x) => x.id === e.id)) return;
      if (paused) { pending++; drawPause(); return; }
      events.unshift(e);
      if (events.length > info.capacity) events.length = info.capacity;
      if (e.kind === "subscribe" || e.kind === "unsubscribe") refreshInfo();
      if (!matches(e)) { countNote.textContent = `${events.length} kept of ${info.capacity} · newest first`; return; }
      const first = body.firstElementChild;
      if (first && !first.dataset.id) body.replaceChildren();
      body.prepend(rowFor(e, true));
      while (body.children.length > info.capacity) body.lastElementChild.remove();
      countNote.textContent = `${events.length} kept of ${info.capacity} · newest first`;
      c.meta(`${info.provider} · ${events.length} events`);
    });
    stream.addEventListener("clear", () => { events = []; closeDrawer(); draw(); });

    const infoBar = el("div", { class: "pane__bar eventinfo" });
    const drawInfo = () => {
      const caps = info.capabilities || [];
      const subs = info.subscriptions || [];
      const total = subs.reduce((n, s) => n + s.count, 0);
      infoBar.replaceChildren(
        pill(info.provider || "pubsub", "acc", "pill--lg"),
        ...EVENT_CAPS.map((k) => el("span", { class: "pill" + (caps.includes(k) ? " pill--ok" : ""), title: caps.includes(k) ? k + " supported" : k + " not supported" }, k)),
        el("span", { class: "note" }, `${total} subscription${total === 1 ? "" : "s"}`),
        ...subs.slice(0, 8).map((s) => el("span", { class: "pill", title: `${s.count} subscriber${s.count === 1 ? "" : "s"}` },
          (s.pattern || s.topic) + (s.group ? " · group:" + s.group : "") + (s.count > 1 ? " ×" + s.count : ""))),
        subs.length > 8 ? el("span", { class: "note" }, `+${subs.length - 8} more`) : null);
    };
    const refreshInfo = debounce(async () => {
      try { const i = await get("pubsub"); if (c.dead) return; info = { ...info, ...i, events: undefined }; drawInfo(); refreshTopics(); } catch { /* the list stays as it was */ }
    }, 150);

    c.root.append(
      infoBar,
      el("div", { class: "pane__bar" },
        seg(EVENT_KINDS, kind, (v) => { kind = v; draw(); }),
        searchBox("Filter topic, ID, error", (v) => { q = v.toLowerCase(); draw(); }),
        liveDot, spacer(), countNote, formBtn, pauseBtn,
        confirmAction({
          label: "Clear", icon: "trash", prompt: () => `Clear ${events.length} events?`, confirmLabel: "Clear",
          onConfirm: async () => { await send("pubsub/clear"); events = []; closeDrawer(); draw(); },
        })),
      form, wrap);
    drawInfo();
    drawLive();
    draw();
  },
};

// ------------------------------------------------------------------- config

const SOURCE_TONE = { default: "", yaml: "info", credentials: "acc", dotenv: "warn", env: "ok", provider: "info" };
const sourceKind = (s) => (s ? s.split(":")[0] : "default");
VIEWS.config = {
  title: "Config",
  cls: "view--flush",
  async mount(c) {
    c.root.append(loadbar());
    const info = await get("config");
    if (c.dead) return;
    if (!info.configured) {
      c.meta("not configured");
      c.root.replaceChildren(el("div", { class: "stack" }, empty("No config report attached",
        "Load your settings with ", code("config.LoadWithReport[Config]()"), " and pass the report to ", code("fletch.WithConfigReport(report)"),
        " in ", code("fletch.New"), ". Secrets are masked before they leave the app.")));
      return;
    }
    const entries = info.entries || [];
    let q = "";
    const body = el("tbody");
    const sourceCell = (e) => {
      const kind = sourceKind(e.source);
      return el("td", { class: "c-fit" }, pill(kind, SOURCE_TONE[kind] || ""), e.source && e.source.includes(":") ? el("span", { class: "c-dim", style: "margin-left:6px" }, e.source.slice(kind.length + 1)) : null);
    };
    const valueCell = (e) => el("td", { class: "c-flex c-mono" },
      e.secret ? el("span", { class: "pill pill--warn", title: "secret value, masked" }, icon("lock", 12), e.value || "") : (e.value === "" ? el("span", { class: "c-dim" }, "(empty)") : e.value));
    const matches = (e) => !q || `${e.path} ${e.source || "default"} ${e.env_var || ""}`.toLowerCase().includes(q);
    const draw = () => {
      const rows = entries.filter(matches).map((e) => el("tr", {},
        el("td", { class: "c-mono c-fit" }, e.path),
        valueCell(e),
        sourceCell(e),
        el("td", { class: "c-mono c-fit c-dim hide-md" }, e.env_var || "")));
      body.replaceChildren(...rows);
      if (!rows.length) body.append(el("tr", {}, el("td", { colspan: 4 }, empty(entries.length ? "No entries match the filter." : "The config struct has no fields."))));
    };
    const files = info.loaded_files || [];
    c.meta(`${info.env || "unknown"} · ${entries.length} entries`);
    draw();
    c.root.replaceChildren(
      el("div", { class: "pane__bar" },
        pill(info.env || "unknown", "acc", "pill--lg"),
        searchBox("Filter path, source, env var", (v) => { q = v.toLowerCase(); draw(); }),
        spacer(), el("span", { class: "note" }, `${entries.length} entries · read-only`)),
      el("div", { class: "pane__bar" },
        el("span", { class: "note" }, files.length ? "Loaded files" : "No config files loaded"),
        ...files.map((f) => el("span", { class: "pill mono", title: f }, f))),
      el("div", { class: "tblwrap fill" }, el("table", { class: "tbl" },
        el("thead", {}, el("tr", {}, el("th", { class: "c-fit" }, "Path"), el("th", { class: "c-flex" }, "Value"), el("th", { class: "c-fit" }, "Source"), el("th", { class: "c-fit hide-md" }, "Env var"))),
        body)));
  },
};

// ------------------------------------------------------------------ storage

async function uploadObject(form) {
  if (!csrf) await request("panels");
  const go = () => request("storage/upload", { method: "POST", headers: { "X-Fletch-CSRF": csrf }, body: form });
  let res = await go();
  if (res.status === 403) { await request("panels"); res = await go(); }
  return readJSON(res);
}
const objectURL = (disk, key, raw) => "/api/storage/object?disk=" + enc(disk) + "&key=" + enc(key) + (raw ? "&raw=1" : "");

VIEWS.storage = {
  title: "Storage",
  cls: "view--flush",
  async mount(c) {
    c.root.append(loadbar());
    const info = await get("storage/disks");
    if (c.dead) return;
    const disks = info.disks || [];
    if (!disks.length) {
      c.root.replaceChildren(el("div", { class: "stack" }, empty("No storage disks", "Register disks with ", code("fletch.WithStorageManager"), ".")));
      return;
    }
    let disk = ls.get("fletch.devdash.storage.disk", info.default);
    if (!disks.some((d) => d.name === disk)) disk = info.default || disks[0].name;
    let prefix = "", cursor = "", selected = "", listing = { prefixes: [], objects: [], next_cursor: "" };
    const diskInfo = () => disks.find((d) => d.name === disk);
    const body = el("tbody");
    const crumbs = el("div", { class: "crumbs", role: "navigation", "aria-label": "Prefix" });
    const moreHost = el("div", { class: "pane__bar" });
    const uploadHost = el("div", { class: "pane__bar", hidden: true });

    const drawCrumbs = () => {
      const parts = prefix.split("/").filter(Boolean);
      const out = [el("button", { type: "button", class: "crumb mono", onclick: () => go("") }, disk + ":")];
      let acc = "";
      parts.forEach((p) => {
        acc += p + "/";
        const target = acc;
        out.push(el("span", { class: "c-dim" }, "/"), el("button", { type: "button", class: "crumb mono", onclick: () => go(target) }, p));
      });
      crumbs.replaceChildren(...out);
    };
    const drawRows = () => {
      const rows = [];
      for (const p of listing.prefixes) {
        const folder = el("tr", { class: "clickable", tabindex: "0", onclick: () => go(p) },
          el("td", { class: "c-mono c-flex" }, icon("chevron-right", 12), " ", p.slice(prefix.length)),
          el("td", { class: "c-dim c-r c-fit" }, "—"), el("td", { class: "c-dim c-fit hide-md" }, "folder"), el("td", { class: "c-dim c-fit hide-md" }, ""));
        folder.addEventListener("keydown", activate(() => go(p)));
        rows.push(folder);
      }
      for (const o of listing.objects) {
        const tr = el("tr", { class: "clickable", tabindex: "0", dataset: { key: o.key }, "aria-selected": String(o.key === selected), onclick: () => inspect(o.key) },
          el("td", { class: "c-mono c-flex", title: o.key }, o.key.slice(prefix.length)),
          el("td", { class: "c-mono c-r c-fit tnum" }, bytes(o.size)),
          el("td", { class: "c-mono c-dim c-fit hide-md" }, o.content_type || ""),
          el("td", { class: "c-dim c-fit hide-md", title: abs(o.mod_time) }, rel(o.mod_time)));
        tr.addEventListener("keydown", activate(() => inspect(o.key)));
        rows.push(tr);
      }
      body.replaceChildren(...rows);
      if (!rows.length) body.append(el("tr", {}, el("td", { colspan: 4 }, empty(prefix ? "Nothing under this prefix." : "This disk is empty."))));
      moreHost.hidden = !listing.next_cursor;
      moreHost.replaceChildren(btn("Load more", { onclick: () => load(true) }));
      c.meta(`${disk} · ${listing.prefixes.length} folders · ${listing.objects.length} objects${listing.next_cursor ? "+" : ""}`);
    };
    async function load(more) {
      const q = "storage/objects?disk=" + enc(disk) + "&prefix=" + enc(prefix) + (more ? "&cursor=" + enc(listing.next_cursor) : "");
      try {
        const r = await get(q);
        if (c.dead) return;
        listing = more ? { ...r, prefixes: [...listing.prefixes, ...r.prefixes], objects: [...listing.objects, ...r.objects] } : r;
        drawCrumbs();
        drawRows();
      } catch (e) {
        if (c.dead) return;
        body.replaceChildren(el("tr", {}, el("td", { colspan: 4 }, errorBanner(e, () => load(false)))));
        moreHost.hidden = true;
      }
    }
    function go(p) { prefix = p; selected = ""; closeDrawer(); load(false); }

    async function inspect(key) {
      selected = key;
      drawRows();
      const host = el("div", { class: "stack", style: "padding:0" }, loadbar());
      openDrawer(el("span", { class: "mono truncate", title: key }, key), host, () => {
        selected = "";
        drawRows();
        const row = [...body.children].find((x) => x.dataset && x.dataset.key === key);
        if (row) row.focus();
      });
      try {
        const r = await get(objectURL(disk, key).slice(5));
        if (c.dead || selected !== key) return;
        const m = r.meta;
        let preview = null;
        if (r.preview_kind === "image") preview = el("img", { class: "objimg", src: objectURL(disk, key, true), alt: key });
        else if (r.preview_kind === "image_too_large") preview = el("span", { class: "note" }, "Image over 2 MiB: not previewed. Use Download.");
        else if (r.preview_kind === "text") preview = el("div", { class: "section" }, el("pre", { class: "pre objpre" }, r.preview), r.preview_truncated ? el("span", { class: "note" }, "Preview cut at 64 KiB.") : null);
        else preview = el("span", { class: "note" }, "No preview for this content type.");
        const ttl = el("input", { class: "input input--mono", type: "number", min: "1", max: "604800", value: "900", "aria-label": "TTL in seconds", style: "width:90px" });
        const out = el("input", { class: "input input--mono", readonly: true, "aria-label": "Signed URL", placeholder: "signed URL appears here", style: "flex:1" });
        const sign = btn("Sign", {
          icon: "lock", onclick: async () => {
            try {
              const s = await send("storage/sign", { disk, key, ttl_seconds: Number(ttl.value) || 900 });
              out.value = s.url;
            } catch (e) { out.value = ""; toast(e.message); }
          },
        });
        const dl = el("a", { class: "btn", href: objectURL(disk, key, true), download: key.split("/").pop(), rel: "noopener" }, icon("external"), "Download");
        host.replaceChildren(
          kv([["Disk", disk], ["Key", el("span", { class: "mono" }, m.key)], ["Size", m.size < 1024 ? `${num(m.size)} B` : `${bytes(m.size)} (${num(m.size)} B)`], ["Type", m.content_type],
            ["Modified", abs(m.mod_time)], ["ETag", el("span", { class: "mono" }, m.etag)], ["SHA-256", el("span", { class: "mono" }, m.sha256)],
            ["Cache-Control", m.cache_control], ["Visibility", m.visibility],
            ["Metadata", m.metadata && Object.keys(m.metadata).length ? JSON.stringify(m.metadata) : ""]]),
          section("Preview", preview),
          section("Signed URL", el("div", { class: "pane__bar", style: "padding:0;border:0" }, ttl, el("span", { class: "note" }, "seconds"), sign),
            el("div", { class: "pane__bar", style: "padding:0;border:0" }, out, copyBtn(() => out.value, "Copy signed URL")),
            diskInfo().can_sign ? null : el("span", { class: "note" }, "This disk cannot sign URLs.")),
          el("div", { class: "rowacts", style: "justify-content:flex-start" }, dl,
            confirmAction({
              label: "Delete", icon: "trash", prompt: () => `Delete ${key}?`, confirmLabel: "Delete",
              onConfirm: async () => {
                await send("storage/object?disk=" + enc(disk) + "&key=" + enc(key), undefined, "DELETE");
                closeDrawer();
                await load(false);
              },
            })));
      } catch (e) {
        if (!c.dead) host.replaceChildren(errorBanner(e, () => inspect(key)));
      }
    }

    const buildUpload = () => {
      const file = el("input", { type: "file", "aria-label": "File" });
      const key = el("input", { class: "input input--mono", placeholder: "key", "aria-label": "Object key", style: "flex:1;min-width:160px" });
      const vis = el("select", { class: "select", "aria-label": "Visibility" }, el("option", { value: "" }, "visibility: default"), el("option", { value: "public" }, "public"), el("option", { value: "private" }, "private"));
      file.addEventListener("change", () => { if (file.files[0] && !key.value) key.value = prefix + file.files[0].name; });
      const go2 = btn("Upload", {
        cls: "btn--primary", icon: "play", onclick: async () => {
          if (!file.files[0] || !key.value) { toast("Choose a file and a key."); return; }
          const f = new FormData();
          f.append("disk", disk);
          f.append("key", key.value);
          if (vis.value) f.append("visibility", vis.value);
          f.append("file", file.files[0]);
          go2.disabled = true;
          try {
            await uploadObject(f);
            toast("Uploaded " + key.value, "ok");
            file.value = ""; key.value = "";
            await load(false);
          } catch (e) { toast(e.message); }
          go2.disabled = false;
        },
      });
      uploadHost.replaceChildren(file, key, vis, go2, el("span", { class: "note" }, "up to 20 MiB"));
    };

    const diskSel = el("select", { class: "select", "aria-label": "Disk" }, disks.map((d) =>
      el("option", { value: d.name, selected: d.name === disk }, d.name + (d.default ? " (default)" : ""))));
    const diskPills = el("span", { class: "pane__pills" });
    const drawDisk = () => {
      const d = diskInfo();
      diskPills.replaceChildren(pill(d.provider, "acc"), ...d.capabilities.map((x) => pill(x, "")));
    };
    diskSel.addEventListener("change", () => { disk = diskSel.value; ls.set("fletch.devdash.storage.disk", disk); drawDisk(); go(""); });
    drawDisk();
    buildUpload();
    c.tools(btn("Upload", { icon: "play", onclick: () => { uploadHost.hidden = !uploadHost.hidden; } }), iconBtn("refresh", "Refresh", () => load(false)));
    c.root.replaceChildren(
      el("div", { class: "pane__bar" }, diskSel, crumbs, spacer(), diskPills),
      uploadHost,
      el("div", { class: "tblwrap fill" }, el("table", { class: "tbl" },
        el("thead", {}, el("tr", {}, el("th", { class: "c-flex" }, "Key"), el("th", { class: "c-fit c-r" }, "Size"), el("th", { class: "c-fit hide-md" }, "Type"), el("th", { class: "c-fit hide-md" }, "Modified"))),
        body)),
      moreHost);
    await load(false);
  },
};

// -------------------------------------------------------------------- dumps

VIEWS.dumps = {
  title: "Dumps",
  cls: "view--flush",
  async mount(c) {
    let q = "", collapsed = false;
    const hidden = new Set();
    const feed = el("div", { class: "dumps" });
    const text = (d) => `${d.file}:${d.line} ${d.function || ""} ${(d.values || []).map((v) => v.type + " " + v.text).join(" ")}`.toLowerCase();
    const plain = (d) => (d.values || []).map((v) => (v.json !== undefined ? JSON.stringify(v.json, null, 2) : v.text)).join("\n");
    const cardFor = (d, flash) => {
      const where = `${d.file}:${d.line}`;
      const card = el("div", { class: "card dump" + (flash ? " flash" : "") },
        el("div", { class: "dump__head" },
          el("button", { type: "button", class: "pill dump__file", title: `${where}\nClick to copy`, onclick: () => copyText(where) }, `${baseName(d.file)}:${d.line}`),
          el("span", { class: "mono faint", style: "font-size:11px", title: abs(d.time) }, `${clock(d.time)} · ${rel(d.time)}`),
          d.request_id ? pill(d.request_id, "", "") : null,
          spacer(), copyBtn(() => plain(d), "Copy value"),
          iconBtn("x", "Hide dump", () => { hidden.add(d.id); card.remove(); })),
        el("div", { class: "dump__body" }, (d.values || []).map((v) =>
          el("div", { class: "dump__val" },
            el("div", { class: "ty dump__ty" }, v.type),
            v.json !== undefined ? tree(v.json, collapsed ? 0 : 2) : el("pre", { class: "pre", style: "padding:0;background:none" }, v.text)))));
      return card;
    };
    const draw = () => {
      const items = store.dumps.filter((d) => !hidden.has(d.id) && (!q || text(d).includes(q)));
      feed.replaceChildren(...items.map((d) => cardFor(d, false)));
      if (!items.length) {
        feed.append(store.dumps.length ? empty("No dumps match the filter.")
          : empty("No dumps yet", "Call ", code("fletch.Dump(value)"), " in a handler. It does nothing outside dev mode."));
      }
    };
    c.on("dump", (d) => {
      if (hidden.has(d.id) || (q && !text(d).includes(q))) return;
      if (!feed.querySelector(".dump")) feed.replaceChildren();
      feed.prepend(cardFor(d, true));
    });
    c.on("reset", draw);
    const toggle = btn("Collapse all", { onclick: () => { collapsed = !collapsed; toggle.textContent = collapsed ? "Expand all" : "Collapse all"; draw(); } });
    c.meta(`${store.dumps.length} captured`);
    c.root.append(
      el("div", { class: "pane__bar" },
        searchBox("Search dumps", (v) => { q = v.toLowerCase(); draw(); }),
        spacer(), toggle,
        confirmAction({
          label: "Clear dumps", icon: "trash", prompt: () => `Clear ${store.dumps.length} dumps?`, confirmLabel: "Clear",
          onConfirm: async () => { await send("dumps/clear"); store.dumps = []; hidden.clear(); draw(); updateBadges(); },
        })),
      el("div", { class: "fill" }, feed));
    draw();
  },
};

// ----------------------------------------------------------------- database

const dbMem = new Map();
function simpleTable(heads, rows) {
  return el("div", { class: "tblwrap" }, el("table", { class: "tbl" },
    el("thead", {}, el("tr", {}, heads.map((h) => el("th", { class: "c-fit" }, h)))),
    el("tbody", {}, rows.map((r) => el("tr", {}, r.map((v) => el("td", { class: "c-mono" }, v)))))));
}
const isMac = /Mac|iPhone|iPad/.test(navigator.platform || "");
const runKey = isMac ? "⌘ ⏎" : "Ctrl ⏎";

VIEWS.database = {
  title: "Database",
  cls: "view--split",
  async mount(c) {
    c.root.append(loadbar());
    let info;
    try { info = await get("database"); } catch (e) {
      if (c.dead) return;
      c.root.className = "view";
      c.root.replaceChildren(e.status === 404
        ? empty("The app has no database", "Configure one with ", code("fletch.WithDB"), ".")
        : errorBanner(e, () => mount("database", c.sub)));
      return;
    }
    if (c.dead) return;
    let filter = "", seq = 0, current = "";
    const list = el("div", { class: "subrail__list" });
    const pane = el("div", { class: "pane" });
    const pendingCount = () => (info.migrations || []).filter((m) => m.state === "pending").length;
    // Subs are decoded names (route() decodes the hash once); go encodes them.
    const go = (sub) => { location.hash = "#database/" + sub.split("/").map(enc).join("/"); };
    const back = () => iconBtn("arrow-left", "Back to tables", () => { location.hash = "#database"; }, "btn--ghost backbtn");
    const updateMeta = () => { c.meta(`${info.dialect} · ${info.tables.length} tables`); badges.database = info.tables.length; updateBadges(); };

    const drawRail = () => {
      const pend = pendingCount();
      const item = (sub, ic, label, suffix) => el("button", {
        type: "button", class: "subitem", "aria-current": String(current === sub), onclick: () => go(sub),
      }, ic ? icon(ic, 14) : null, el("span", { class: "subitem__n" }, label), suffix ? el("span", { class: "subitem__c" }, suffix) : null);
      const tables = info.tables.filter((t) => !filter || t.name.toLowerCase().includes(filter));
      list.replaceChildren(
        item("sql", "sql", "SQL runner"),
        item("migrations", "migrations", "Migrations", pend ? `${pend} pending` : ""),
        el("div", { class: "subrail__group" }, "Tables"),
        ...tables.map((t) => item("table/" + t.name, null, t.name, t.rows == null ? "?" : num(t.rows))),
        tables.length ? null : el("div", { class: "note", style: "padding:8px" }, "No tables match."));
    };
    const refreshInfo = async () => {
      try { info = await get("database"); } catch { return; }
      if (c.dead) return;
      updateMeta();
      drawRail();
    };

    // ---- table: data and schema
    const showTable = (name) => {
      const token = ++seq;
      const st = dbMem.get(name) || { page: 1, limit: 50, sort: "", dir: "asc", filter: "", tab: "data" };
      dbMem.set(name, st);
      const barSlot = el("div", {});
      const bodySlot = el("div", { class: "pane__body" });
      const tabBtns = {};
      const tabs = el("div", { class: "tabs", role: "tablist" }, back(), el("span", { class: "tabs__name" }, name),
        ...[["data", "Data"], ["schema", "Schema"]].map(([k, label]) =>
          (tabBtns[k] = el("button", { type: "button", class: "tab", role: "tab", onclick: () => setTab(k) }, label))));
      pane.replaceChildren(tabs, barSlot, bodySlot);
      wireTabs(tabs, bodySlot);
      const setTab = (k) => {
        st.tab = k;
        for (const [key, b] of Object.entries(tabBtns)) b.setAttribute("aria-selected", String(key === k));
        if (k === "data") renderData(); else renderSchema();
      };
      const renderData = () => {
        const range = pill("", "");
        const prev = iconBtn("chevron-right", "Previous page", () => { st.page--; load(); }, "btn--ghost");
        prev.firstChild.style.transform = "rotate(180deg)";
        const next = iconBtn("chevron-right", "Next page", () => { st.page++; load(); }, "btn--ghost");
        const lim = el("select", { class: "select", "aria-label": "Rows per page", onchange: (e) => { st.limit = Number(e.target.value); st.page = 1; load(); } },
          [25, 50, 100, 200].map((n) => el("option", { value: n, selected: n === st.limit }, `${n} rows`)));
        barSlot.replaceChildren(el("div", { class: "pane__bar" },
          searchBox("Filter rows", debounce((v) => { st.filter = v; st.page = 1; load(); }, 300), st.filter),
          spacer(), range, el("span", { class: "pager" }, prev, next), lim,
          iconBtn("refresh", "Refresh rows", () => load(), "btn--ghost")));
        const onSort = (col) => {
          if (st.sort === col) st.dir = st.dir === "asc" ? "desc" : "asc"; else { st.sort = col; st.dir = "asc"; }
          st.page = 1;
          load();
        };
        const load = async () => {
          const qs = `page=${st.page}&limit=${st.limit}` + (st.sort ? `&sort=${enc(st.sort)}&dir=${st.dir}` : "") + (st.filter ? `&filter=${enc(st.filter)}` : "");
          let d;
          try { d = await get(`database/tables/${enc(name)}?${qs}`); } catch (e) {
            if (token !== seq || st.tab !== "data") return;
            bodySlot.replaceChildren(errorBanner(e, load));
            return;
          }
          if (token !== seq || st.tab !== "data") return;
          st.page = d.page;
          const from = d.total ? (d.page - 1) * d.limit + 1 : 0;
          const to = Math.min(d.page * d.limit, d.total);
          range.textContent = `${num(from)}–${num(to)} of ${num(d.total)}`;
          prev.disabled = d.page <= 1;
          next.disabled = to >= d.total;
          bodySlot.replaceChildren(d.rows.length
            ? gridTable(d.row_columns.map((n) => ({ name: n })), d.rows, { sort: st.sort, dir: st.dir, onSort })
            : empty(st.filter ? "No rows match the filter." : "This table is empty."));
        };
        bodySlot.replaceChildren(loadbar());
        load();
      };
      const renderSchema = async () => {
        barSlot.replaceChildren();
        bodySlot.replaceChildren(loadbar());
        let d;
        try { d = await get(`database/tables/${enc(name)}?page=1&limit=1`); } catch (e) {
          if (token === seq) bodySlot.replaceChildren(errorBanner(e, renderSchema));
          return;
        }
        if (token !== seq || st.tab !== "schema") return;
        const cols = simpleTable(["Name", "Type", "Null", "Default", "Key"], (d.columns || []).map((col) => [
          col.name, col.type || "", col.nullable ? "yes" : "no", col.default == null ? el("span", { class: "nl" }, "NULL") : String(col.default), col.pk ? pill("PK") : "",
        ]));
        const idx = (d.indexes || []).length
          ? simpleTable(["Name", "Columns", "Unique"], d.indexes.map((i) => [i.name, i.columns ? i.columns.join(", ") : (i.definition || ""), i.unique ? pill("UNIQUE") : ""]))
          : el("p", { class: "note" }, "No indexes.");
        bodySlot.replaceChildren(el("div", { class: "stack" }, section("Columns", cols), section("Indexes", idx)));
      };
      setTab(st.tab);
    };

    // ---- SQL runner
    const showSQL = () => {
      ++seq;
      const ta = el("textarea", { class: "textarea", spellcheck: "false", "aria-label": "SQL", placeholder: "SELECT * FROM users LIMIT 10", rows: "5" });
      ta.value = ls.get(K.sql, "");
      const resultBar = el("div", { class: "resultbar" });
      const histBox = el("div", { class: "hist", hidden: true });
      const out = el("div", { class: "pane__body" });
      let history = [], lastText = "";
      const runBtn = btn("Run query", { icon: "play", cls: "btn--primary", onclick: () => run() });
      const histBtn = btn("Recent", { icon: "clock", onclick: () => { histBox.hidden = !histBox.hidden; } });
      const drawHist = () => {
        histBtn.replaceChildren(icon("clock"), `Recent (${history.length})`);
        histBox.replaceChildren(...history.map((h) => el("button", { type: "button", class: h.error ? "bad" : "", title: h.sql, onclick: () => { ta.value = h.sql; ls.set(K.sql, h.sql); ta.focus(); } },
          el("span", { class: "q" }, h.sql.replace(/\s+/g, " ")),
          el("span", { class: "m" }, `${h.error ? "error" : h.rows_affected != null ? h.rows_affected + " affected" : num(h.rows) + " rows"} · ${dur(h.duration_ms)}`))));
        if (!history.length) histBox.replaceChildren(el("div", { class: "note", style: "padding:8px" }, "No queries yet."));
      };
      const loadHist = async () => { try { history = (await get("database/history")).entries || []; } catch { history = []; } if (!c.dead) drawHist(); };
      const show = (r, errMsg) => {
        resultBar.replaceChildren();
        if (errMsg) {
          resultBar.append(pill("error", "err"), r && r.duration_ms != null ? pill(dur(r.duration_ms)) : null);
          out.replaceChildren(el("div", { class: "stack" }, banner("err", el("pre", { class: "mono", style: "margin:0;white-space:pre-wrap" }, errMsg))));
          lastText = errMsg;
        } else if (r.columns && r.columns.length) {
          resultBar.append(pill(`${num(r.rows.length)} ${r.rows.length === 1 ? "row" : "rows"}`, "ok"), pill(dur(r.duration_ms)), r.truncated ? pill("truncated at 1,000 rows", "warn") : null);
          out.replaceChildren(r.rows.length ? gridTable(r.columns, r.rows) : empty("No rows returned."));
          lastText = [r.columns.join("\t"), ...r.rows.map((row) => row.map((v) => (v === null ? "NULL" : typeof v === "object" ? JSON.stringify(v) : v)).join("\t"))].join("\n");
        } else {
          resultBar.append(pill(`${num(r.rows_affected ?? 0)} rows affected`, "ok"), pill(dur(r.duration_ms)));
          out.replaceChildren(el("div", { class: "stack" }, banner("", "Statement ran.")));
          lastText = `${r.rows_affected ?? 0} rows affected`;
        }
        resultBar.append(spacer(), histBtn, copyBtn(() => lastText, "Copy result"));
      };
      const run = async () => {
        const sql = ta.value.trim();
        if (!sql) return;
        runBtn.disabled = true;
        out.replaceChildren(loadbar());
        try {
          const r = await send("database/query", { sql });
          if (c.dead) return;
          show(r);
          if (r.rows_affected != null) refreshInfo();
        } catch (e) {
          if (c.dead) return;
          show(e.body, e.message);
        } finally { runBtn.disabled = false; }
        loadHist();
      };
      ta.addEventListener("input", () => ls.set(K.sql, ta.value));
      ta.addEventListener("keydown", (e) => {
        if ((e.metaKey || e.ctrlKey) && e.key === "Enter") { e.preventDefault(); run(); }
        else if (e.key === "Escape") ta.blur();
      });
      resultBar.append(el("span", { class: "note" }, "Run a statement to see its result."), spacer(), histBtn);
      pane.replaceChildren(
        el("div", { class: "pane__bar" }, back(), el("strong", {}, "SQL runner"),
          el("span", { class: "note" }, "runs on the dev database · writes apply · first 1,000 rows"),
          spacer(), el("span", { class: "kbd" }, runKey), runBtn),
        el("div", { class: "queryblock" }, ta, resultBar, histBox),
        out);
      drawHist();
      loadHist();
    };

    // ---- migrations
    const showMigrations = (output) => {
      ++seq;
      const ms = info.migrations || [];
      const pend = pendingCount();
      const dir = info.migrations_dir || "db/migrations";
      const body = el("div", { class: "pane__body" });
      const term = el("div", { class: "termwrap", style: "height:180px;margin:12px" }, el("div", { class: "term", role: "log" }));
      const termEl = term.firstChild;
      if (output) termEl.append(output); else term.hidden = true;
      let head;
      if (info.migrations_error) {
        head = banner("err", el("span", { class: "mono" }, info.migrations_error));
      } else if (!info.migrations_present) {
        head = banner("", `No migrations directory at ${dir}.`);
      } else if (!pend) {
        head = banner("", `All ${ms.length} migrations applied.`);
      } else {
        const host = el("span", { style: "display:inline-flex;gap:8px;align-items:center;margin-left:12px" });
        const runIt = async () => {
          host.replaceChildren(el("span", { class: "note" }, "Running…"));
          let r;
          try { r = await send("database/migrate"); } catch (e) { r = e.body || { error: e.message }; if (!r.error) r.error = e.message; }
          if (c.dead) return;
          const lines = (r.applied || []).map((v) => `applied ${v}\n`);
          if (r.error) lines.push(`error: ${r.error}\n`);
          if (r.duration_ms != null) lines.push(`${dur(r.duration_ms)}\n`);
          const frag = document.createDocumentFragment();
          frag.append(el("span", { class: r.error ? "e" : "o" }, lines.join("")));
          await refreshInfo();
          showMigrations(frag);
        };
        const ask = () => host.replaceChildren(el("span", {}, `Run ${pend} pending ${pend === 1 ? "migration" : "migrations"}?`), btn("Cancel", { onclick: reset }), btn("Run", { cls: "btn--primary", onclick: runIt }));
        const reset = () => host.replaceChildren(btn("Run migrations", { cls: "btn--primary", onclick: ask }));
        reset();
        host._reset = reset;
        host.classList.add("confirm");
        head = banner("warn", `${pend} ${pend === 1 ? "migration" : "migrations"} pending. They run in order from ${dir}.`, host);
      }
      body.append(el("div", { class: "stack" }, head),
        ms.length ? el("div", { class: "stack", style: "padding-top:0" }, simpleTable(["Version", "Status"], ms.map((m) => [m.version, pill(m.state, m.state === "applied" ? "ok" : "warn")]))) : null, term);
      pane.replaceChildren(
        el("div", { class: "pane__bar" }, back(), el("strong", {}, "Migrations"), el("span", { class: "note" }, dir), spacer(),
          iconBtn("refresh", "Refresh migrations", async () => { await refreshInfo(); showMigrations(); }, "btn--ghost")),
        el("div", {}), body);
    };

    const select = (sub) => {
      if (sub) c.root.dataset.detail = "open"; else c.root.removeAttribute("data-detail");
      const first = info.tables.find((t) => !/^(quiver_|fletch_)/.test(t.name)) || info.tables[0];
      current = sub || (first ? "table/" + first.name : "sql");
      drawRail();
      if (current === "sql") showSQL();
      else if (current === "migrations") showMigrations();
      else showTable(current.slice(6));
    };
    c.onSub = select;
    updateMeta();
    c.root.replaceChildren(
      el("div", { class: "subrail" },
        el("div", { class: "subrail__head" }, searchBox("Filter tables", (v) => { filter = v.toLowerCase(); drawRail(); })),
        list),
      pane);
    select(c.sub);
  },
};

// ----------------------------------------------------------------- commands

let cmdSel = "";
let cmdRunning = null;
function splitArgs(s) {
  const out = [];
  for (const m of s.matchAll(/"([^"]*)"|'([^']*)'|(\S+)/g)) out.push(m[1] ?? m[2] ?? m[3]);
  return out;
}
async function postStream(path, body, signal) {
  if (!csrf) await request("panels");
  const go = () => request(path, { method: "POST", headers: { "X-Fletch-CSRF": csrf, "Content-Type": "application/json" }, body: JSON.stringify(body), signal });
  let res = await go();
  if (res.status === 403) {
    const j = await res.clone().json().catch(() => null);
    if (j && j.code === "csrf") { await request("panels"); res = await go(); }
  }
  if (!res.ok) await readJSON(res);
  return res;
}
const NUMERIC = new Set(["int", "int64", "uint", "uint64", "float64"]);

VIEWS.commands = {
  title: "Commands",
  cls: "view--split view--cmd",
  async mount(c) {
    c.root.append(loadbar());
    const cmds = await get("commands");
    if (c.dead) return;
    c.meta(`${cmds.length} registered`);
    c.cleanups.push(() => { if (cmdRunning) cmdRunning.abort(); });
    const list = el("div", { class: "cmdlist" });
    const pane = el("div", { class: "pane pane--cmd" });
    const daemon = (m) => m.runnable === false;
    const drawList = () => list.replaceChildren(...cmds.map((m) => el("button", {
      type: "button", class: "cmditem", "aria-current": String(m.name === cmdSel), dataset: { daemon: String(daemon(m)) },
      onclick: () => {
        if (cmdRunning && m.name !== cmdSel) { toast("A command is still running. Cancel it first.", "warn"); return; }
        cmdSel = m.name; c.root.dataset.detail = "open"; drawList(); showCmd(m);
      },
    },
    el("span", { class: "cmditem__top" }, m.name, m.builtin ? pill("built-in") : null, m.hidden ? pill("hidden") : null, daemon(m) ? pill("daemon", "warn") : null),
    el("span", { class: "cmditem__sum" }, m.summary || m.usage || ""))));

    const showCmd = (m) => {
      const flags = m.flags || [];
      const getters = new Map();
      const idp = "f-" + m.name + "-";
      const term = el("div", { class: "term", role: "log", "aria-live": "off" });
      const chip = el("button", { type: "button", class: "chip", hidden: true, onclick: () => { term.scrollTop = term.scrollHeight; } }, "Jump to latest");
      let atBottom = true;
      term.addEventListener("scroll", () => { atBottom = term.scrollHeight - term.scrollTop - term.clientHeight < 24; if (atBottom) chip.hidden = true; });
      const status = el("span", {});
      const runBtn = btn("Run command", { icon: "play", cls: "btn--primary", disabled: daemon(m), onclick: () => (cmdRunning ? cmdRunning.abort() : run()) });
      const out = (t, cls) => {
        term.append(cls ? el("span", { class: cls }, t) : document.createTextNode(t));
        if (atBottom) term.scrollTop = term.scrollHeight; else chip.hidden = false;
      };
      let form;
      const argsInput = el("input", { class: "input input--mono", id: idp + "args", placeholder: "positional arguments", style: "width:min(100%,360px)" });
      if (daemon(m)) {
        form = el("div", { class: "stack", style: "border-bottom:1px solid var(--line)" },
          banner("warn", `${m.name} runs the app; start it from your terminal.`, m.reason ? el("div", { class: "note" }, m.reason) : null));
      } else {
        const rows = [];
        for (const f of flags) {
          const id = idp + f.name;
          let control;
          const def = f.default ?? "";
          if (f.type === "bool") {
            const init = def === "true";
            control = el("button", { type: "button", class: "switch", role: "switch", id, "aria-checked": String(init), onclick: (e) => e.currentTarget.setAttribute("aria-checked", String(e.currentTarget.getAttribute("aria-checked") !== "true")) });
            getters.set(f.name, () => { const v = control.getAttribute("aria-checked") === "true"; return v === init ? undefined : v; });
          } else if (NUMERIC.has(f.type)) {
            control = el("input", { class: "input", type: "number", id, placeholder: def, step: f.type === "float64" ? "any" : "1", style: "width:120px" });
            getters.set(f.name, () => (control.value === "" ? undefined : control.value));
          } else {
            control = el("input", { class: "input input--mono", id, placeholder: def || (f.type === "duration" ? "1m30s" : ""), style: "width:min(100%,260px)", spellcheck: "false" });
            getters.set(f.name, () => (control.value === "" ? undefined : control.value));
          }
          rows.push(el("label", { for: id }, "--" + f.name), el("div", { class: "flagform__c" }, control, f.usage ? el("span", { class: "help" }, f.usage) : null));
        }
        rows.push(el("label", { for: idp + "args" }, "Args"), el("div", { class: "flagform__c" }, argsInput));
        form = el("div", { class: "flagform" }, rows);
      }
      const run = async () => {
        const flagVals = {};
        for (const [n, g] of getters) { const v = g(); if (v !== undefined) flagVals[n] = v; }
        const args = splitArgs(argsInput.value);
        const ac = new AbortController();
        cmdRunning = ac;
        runBtn.replaceChildren(icon("x"), "Cancel");
        runBtn.classList.remove("btn--primary");
        runBtn.classList.add("btn--danger");
        status.replaceChildren(pill("running…", "acc"));
        term.replaceChildren();
        atBottom = true; chip.hidden = true;
        let done = false;
        const handle = (block) => {
          let ev = "message";
          const data = [];
          for (const line of block.split("\n")) {
            if (line.startsWith("event:")) ev = line.slice(6).trim();
            else if (line.startsWith("data:")) data.push(line.slice(5).replace(/^ /, ""));
          }
          let d = {};
          try { d = JSON.parse(data.join("\n") || "{}"); } catch { d = {}; }
          if (ev === "start") out(`$ ${(d.argv || [m.name]).join(" ")}\n`, "d");
          else if (ev === "stdout") out(d.text || "");
          else if (ev === "stderr") out(d.text || "", "e");
          else if (ev === "done") {
            done = true;
            status.replaceChildren(pill(`exit ${d.exit_code} · ${dur(d.duration_ms)}`, d.exit_code === 0 ? "ok" : "err"));
          }
        };
        try {
          const res = await postStream("commands/run", { command: m.name, args, flags: flagVals }, ac.signal);
          const reader = res.body.getReader();
          const dec = new TextDecoder();
          let buf = "";
          for (;;) {
            const { value, done: end } = await reader.read();
            if (end) break;
            buf += dec.decode(value, { stream: true }).replace(/\r\n/g, "\n");
            let i;
            while ((i = buf.indexOf("\n\n")) >= 0) { handle(buf.slice(0, i)); buf = buf.slice(i + 2); }
          }
          if (buf.trim()) handle(buf);
          if (!done) status.replaceChildren(pill("stream ended", "warn"));
        } catch (e) {
          if (e.name === "AbortError") { out("\n^C cancelled\n", "w"); status.replaceChildren(pill("cancelled", "warn")); }
          else { out(e.message + "\n", "e"); status.replaceChildren(pill("failed", "err")); }
        } finally {
          cmdRunning = null;
          runBtn.replaceChildren(icon("play"), "Run command");
          runBtn.classList.add("btn--primary");
          runBtn.classList.remove("btn--danger");
        }
      };
      cmdRunning = null;
      pane.onkeydown = (e) => { if ((e.metaKey || e.ctrlKey) && e.key === "Enter" && !daemon(m) && !cmdRunning) { e.preventDefault(); run(); } };
      pane.replaceChildren(
        el("div", { class: "pane__bar" },
          iconBtn("arrow-left", "Back to commands", () => { c.root.removeAttribute("data-detail"); }, "btn--ghost backbtn"),
          el("span", { class: "usage", title: m.usage }, m.usage || m.name), spacer(), status, runBtn),
        form,
        el("div", { class: "termwrap" }, term, copyBtn(() => term.textContent, "Copy output"), chip));
    };

    c.root.replaceChildren(
      el("div", { class: "subrail" },
        el("div", { class: "subrail__head" }, el("span", { class: "note" }, `${cmds.length} commands · Run in the dev process`)),
        list),
      pane);
    if (!cmds.length) { c.root.className = "view"; c.root.replaceChildren(empty("No commands registered", "Add one with ", code("a.Command(...)"), ".")); return; }
    if (!cmds.some((m) => m.name === cmdSel)) cmdSel = (cmds.find((m) => !daemon(m)) || cmds[0]).name;
    drawList();
    showCmd(cmds.find((m) => m.name === cmdSel));
  },
};

// --------------------------------------------------------------------- jobs

let jobsTab = "";
// purgePrompt describes exactly what POST /api/jobs/purge deletes: every job
// in state (of kind, when set), whatever the search box hides. listed is the
// dashboard's capped list for state, total that state's full count.
function purgePrompt(state, kind, listed, total, searching, queue) {
  const scoped = kind || queue;
  const n = scoped ? listed.filter((j) => !kind || j.kind === kind).length : total;
  const more = scoped && listed.length < total ? "+" : "";
  const where = (queue ? ` in queue ${queue}` : "");
  const what = scoped ? `${num(n)}${more} ${state} ${kind ? kind + " " : ""}job${n === 1 && !more ? "" : "s"}${where}` : n === 1 ? `the 1 ${state} job` : `all ${num(n)} ${state} jobs`;
  return { count: n, text: `Purge ${what}?${searching ? " The search filter does not limit it." : ""}` };
}
const JOB_STATES = ["pending", "running", "failed", "completed", "cancelled"];
const JOB_TONE = { pending: "info", running: "acc", failed: "err", completed: "ok", cancelled: "warn" };
const JOB_LABEL = { pending: "Pending", running: "Running", failed: "Dead", completed: "Completed", cancelled: "Cancelled", all: "All", scheduled: "Scheduled" };
VIEWS.jobs = {
  title: "Jobs",
  cls: "view--flush",
  async mount(c) {
    let data = null, kind = "", queue = "", q = "", confirmId = null, drawn = false, detailId = null;
    const statusSlot = el("div", { class: "pane__bar" });
    const queuesSlot = el("div", { class: "pane__bar queues" });
    const tabsSlot = el("div", { class: "tabs", role: "tablist" });
    const kindSel = el("select", { class: "select", "aria-label": "Kind", onchange: (e) => { kind = e.target.value; draw(); } });
    const tableSlot = el("div", { class: "fill" });
    wireTabs(tabsSlot, tableSlot);
    const stateOf = () => (jobsTab === "scheduled" || jobsTab === "all" ? null : jobsTab);
    const listed = (tab) => {
      const lists = (data && data.jobs) || {};
      if (tab !== "all") return lists[tab] || [];
      return JOB_STATES.flatMap((s) => lists[s] || []).sort((a, b) => String(b.enqueued_at || "").localeCompare(String(a.enqueued_at || "")));
    };
    const visible = () => listed(jobsTab).filter((j) => (!kind || j.kind === kind) && (!q || `${j.id} ${j.kind} ${j.queue} ${(j.tags || []).join(" ")} ${j.error || ""}`.toLowerCase().includes(q)));
    const purgeInfo = () => purgePrompt(jobsTab, kind, listed(jobsTab), ((data && data.counts) || {})[jobsTab] || 0, !!q, queue);
    const purge = confirmAction({
      label: "Purge queue", icon: "trash",
      prompt: () => purgeInfo().text,
      confirmLabel: "Purge",
      onConfirm: async () => { const b = { state: jobsTab }; if (kind) b.kind = kind; if (queue) b.queue = queue; await send("jobs/purge", b); await load(); },
    });
    const act = async (fn, okMsg) => {
      try { await fn(); if (okMsg) toast(okMsg, "ok"); } catch (e) { toast(e.message); }
      confirmId = null;
      await load();
    };
    const openJob = (j, tr) => {
      detailId = j.id;
      tableSlot.querySelectorAll("tr[aria-selected]").forEach((x) => x.removeAttribute("aria-selected"));
      tr.setAttribute("aria-selected", "true");
      openDrawer([pill(j.state, JOB_TONE[j.state]), el("span", { class: "mono truncate" }, j.id)], [
        section("Job", kv([["Kind", j.kind], ["State", j.state], ["Attempts", `${j.attempt}/${j.max_attempts}`], ["Queue", j.queue], ["Priority", j.priority], ["Schedule", j.meta && j.meta["quiver.schedule"]],
          ["Unique key", j.unique_key], ["Enqueued", j.enqueued_at && abs(j.enqueued_at)], ["Run at", j.scheduled_at && abs(j.scheduled_at)], ["Started", j.started_at && abs(j.started_at)], ["Finished", j.completed_at && abs(j.completed_at)]])),
        j.tags && j.tags.length ? section("Tags", el("div", { class: "rowacts" }, j.tags.map((t) => pill(t, "")))) : null,
        j.meta && Object.keys(j.meta).length ? section("Meta", kv(Object.entries(j.meta))) : null,
        j.error ? section("Error", el("pre", { class: "pre errstack" }, j.error)) : null,
        section("Payload", j.payload === undefined || j.payload === null ? el("span", { class: "nl" }, "null") : tree(j.payload, 2)),
      ], () => { detailId = null; tr.removeAttribute("aria-selected"); });
    };
    const jobRow = (j) => {
      const mine = confirmId === j.id;
      const when = j.state === "pending" || j.state === "running" ? j.scheduled_at || j.enqueued_at : j.completed_at || j.enqueued_at;
      const acts = mine
        ? [iconBtn("check", `Confirm delete ${j.id}`, (e) => { e.stopPropagation(); act(() => send("jobs/delete", { id: j.id })); }, "btn--ghost"), iconBtn("x", "Cancel delete", (e) => { e.stopPropagation(); confirmId = null; draw(); }, "btn--ghost")]
        : [j.state === "failed" || j.state === "cancelled" ? iconBtn("refresh", "Retry job", (e) => { e.stopPropagation(); act(() => send("jobs/retry", { id: j.id }), "Job queued for retry"); }, "btn--ghost") : null,
          j.state === "pending" || j.state === "running" ? iconBtn("x", "Cancel job", (e) => { e.stopPropagation(); act(() => send("jobs/cancel", { id: j.id }), "Job cancelled"); }, "btn--ghost") : null,
          iconBtn("trash", "Delete job", (e) => { e.stopPropagation(); confirmId = j.id; draw(); }, "btn--ghost")];
      const tr = el("tr", { class: "clickable", tabindex: "0", "aria-selected": j.id === detailId ? "true" : null },
        el("td", { class: "c-fit c-dim" }, j.id), el("td", { class: "c-fit" }, pill(JOB_LABEL[j.state] || j.state, JOB_TONE[j.state])),
        el("td", { class: "c-fit c-mono" }, j.queue), el("td", { class: "c-fit c-mono" }, j.kind),
        el("td", { class: "c-fit c-num" }, `${j.attempt}/${j.max_attempts}`),
        el("td", { class: "c-flex c-err", title: j.error || "" }, j.error || ""),
        el("td", { class: "c-fit c-dim hide-md", title: when ? abs(when) : "" }, when ? rel(when) : ""),
        el("td", { class: "c-act" }, el("div", { class: "rowacts" }, acts)));
      tr.addEventListener("click", () => openJob(j, tr));
      tr.addEventListener("keydown", activate(() => openJob(j, tr)));
      return tr;
    };
    const drawTable = () => {
      if (jobsTab === "scheduled") {
        const sc = data.schedules || [];
        if (!sc.length) { tableSlot.replaceChildren(empty("No periodic jobs", "Add one with ", code("quiver.Every(...)"), ".")); return; }
        tableSlot.replaceChildren(el("table", { class: "tbl" },
          el("thead", {}, el("tr", {}, el("th", { class: "c-fit" }, "Name"), el("th", { class: "c-flex" }, "Spec"), el("th", { class: "c-fit" }, "Next run"), el("th", { class: "c-fit" }, ""))),
          el("tbody", {}, sc.map((s) => el("tr", {},
            el("td", { class: "c-fit c-mono" }, s.name), el("td", { class: "c-flex c-mono c-dim" }, s.spec),
            el("td", { class: "c-fit c-mono", title: s.next ? abs(s.next) : "" }, s.next ? rel(s.next) : "—"),
            el("td", { class: "c-act" }, el("div", { class: "rowacts" }, btn("Run now", { icon: "play", onclick: () => act(() => send("jobs/schedule/run", { name: s.name }), `Queued ${s.name}`) }))))))));
        return;
      }
      const rows = visible();
      if (!rows.length) {
        const none = !(data.handlers || []).length && JOB_STATES.every((s) => !(data.counts || {})[s]);
        tableSlot.replaceChildren(none
          ? empty("No job handlers registered", "Register one with ", code("quiver.Handle[T]"), ".")
          : empty(jobsTab === "all" ? "No jobs." : `No ${JOB_LABEL[jobsTab].toLowerCase()} jobs.`));
        return;
      }
      tableSlot.replaceChildren(el("table", { class: "tbl" },
        el("thead", {}, el("tr", {}, el("th", { class: "c-fit" }, "ID"), el("th", { class: "c-fit" }, "State"), el("th", { class: "c-fit" }, "Queue"), el("th", { class: "c-fit" }, "Kind"), el("th", { class: "c-fit" }, "Attempts"),
          el("th", { class: "c-flex" }, "Error"), el("th", { class: "c-fit hide-md" }, jobsTab === "completed" || jobsTab === "cancelled" ? "Finished" : "When"), el("th", { class: "c-fit" }, ""))),
        el("tbody", {}, rows.map(jobRow))));
    };
    const draw = () => {
      if (!data) return;
      const counts = data.counts || {};
      const states = data.managed ? JOB_STATES.filter((s) => s in counts) : [];
      const tabs = [...(data.managed ? ["all"] : []), ...states, "scheduled"];
      if (!tabs.includes(jobsTab)) jobsTab = states[0] === "pending" && (counts.failed > 0 && !counts.pending) ? "failed" : tabs[0];
      const total = states.reduce((n, s) => n + (counts[s] || 0), 0);
      const workers = data.settings && data.settings.workers;
      statusSlot.replaceChildren(
        pill(data.provider + (workers ? ` · ${workers} workers` : ""), ""),
        data.managed ? null : el("span", { class: "note" }, "This queue provider cannot list its jobs."),
        spacer(),
        ...states.map((s) => el("button", { type: "button", class: `pill pill--${JOB_TONE[s]}`, "aria-pressed": String(jobsTab === s), onclick: () => { jobsTab = s; confirmId = null; purge._reset(); draw(); } }, `${num(counts[s])} ${s === "completed" ? "done" : s}`)));
      const queues = data.queues || [];
      queuesSlot.hidden = !queues.length;
      queuesSlot.replaceChildren(
        el("span", { class: "note" }, "Queues"),
        ...queues.map((qs) => {
          const c = qs.counts || {};
          const sel = queue === qs.name;
          return el("span", { class: "qchip" + (qs.paused ? " qchip--paused" : ""), "data-queue": qs.name },
            el("button", { type: "button", class: "pill", "aria-pressed": String(sel), title: `Show only the ${qs.name} queue`, onclick: () => { queue = sel ? "" : qs.name; confirmId = null; purge._reset(); load(); } },
              qs.name, ` · ${num(c.pending || 0)}p ${num(c.running || 0)}r ${num(c.failed || 0)}d`, qs.paused ? " · paused" : ""),
            btn(qs.paused ? "Resume" : "Pause", { icon: qs.paused ? "play" : "pause", onclick: () => act(() => send(`jobs/queues/${encodeURIComponent(qs.name)}/${qs.paused ? "resume" : "pause"}`, {}), `${qs.paused ? "Resumed" : "Paused"} ${qs.name}`) }));
        }),
        queue && !queues.some((x) => x.name === queue) ? btn("Clear filter", { onclick: () => { queue = ""; load(); } }) : null);
      tabsSlot.replaceChildren(...tabs.map((s) => el("button", { type: "button", class: "tab", role: "tab", "aria-selected": String(jobsTab === s), onclick: () => { jobsTab = s; confirmId = null; purge._reset(); draw(); } },
        JOB_LABEL[s], s === "scheduled" ? pill(num((data.schedules || []).length)) : s === "all" ? pill(num(total)) : pill(num(counts[s] || 0), JOB_TONE[s]))));
      const all = new Set();
      for (const s of JOB_STATES) for (const j of (data.jobs && data.jobs[s]) || []) all.add(j.kind);
      const opts = ["", ...[...all].sort()];
      if (kind && !all.has(kind)) kind = "";
      if (kindSel.options.length !== opts.length || [...kindSel.options].some((o, i) => o.value !== opts[i])) {
        kindSel.replaceChildren(...opts.map((k) => el("option", { value: k }, k || "All kinds")));
      }
      kindSel.value = kind;
      const st = stateOf();
      purge.firstChild.disabled = !(st === "pending" || st === "failed" || st === "completed" || st === "cancelled") || !purgeInfo().count;
      drawTable();
      drawn = true;
    };
    const load = async () => {
      try { data = await get("jobs?limit=100" + (queue ? `&queue=${encodeURIComponent(queue)}` : "")); } catch (e) {
        if (c.dead) return;
        if (!drawn) { c.root.replaceChildren(errorBanner(e, () => mount("jobs", ""))); }
        return;
      }
      if (c.dead) return;
      store.failedJobs = (data.counts && data.counts.failed) || 0;
      updateBadges();
      c.meta(data.provider);
      draw();
    };
    c.root.append(
      statusSlot, queuesSlot, tabsSlot,
      el("div", { class: "pane__bar" }, kindSel, searchBox("Filter jobs", (v) => { q = v.toLowerCase(); draw(); }), spacer(), purge),
      tableSlot);
    tableSlot.append(loadbar());
    await load();
    c.every(2000, load);
  },
};

// --------------------------------------------------------------------- mail

let mailSel = "", mailTab = "html", mailVp = "desktop";
VIEWS.mail = {
  title: "Mail",
  cls: "view--split view--mail",
  async mount(c) {
    c.root.append(loadbar());
    const m0 = await get("mail");
    if (c.dead) return;
    store.mail = m0;
    updateBadges();
    if (!m0.inbox) {
      c.root.className = "view";
      c.root.replaceChildren(empty(`The mailer is ${m0.provider}, which delivers for real, so there is no dev inbox.`, "The default mailer, ", code("mail.Outbox"), ", keeps sent mail here instead."));
      return;
    }
    let q = "", token = 0;
    const items = el("div", { class: "maillist__items" });
    const pane = el("div", { class: "pane pane--mail" });
    const matches = (m) => !q || [m.subject, m.from, ...(m.to || []), ...(m.cc || []), ...(m.bcc || [])].join(" ").toLowerCase().includes(q);
    const drawList = () => {
      const rows = store.mail.messages.filter(matches);
      c.meta(`${store.mail.provider} · ${store.mail.total} kept`);
      items.replaceChildren(...rows.map((m) => el("button", {
        type: "button", class: "mailitem", "aria-current": String(m.id === mailSel), dataset: { read: String(seen.has(m.id)) }, onclick: () => select(m.id),
      }, el("span", { class: "mailitem__dot" }),
      el("span", { class: "mailitem__body" }, el("span", { class: "mailitem__subj" }, m.subject || "(no subject)"), el("span", { class: "mailitem__to" }, "to " + (m.to || []).join(", "))),
      el("span", { class: "mailitem__t", title: abs(m.sent_at) }, clock(m.sent_at, false)))));
      if (!rows.length) items.append(store.mail.messages.length
        ? el("div", { class: "note", style: "padding:12px" }, "No messages match.")
        : el("div", { style: "padding:8px" }, empty("The inbox is empty", "Send mail with the default ", code("mail.Outbox"), " mailer and it lands here.")));
    };
    const noSel = () => {
      pane.replaceChildren(el("div", {}), el("div", {}), el("div", { class: "mailbody" }, empty(store.mail.messages.length ? "Select a message" : "No messages yet")));
    };
    const select = (id) => {
      mailSel = id;
      c.root.dataset.detail = "open";
      markSeen(id);
      drawList();
      loadDetail(id);
    };
    const loadDetail = async (id) => {
      const t = ++token;
      let m;
      try { m = await get("mail/" + enc(id)); } catch (e) {
        if (t !== token || c.dead) return;
        if (e.status === 404) { mailSel = ""; drawList(); noSel(); return; }
        pane.replaceChildren(el("div", {}), el("div", {}), el("div", { class: "mailbody" }, errorBanner(e, () => loadDetail(id))));
        return;
      }
      if (t !== token || c.dead) return;
      const hdrs = m.all_headers || Object.fromEntries(Object.entries(m.headers || {}).map(([k, v]) => [k, [v]]));
      const hn = Object.keys(hdrs).length;
      const atts = m.attachments || [];
      const tabsDef = [["html", "HTML", !m.html], ["text", "Plain text", !m.text], ["headers", "Headers", false, hn], ["raw", "Raw", !m.raw], ["attachments", "Attachments", false, atts.length]];
      const enabled = tabsDef.filter((t2) => !t2[2]).map((t2) => t2[0]);
      if (!enabled.includes(mailTab)) mailTab = enabled.includes("html") ? "html" : enabled.includes("text") ? "text" : "headers";
      const body = el("div", { class: "mailbody" });
      const tabs = el("div", { class: "tabs", role: "tablist" });
      wireTabs(tabs, body);
      const drawBody = () => {
        tabs.replaceChildren(...tabsDef.map(([k, label, off, n]) => el("button", { type: "button", class: "tab", role: "tab", disabled: off, "aria-selected": String(mailTab === k), onclick: () => { mailTab = k; drawBody(); } },
          label, n != null ? pill(String(n)) : null)),
        mailTab === "html" ? el("div", { class: "tabs__tail" }, seg([["desktop", "Desktop", "desktop"], ["mobile", "375", "mobile"]], mailVp, (v) => { mailVp = v; const f = body.querySelector(".mailframe"); if (f) f.dataset.viewport = v; })) : null);
        if (mailTab === "html") {
          body.replaceChildren(el("div", { class: "mailframe", dataset: { viewport: mailVp } },
            el("iframe", { sandbox: "", referrerpolicy: "no-referrer", title: "Message HTML", src: `/api/mail/${enc(m.id)}/html` })));
        } else if (mailTab === "text") body.replaceChildren(el("pre", { class: "pre pre--fill" }, m.text));
        else if (mailTab === "headers") {
          body.replaceChildren(el("div", { class: "stack" }, kv(Object.entries(hdrs).sort(([a], [b]) => a.localeCompare(b)).map(([k, v]) => [k, (v || []).join(", ")]))));
        } else if (mailTab === "raw") body.replaceChildren(el("div", { class: "termwrap", style: "min-height:100%" }, el("pre", { class: "pre pre--fill" }, m.raw), copyBtn(() => m.raw, "Copy raw message")));
        else body.replaceChildren(atts.length
          ? simpleTable(["Filename", "Type", "Size"], atts.map((a) => [a.filename, a.content_type, bytes(a.size)]))
          : empty("No attachments."));
      };
      drawBody();
      pane.replaceChildren(
        el("div", { class: "mailhead" },
          el("div", { class: "mailhead__top" },
            iconBtn("arrow-left", "Back to inbox", () => { c.root.removeAttribute("data-detail"); }, "btn--ghost backbtn"),
            el("div", { class: "mailhead__subj" }, m.subject || "(no subject)"),
            confirmAction({
              label: "Delete message", icon: "trash", iconOnly: true, prompt: () => "Delete this message?", confirmLabel: "Delete",
              onConfirm: async () => { await send("mail/" + enc(m.id), undefined, "DELETE"); mailSel = ""; token++; c.root.removeAttribute("data-detail"); await refreshMail(); noSel(); },
            })),
          kv([["From", m.from], ["To", (m.to || []).join(", ")], ["Cc", (m.cc || []).join(", ")], ["Bcc", (m.bcc || []).join(", ")], ["Date", abs(m.sent_at)]])),
        tabs, body);
    };
    c.on("mail", () => {
      drawList();
      if (mailSel && !store.mail.messages.some((m) => m.id === mailSel)) { mailSel = ""; token++; c.root.removeAttribute("data-detail"); noSel(); }
    });
    c.root.replaceChildren(
      el("div", { class: "maillist" },
        el("div", { class: "maillist__head" },
          searchBox("Search mail", (v) => { q = v.toLowerCase(); drawList(); }),
          confirmAction({
            label: "Clear inbox", icon: "trash", iconOnly: true, prompt: () => `Delete all ${store.mail.total} messages?`, confirmLabel: "Clear",
            onConfirm: async () => { await send("mail/clear"); await refreshMail(); },
          })),
        items),
      pane);
    if (mailSel && !store.mail.messages.some((m) => m.id === mailSel)) mailSel = "";
    drawList();
    if (mailSel) { c.root.dataset.detail = "open"; loadDetail(mailSel); } else noSel();
  },
};

// ------------------------------------------------------------ custom panels

function customPanelView(id) {
  const p = store.panels.find((x) => x.id === id) || { id, title: id };
  return {
    title: p.title || id,
    cls: "view--flush",
    async mount(c) {
      c.root.append(loadbar());
      let data;
      const load = async () => {
        c.root.replaceChildren(loadbar());
        try { data = await get(enc(id)); } catch (e) {
          if (c.dead) return;
          c.root.className = "view";
          c.root.replaceChildren(errorBanner(e, async () => { c.root.className = "view view--flush"; await load(); }));
          return;
        }
        if (c.dead) return;
        const bar = (extra) => el("div", { class: "pane__bar" }, extra, spacer(), iconBtn("refresh", "Refresh panel", load, "btn--ghost"));
        const flat = Array.isArray(data) && data.length && data.every((x) => x && typeof x === "object" && !Array.isArray(x));
        if (Array.isArray(data) && !data.length) { c.root.replaceChildren(bar(), el("div", { class: "fill" }, empty("Nothing to show."))); return; }
        if (!flat) { c.root.replaceChildren(bar(el("span", { class: "note" }, "JSON")), el("div", { class: "fill" }, el("div", { class: "stack" }, el("div", { class: "card", style: "padding:12px" }, tree(data, 2))))); return; }
        let q = "", sort = "", dir = "asc";
        let slot = el("div", { class: "fill" });
        const drawT = () => {
          let rows = data.filter((it) => !q || JSON.stringify(it).toLowerCase().includes(q));
          if (sort) {
            rows = [...rows].sort((a, b) => {
              const x = a[sort], y = b[sort];
              const r = typeof x === "number" && typeof y === "number" ? x - y : String(x ?? "").localeCompare(String(y ?? ""), undefined, { numeric: true });
              return dir === "asc" ? r : -r;
            });
          }
          const { node } = objectTable(rows, { sort, dir, onSort: (col) => { if (sort === col) dir = dir === "asc" ? "desc" : "asc"; else { sort = col; dir = "asc"; } drawT(); } });
          node.classList.add("fill");
          const next = rows.length ? node : el("div", { class: "fill" }, empty("No rows match the filter."));
          slot.replaceWith(next);
          slot = next;
        };
        drawT();
        c.meta(`${data.length} rows`);
        c.root.replaceChildren(bar(searchBox("Filter rows", (v) => { q = v.toLowerCase(); drawT(); })), slot);
      };
      await load();
    },
  };
}

// ------------------------------------------------------------------ AI panel
// The "ai" panel is fed by ai/airec: runs newest first, each with its steps,
// tool calls, and notices, plus tool calls waiting for approval. Prompt and
// tool content appear only when the app captures it, already redacted.

const AI_STATUS_TONE = { ok: "ok", running: "info", error: "err", awaiting_approval: "warn" };
const AI_STATUS_LABEL = { ok: "ok", running: "running", error: "error", awaiting_approval: "approval" };
const usd = (n) => (n == null ? "" : "$" + (n < 0.01 ? n.toFixed(5) : n.toFixed(4)));
const tokens = (u) => (u ? num(u.input) + " → " + num(u.output) : "");

// tokenBar draws input and output tokens as one hairline bar scaled to max.
function tokenBar(u, max) {
  const total = (u.input || 0) + (u.output || 0);
  const w = (n) => (max ? Math.max(0, (100 * n) / max) : 0).toFixed(2) + "%";
  return el("span", { class: "aibar", title: num(u.input) + " input, " + num(u.output) + " output tokens" + (u.cache_read ? ", " + num(u.cache_read) + " cached" : "") },
    el("span", { class: "aibar__in", style: "width:" + w(u.input || 0) }),
    el("span", { class: "aibar__out", style: "width:" + w(u.output || 0) }),
    el("span", { class: "aibar__n mono" }, num(total)));
}

function aiTimeline(run) {
  const span = Math.max(run.duration_ms || 0, ...run.steps.map((s) => (s.offset_ms || 0) + (s.duration_ms || 0)), 1);
  const rows = run.steps.map((s) => {
    const left = (100 * (s.offset_ms || 0)) / span, width = Math.max(0.5, (100 * (s.duration_ms || 0)) / span);
    return el("div", { class: "aitl__row" },
      el("span", { class: "aitl__label mono" }, "#" + s.index + " " + s.model),
      el("span", { class: "aitl__track" }, el("span", { class: "aitl__bar" + (s.error ? " aitl__bar--err" : ""), style: `left:${left.toFixed(2)}%;width:${width.toFixed(2)}%`, title: dur(s.duration_ms) })),
      el("span", { class: "aitl__dur mono" }, dur(s.duration_ms)));
  });
  return el("div", { class: "aitl" }, rows);
}

function aiRunDetail(run) {
  const maxTok = Math.max(1, ...run.steps.map((s) => (s.usage.input || 0) + (s.usage.output || 0)));
  const steps = run.steps.map((s) => el("div", { class: "card aistep" },
    el("div", { class: "aistep__head" }, el("span", { class: "mono" }, "Step " + s.index), pill(s.provider + "/" + s.model, "", "mono"),
      s.finish_reason ? pill(s.finish_reason, s.finish_reason === "stop" ? "ok" : "info") : null, s.error ? pill("error", "err") : null, spacer(),
      el("span", { class: "note mono" }, dur(s.duration_ms) + (s.cost != null ? " · " + usd(s.cost) : ""))),
    tokenBar(s.usage, maxTok),
    s.error ? banner("err", el("span", { class: "mono" }, s.error)) : null,
    s.prompt && s.prompt.length ? el("details", {}, el("summary", {}, "Prompt (" + s.prompt.length + " messages)"), tree(s.prompt, 3)) : null,
    s.output ? el("details", {}, el("summary", {}, "Answer"), el("pre", { class: "pre" }, s.output)) : null));
  const tools = run.tools.map((t) => el("div", { class: "card aistep" },
    el("div", { class: "aistep__head" }, el("span", { class: "mono" }, t.name), el("span", { class: "note mono" }, "step " + t.step + " · " + t.call_id),
      t.running ? pill("running", "info") : t.is_error || t.error ? pill("error", "err") : pill("ok", "ok"), spacer(), el("span", { class: "note mono" }, dur(t.duration_ms))),
    t.error ? banner("err", el("span", { class: "mono" }, t.error)) : null,
    t.args != null ? kv([["Input", tree(t.args, 2)]]) : null,
    t.output != null ? kv([["Output", tree(t.output, 2)]]) : null,
    t.args == null && t.output == null ? el("p", { class: "note" }, "Content capture is off for this run.") : null));
  const notices = run.notices.map((n) => el("li", { class: "mono" }, pill(n.kind.replace(/_/g, " "), n.kind === "guardrail" || n.kind === "stopped" ? "err" : n.kind === "failover" ? "warn" : "info"),
    " step " + n.step, n.from ? " " + n.from + " → " + n.to : "", n.tool ? " " + n.tool : "", n.reason ? " — " + n.reason : ""));
  return el("div", { class: "stack" },
    kv([["Run", el("span", { class: "mono" }, run.id)], ["Operation", run.operation], ["Model", el("span", { class: "mono" }, run.provider + "/" + run.model)],
      ["Started", abs(run.start)], ["Duration", dur(run.duration_ms)], ["Tokens", tokens(run.usage)], ["Cost", usd(run.cost)],
      ["Finish", run.finish_reason], ["Error", run.error ? el("span", { class: "mono" }, run.error) : null], ["Output", run.output ? el("span", {}, run.output) : null]]),
    run.steps.length ? section("Timeline", aiTimeline(run)) : null,
    run.steps.length ? section("Steps", ...steps) : null,
    run.tools.length ? section("Tool calls", ...tools) : null,
    notices.length ? section("Notices", el("ul", { class: "ainotices" }, notices)) : null);
}

function aiPanelView(id) {
  const p = store.panels.find((x) => x.id === id) || { id, title: "AI" };
  return {
    title: p.title || "AI",
    cls: "view--flush",
    async mount(c) {
      c.root.append(loadbar());
      let data = null, selected = "";
      const shown = { totals: "", pending: "", runs: "" };
      const totalsBar = el("div", { class: "pane__bar" });
      const pendingSlot = el("div", {});
      const runsSlot = el("div", { class: "fill" });
      const decide = async (op, appr, reasonInput) => {
        try {
          await send(enc(id) + "/action", { op, id: appr.id, reason: reasonInput ? reasonInput.value : "" });
          toast((op === "approve" ? "Approved " : "Rejected ") + appr.tool, "ok");
        } catch (e) { toast(e.message); }
        await load();
      };
      const drawPending = () => {
        if (pendingSlot.contains(document.activeElement) && document.activeElement.tagName === "INPUT") return false;
        if (!data.pending.length) { pendingSlot.replaceChildren(); return; }
        pendingSlot.replaceChildren(el("div", { class: "stack aipending" }, section("Waiting for approval",
          ...data.pending.map((a) => {
            const reason = el("input", { class: "input", type: "text", placeholder: "Reason (optional)", "aria-label": "Reason for rejecting " + a.tool });
            return el("div", { class: "card aistep" },
              el("div", { class: "aistep__head" }, pill("approval", "warn"), el("span", { class: "mono" }, a.tool), el("span", { class: "note mono" }, a.id), spacer(),
                el("span", { class: "note" }, rel(a.requested_at))),
              a.args != null ? tree(a.args, 2) : el("p", { class: "note" }, "Arguments are hidden: content capture is off."),
              a.resolvable
                ? el("div", { class: "rowacts" }, reason, btn("Reject", { icon: "x", onclick: () => decide("reject", a, reason) }), btn("Approve", { icon: "check", cls: "btn--primary", onclick: () => decide("approve", a) }))
                : el("p", { class: "note" }, "The run stopped to wait; the app resumes it after a decision. Approve here only works with airec's Approver."));
          }))));
      };
      const openRun = (run) => {
        selected = run.id;
        shown.runs = "";
        openDrawer([pill(AI_STATUS_LABEL[run.status] || run.status, AI_STATUS_TONE[run.status]), el("span", { class: "mono" }, run.model)], aiRunDetail(run), () => { selected = ""; shown.runs = ""; drawRuns(); });
        drawRuns();
      };
      const drawRuns = () => {
        if (!data.runs.length) { runsSlot.replaceChildren(empty("No AI runs yet.", "Pass ", code("ai.WithObserver(rec)"), " to a generation to record it here.")); return; }
        const maxTok = Math.max(1, ...data.runs.map((r) => (r.usage.input || 0) + (r.usage.output || 0)));
        const body = el("tbody", {}, data.runs.map((r) => {
          const tr = el("tr", { class: "clickable", tabindex: "0", "aria-selected": r.id === selected ? "true" : null, onclick: () => openRun(r), onkeydown: activate(() => openRun(r)) },
            el("td", { class: "c-fit" }, pill(AI_STATUS_LABEL[r.status] || r.status, AI_STATUS_TONE[r.status], "pill--m")),
            el("td", { class: "c-fit c-dim" }, clock(r.start)),
            el("td", { class: "c-fit" }, r.operation),
            el("td", { class: "c-flex mono" }, r.provider + "/" + r.model),
            el("td", { class: "c-fit c-r mono" }, String(r.steps.length)),
            el("td", { class: "c-fit c-r mono" }, String(r.tools.length)),
            el("td", { class: "c-fit" }, tokenBar(r.usage, maxTok)),
            el("td", { class: "c-fit c-r mono" }, usd(r.cost)),
            el("td", { class: "c-fit c-r mono" }, dur(r.duration_ms)));
          return tr;
        }));
        const head = el("tr", {}, ["Status", "Time", "Operation", "Model", "Steps", "Tools", "Tokens", "Cost", "Duration"].map((h, i) => el("th", { class: i === 3 ? "c-flex" : i >= 4 && i !== 6 ? "c-fit c-r" : "c-fit" }, h)));
        runsSlot.replaceChildren(el("div", { class: "tblwrap" }, el("table", { class: "tbl" }, el("thead", {}, head), body)));
      };
      const drawTotals = () => {
        const t = data.totals;
        totalsBar.replaceChildren(el("span", { class: "pane__pills" },
          pill(num(t.runs) + " runs"), pill(num(t.steps) + " steps"), pill(num(t.tool_calls) + " tool calls"),
          pill(num(t.input_tokens) + " in · " + num(t.output_tokens) + " out", "info"),
          t.cost ? pill(usd(t.cost)) : null,
          t.failovers ? pill(num(t.failovers) + " failovers", "warn") : null,
          t.guardrail_trips ? pill(num(t.guardrail_trips) + " guardrail trips", "err") : null,
          t.errors ? pill(num(t.errors) + " errors", "err") : null),
          spacer(), iconBtn("refresh", "Refresh panel", load, "btn--ghost"));
      };
      const load = async () => {
        let next;
        try { next = await get(enc(id)); } catch (e) {
          if (c.dead) return;
          c.root.className = "view";
          c.root.replaceChildren(errorBanner(e, async () => { c.root.className = "view view--flush"; await load(); }));
          return;
        }
        if (c.dead) return;
        if (!next || next.kind !== "ai") { c.root.replaceChildren(banner("warn", "Panel ", code(id), " did not return ai/airec data.")); return; }
        const first = data === null;
        data = next;
        // Redraw a section only when its data changed, so a poll never
        // swaps a button out from under a click.
        for (const [k, draw] of [["totals", drawTotals], ["pending", drawPending], ["runs", drawRuns]]) {
          const j = JSON.stringify(data[k]);
          if (j !== shown[k] && draw() !== false) shown[k] = j;
        }
        c.meta(`${data.runs.length} runs` + (data.pending.length ? ` · ${data.pending.length} waiting` : ""));
        if (first) c.root.replaceChildren(el("div", { class: "pane aipane" }, totalsBar, pendingSlot, runsSlot));
      };
      await load();
      c.every(2000, load);
    },
  };
}

// ------------------------------------------------------- keyboard and chrome

function toggleRail() {
  const app = $("#app");
  const next = app.dataset.rail === "collapsed" ? "expanded" : "collapsed";
  app.dataset.rail = next;
  ls.set(K.rail, next);
}
function showShortcuts() {
  const rows = [["1 – 9", "Jump to the nth panel"], ["/", "Focus the search box"], ["Esc", "Close details, cancel a confirm"],
    [runKey, "Run query or command"], ["[", "Collapse or expand the sidebar"], ["?", "This sheet"]];
  openDrawer(el("strong", {}, "Keyboard shortcuts"),
    el("dl", { class: "shortcuts" }, rows.flatMap(([k, d]) => [el("dt", {}, el("span", { class: "kbd" }, k)), el("dd", {}, d)])));
}
document.addEventListener("keydown", (e) => {
  const t = e.target;
  const typing = t && t.matches && t.matches("input, textarea, select, [contenteditable]");
  if (e.key === "Escape") {
    const open = document.querySelectorAll(".confirm[data-open]");
    if (open.length) { open.forEach((h) => h._reset && h._reset()); return; }
    closeDrawer();
    return;
  }
  if (typing || e.metaKey || e.ctrlKey || e.altKey) return;
  if (e.key === "/") { const s = $("[data-search]"); if (s) { e.preventDefault(); s.focus(); } }
  else if (e.key === "[") toggleRail();
  else if (e.key === "?") showShortcuts();
  else if (/^[1-9]$/.test(e.key)) {
    const a = document.querySelectorAll(".navitem")[Number(e.key) - 1];
    if (a) location.hash = a.getAttribute("href");
  }
});
document.addEventListener("click", (e) => {
  if (e.target.closest(".skip")) { e.preventDefault(); $("#view").focus(); return; }
  const th = e.target.closest("[data-theme-set]");
  if (th) { ls.set(K.theme, th.dataset.themeSet); applyTheme(th.dataset.themeSet); return; }
  if (e.target.closest("#railtoggle")) {
    const app = $("#app");
    if (app.dataset.nav === "open") app.removeAttribute("data-nav"); else app.dataset.nav = "open";
    return;
  }
  if (e.target.id === "app") { e.target.removeAttribute("data-nav"); return; }
  if (e.target.closest(".navitem")) $("#app").removeAttribute("data-nav");
});

// --------------------------------------------------------------------- boot

async function boot() {
  try { store.panels = await get("panels"); } catch (e) {
    $("#view").replaceChildren(errorBanner(e, boot));
    return;
  }
  buildNav();
  addEventListener("hashchange", route);
  route();
  refreshOverview().catch(() => {});
  primeStores();
  refreshJobBadge();
  connect();
  setInterval(() => {
    if (document.hidden) return;
    refreshOverview().catch(() => {});
    refreshJobBadge();
  }, 5000);
}
$("#app").dataset.rail = ls.get(K.rail, "expanded") === "collapsed" ? "collapsed" : "expanded";
applyTheme(ls.get(K.theme, "system"));
boot();
