// Fletch Live runtime. Wire format: see live/wire.go.

const COMMENT = 8;
const ELEMENT = 1;
const ROW_OPEN = "<!--fr-->";
const ROW_CLOSE = "<!--/fr-->";
const EVENTS = ["click", "dblclick", "submit", "change", "input", "keydown", "keyup", "focusin", "focusout"];
const KEYS = { escape: "Escape", enter: "Enter", tab: "Tab", space: " ", up: "ArrowUp", down: "ArrowDown", left: "ArrowLeft", right: "ArrowRight", delete: "Delete", backspace: "Backspace" };

const ESC = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&#34;", "'": "&#39;" };
export const esc = (s) => String(s).replace(/[&<>"']/g, (c) => ESC[c]);

// Attribute safety, the same rules as slot.SafeAttr in Go.
export const UNSAFE_URL = "about:invalid#fletch-unsafe-url";
const URL_ATTRS = new Set(["href", "src", "action", "formaction", "xlink:href", "poster", "cite", "data"]);

export function safeURL(u) {
  const s = String(u).replace(/^[\u0000-\u0020]+/, "").replace(/[\t\n\r]/g, "");
  const m = /^([a-zA-Z][a-zA-Z0-9+.-]*):/.exec(s);
  if (!m) return true;
  const scheme = m[1].toLowerCase();
  if (scheme === "javascript" || scheme === "vbscript") return false;
  if (scheme === "data") return /^data:image\//i.test(s) && !/^data:image\/svg/i.test(s);
  return true;
}

// navigable reports whether a server redirect may go to u: a relative URL
// or http(s), never a script-capable scheme.
export function navigable(u) {
  const m = /^([a-zA-Z][a-zA-Z0-9+.-]*):/.exec(String(u).replace(/^[\u0000-\u0020]+/, ""));
  return !m || /^https?$/i.test(m[1]);
}

// safeAttr returns false (leave the attribute out) for on* handlers and
// srcdoc, and UNSAFE_URL for a URL attribute with a script-capable URL.
export function safeAttr(name, v) {
  const n = String(name).toLowerCase();
  if (n.length > 2 && n.startsWith("on") || n === "srcdoc") return false;
  if (typeof v === "string" && URL_ATTRS.has(n) && !safeURL(v)) return UNSAFE_URL;
  return v;
}

// run interprets compiled signal opcodes against the signal store sig.
// "s" pops a value and hands it to set(id, value).
export function run(code, sig, set) {
  const st = [];
  for (const [op, a] of code) {
    switch (op) {
      case "c": st.push(a); break;
      case "g": st.push(sig[a]); break;
      case ".": { const v = st.pop(); st.push(v == null ? undefined : v[a]); break; }
      case "!": st.push(!st.pop()); break;
      case "s": set(a, st.pop()); break;
      default: { const y = st.pop(); st.push(binop(op, st.pop(), y)); }
    }
  }
  return st.pop();
}

// runOptimistic runs ops like run and returns the value each signal it
// set had before, for rolling back.
export function runOptimistic(code, sig, set) {
  const snap = new Map();
  run(code, sig, (id, v) => {
    if (!snap.has(id)) snap.set(id, sig[id]);
    set(id, v);
  });
  return snap;
}

// rollback restores a snapshot, except signals the server set since.
export function rollback(sig, snap, serverSet) {
  for (const [id, v] of snap) if (!serverSet.has(String(id))) sig[id] = v;
}

// modsMatch applies on:event modifiers: key names must match ev.key, and
// self needs the event to start on el.
export function modsMatch(mods, ev, el) {
  for (const m of mods) {
    if (KEYS[m] && ev.key !== KEYS[m]) return false;
    if (m === "self" && ev.target !== el) return false;
  }
  return true;
}

// formPayload turns FormData entries into the evt "form" object; repeated
// names become arrays and files are left out.
export function formPayload(entries) {
  const out = {};
  for (const [k, v] of entries) {
    if (typeof v !== "string") continue;
    out[k] = k in out ? [].concat(out[k], v) : v;
  }
  return out;
}

// Island wire layouts, the same bytes as live/wasm: s string, b bool, i int32,
// f float64, S string list, and "name:k,name:k" for a struct. Little-endian,
// no padding.
const td = new TextDecoder();
const te = new TextEncoder();
const fields = (l) => (l.includes(":") ? l.split(",").map((f) => f.split(":")) : [[null, l]]);

export function encodeWire(layout, v) {
  const parts = [];
  const num = (n, f) => {
    const a = new Uint8Array(n);
    f(new DataView(a.buffer));
    parts.push(a);
  };
  const str = (s) => {
    const b = te.encode(s ?? "");
    num(4, (d) => d.setUint32(0, b.length, true));
    parts.push(b);
  };
  const one = (k, x) => {
    if (k === "s") str(x);
    else if (k === "S") {
      num(4, (d) => d.setUint32(0, (x || []).length, true));
      (x || []).forEach(str);
    } else if (k === "b") num(1, (d) => d.setUint8(0, x ? 1 : 0));
    else if (k === "i") num(4, (d) => d.setInt32(0, x | 0, true));
    else num(8, (d) => d.setFloat64(0, +x || 0, true));
  };
  for (const [n, k] of fields(layout)) one(k, n === null ? v : v?.[n]);
  const out = new Uint8Array(parts.reduce((n, a) => n + a.length, 0));
  let p = 0;
  for (const a of parts) out.set(a, (p += a.length) - a.length);
  return out;
}

export function decodeWire(layout, b) {
  const d = new DataView(b.buffer, b.byteOffset, b.byteLength);
  let p = 0;
  const u32 = () => ((p += 4), d.getUint32(p - 4, true));
  const str = () => {
    const n = u32();
    return td.decode(b.subarray(p, (p += n)));
  };
  const one = (k) =>
    k === "s" ? str() : k === "S" ? Array.from({ length: u32() }, str) : k === "b" ? b[p++] === 1 : k === "i" ? ((p += 4), d.getInt32(p - 4, true)) : ((p += 8), d.getFloat64(p - 8, true));
  const f = fields(layout);
  if (f[0][0] === null) return one(f[0][1]);
  const o = {};
  for (const [n, k] of f) o[n] = one(k);
  return o;
}

// island instantiates the TinyGo module src (a URL or the bytes) and bridges
// its signals: ids maps each island signal name to its id in sig, and set
// stores a value the island wrote. It returns push, which sends the island
// every signal that changed since the last push.
export async function island(src, ids, sig, set) {
  let ex;
  const lay = {};
  const sent = {};
  const str = (p, n) => td.decode(new Uint8Array(ex.memory.buffer, p, n));
  const push = () => {
    for (const n in lay) {
      const v = sig[ids[n]];
      if (v == null || v === sent[n]) continue;
      sent[n] = v;
      const nb = te.encode(n);
      const vb = encodeWire(lay[n], v);
      const p = ex.fletch_alloc(nb.length + vb.length);
      const m = new Uint8Array(ex.memory.buffer, p);
      m.set(nb);
      m.set(vb, nb.length);
      ex.fletch_signal(p, nb.length, vb.length);
    }
  };
  const imports = {
    fletch: {
      declare: (np, nl, lp, ll) => { lay[str(np, nl)] = str(lp, ll); },
      set: (np, nl, vp, vl) => {
        const n = str(np, nl);
        if (!(n in ids)) return;
        sent[n] = decodeWire(lay[n], new Uint8Array(ex.memory.buffer.slice(vp, vp + vl)));
        set(ids[n], sent[n]);
      },
      ready: push,
    },
  };
  const r = await (typeof src === "string" ? WebAssembly.instantiateStreaming(fetch(src), imports) : WebAssembly.instantiate(src, imports));
  ex = r.instance.exports;
  ex._initialize();
  ex.fletch_start();
  return push;
}

function binop(op, x, y) {
  switch (op) {
    case "&&": return x && y;
    case "||": return x || y;
    case "==": return x === y;
    case "!=": return x !== y;
    case "<": return x < y;
    case ">": return x > y;
    case "<=": return x <= y;
    case ">=": return x >= y;
  }
  throw new Error("fletch: unknown op " + op);
}

// renderScope builds the anchored HTML of a scope from its template.
export function renderScope(tpls, fp, d) {
  const t = tpls[fp];
  if (!t) throw new Error("fletch: unknown template " + fp);
  let out = "";
  for (let i = 0; i < t.s.length; i++) {
    out += t.s[i];
    if (i < t.sk.length) out += renderValue(tpls, t.sk[i], t.sn[i], d[i]);
  }
  return out;
}

function renderValue(tpls, kind, name, v) {
  switch (kind) {
    case "text": return esc(v ?? "");
    case "attr":
      v = safeAttr(name, v);
      return v === true ? " " + name : v === false || v == null ? "" : " " + name + '="' + esc(v) + '"';
    case "block":
    case "component": return v ? renderScope(tpls, v.t, v) : "";
    case "list": {
      let s = "";
      for (let i = 0; v && i < v.kc; i++) s += ROW_OPEN + renderScope(tpls, v.t || v.kt, v.k[i]) + ROW_CLOSE;
      return s;
    }
  }
  return "";
}

function closeOf(open, o, c) {
  let depth = 0;
  for (let n = open.nextSibling; n; n = n.nextSibling) {
    if (n.nodeType !== COMMENT) continue;
    if (n.data === o) depth++;
    else if (n.data === c) {
      if (depth === 0) return n;
      depth--;
    }
  }
  throw new Error("fletch: unbalanced anchor <!--" + o + "-->");
}

// scan finds the slots of one scope among the nodes first..stop, without
// entering nested scopes.
function scan(first, stop) {
  const slots = {};
  const walk = (n, end) => {
    for (; n && n !== end; n = n.nextSibling) {
      if (n.nodeType === COMMENT) {
        const m = /^f(\d+)$/.exec(n.data);
        if (m) {
          const close = closeOf(n, n.data, "/" + n.data);
          slots[m[1]] = { open: n, close };
          n = close;
        }
      } else if (n.nodeType === ELEMENT) {
        const fa = n.getAttribute("data-fa");
        if (fa) {
          for (const part of fa.split(" ")) {
            const at = part.indexOf(":");
            slots[part.slice(0, at)] = { el: n, name: part.slice(at + 1) };
          }
        }
        if (!n.hasAttribute("data-f-ignore")) walk(n.firstChild, null);
      }
    }
  };
  walk(first, stop);
  return slots;
}

// When the page loads Alpine.js, patches keep its components in step:
// destroyTree runs before Live removes an element, and initTree on what a
// frame inserted runs before the frame's pushed events are emitted. Alpine's
// own MutationObserver would do both only after the frame.
// kept holds the data-f-ignore elements keepIgnored puts back, which keep
// their Alpine state; added holds the elements inserted since the last
// apply.
let kept = null;
const added = [];

function keptWalk(el, fn) {
  if (kept?.has(el)) return;
  fn(el);
  for (let c = el.firstElementChild; c; c = c.nextElementSibling) keptWalk(c, fn);
}

function teardown(n) {
  if (n.nodeType === ELEMENT) globalThis.Alpine?.destroyTree(n, keptWalk);
}

function discard(n) {
  teardown(n);
  n.remove();
}

function initAdded() {
  const A = globalThis.Alpine;
  for (const n of added.splice(0)) if (A && n.isConnected) A.initTree(n);
}

function clear(open, close) {
  while (open.nextSibling !== close) discard(open.nextSibling);
}

// keepIgnored runs render, then puts back every data-f-ignore element with
// an id that render replaced, so a third-party widget (a payment iframe, a
// chart) survives a full re-render.
function keepIgnored(container, render) {
  const old = new Map();
  for (const el of container.querySelectorAll("[data-f-ignore][id]")) old.set(el.id, el);
  kept = new Set(old.values());
  try {
    render();
  } finally {
    kept = null;
  }
  if (!old.size) return;
  for (const el of container.querySelectorAll("[data-f-ignore][id]")) {
    const prev = old.get(el.id);
    if (prev && prev !== el) el.replaceWith(prev);
  }
  for (const el of old.values()) if (!el.isConnected) teardown(el);
}

function insertHTML(before, html) {
  const t = document.createElement("template");
  t.innerHTML = html;
  added.push(...t.content.children);
  before.parentNode.insertBefore(t.content, before);
}

function rangeNodes(r) {
  const out = [];
  for (let n = r.open; ; n = n.nextSibling) {
    out.push(n);
    if (n === r.close) return out;
  }
}

function rows(open, close) {
  const out = [];
  for (let n = open.nextSibling; n && n !== close; n = n.nextSibling) {
    if (n.nodeType === COMMENT && n.data === "fr") {
      const c = closeOf(n, "fr", "/fr");
      out.push({ open: n, close: c });
      n = c;
    }
  }
  return out;
}

const isDialog = (el) => el.tagName === "DIALOG" && typeof el.showModal === "function";

// setShown applies show=: a <dialog> opens as a modal and closes natively,
// so it gets :modal, the top layer, and focus handling; other elements and
// a <dialog> without showModal toggle hidden.
export function setShown(el, v) {
  if (!isDialog(el)) {
    el.hidden = !v;
    return;
  }
  el.hidden = false;
  if (v) {
    if (!el.open) el.showModal();
  } else if (el.open) el.close();
}

export function patcher(tpls) {
  const patchScope = (slots, d) => {
    for (const key in d) {
      if (!/^\d+$/.test(key)) continue;
      const s = slots[key];
      if (!s) throw new Error("fletch: no slot " + key);
      patchSlot(s, d[key]);
    }
  };

  const patchSlot = (s, v) => {
    if (s.el) return setAttr(s.el, s.name, v);
    if (typeof v === "string") return setText(s, v);
    if (v === null) return clear(s.open, s.close);
    if ("kc" in v) return patchList(s, v);
    if (v.t) {
      keepIgnored(s.close.parentNode, () => {
        clear(s.open, s.close);
        insertHTML(s.close, renderScope(tpls, v.t, v));
      });
      return;
    }
    patchScope(scan(s.open.nextSibling, s.close), v);
  };

  const setText = (s, v) => {
    const n = s.open.nextSibling;
    if (n !== s.close && n.nodeType === 3 && n.nextSibling === s.close) {
      if (v !== "") { n.data = v; return; }
    }
    clear(s.open, s.close);
    if (v !== "") s.close.parentNode.insertBefore(document.createTextNode(v), s.close);
  };

  const setAttr = (el, name, v) => {
    if (name === "hidden" && isDialog(el) && el.hasAttribute("data-f-show")) return setShown(el, !v);
    v = safeAttr(name, v);
    const on = v !== false && v != null;
    if (on) el.setAttribute(name, v === true ? "" : v);
    else el.removeAttribute(name);
    if (name === "checked" || name === "selected") el[name] = on;
    else if (name === "value") el.value = on && v !== true ? v : "";
  };

  const patchList = (s, v) => {
    if (v.t) {
      clear(s.open, s.close);
      insertHTML(s.close, renderValue(tpls, "list", "", v));
      return;
    }
    const old = rows(s.open, s.close);
    const k = v.k || {};
    const next = [];
    const used = new Set();
    for (let i = 0; i < v.kc; i++) {
      const e = k[i];
      if (e && e.kn) {
        next.push({ html: ROW_OPEN + renderScope(tpls, v.kt, e) + ROW_CLOSE });
        continue;
      }
      const j = e && "km" in e ? e.km : i;
      const r = old[j];
      if (!r) throw new Error("fletch: no row " + j);
      used.add(j);
      if (e) patchScope(scan(r.open.nextSibling, r.close), e);
      next.push(r);
    }
    old.forEach((r, j) => { if (!used.has(j)) for (const n of rangeNodes(r)) discard(n); });
    let cursor = s.open.nextSibling;
    for (const r of next) {
      if (r.html) insertHTML(cursor, r.html);
      else if (r.open === cursor) cursor = r.close.nextSibling;
      else for (const n of rangeNodes(r)) cursor.parentNode.insertBefore(n, cursor);
    }
  };

  // apply patches root (the live container) with a mount or diff payload.
  return function apply(root, d, fp) {
    if (d.p) Object.assign(tpls, d.p);
    if (d.fp && tpls[d.fp] && (d.fp !== fp || d.p && d.p[d.fp])) {
      keepIgnored(root, () => {
        for (const n of root.childNodes) teardown(n);
        root.innerHTML = renderScope(tpls, d.fp, d);
        added.push(...root.children);
      });
      initAdded();
      return d.fp;
    }
    patchScope(scan(root.firstChild, null), d);
    initAdded();
    return d.fp || fp;
  };
}

// Hooks give JS control of an element marked data-f-hook="Name":
// Fletch.registerHook("Name", { mounted() {}, updated() {}, destroyed() {} }).
// In each callback this.el is the element, this.pushEvent(name, payload)
// calls the view's HandleEvent, and this.handleEvent(name, fn) receives the
// view's PushEvent calls. updated runs after every server frame.
const Fletch = (globalThis.Fletch ||= {});
const hookDefs = (Fletch.hooks ||= {});
const rescans = new Set();
export function registerHook(name, def) {
  hookDefs[name] = def;
  for (const r of rescans) r();
}
Fletch.registerHook = registerHook;

export function boot(root) {
  const tpls = {};
  const apply = patcher(tpls);
  const sig = [];
  const ops = new Map();
  const code = (s) => { if (!ops.has(s)) ops.set(s, JSON.parse(s)); return ops.get(s); };
  // mode is "ws" or "sse" when the server fixed the transport; without it
  // the runtime falls back to SSE+POST once a WebSocket fails to open.
  const mode = root.dataset.fTransport;
  // endpoint is where the root attaches when it is not the page's own URL.
  const endpoint = root.dataset.fEndpoint;
  const st = { sid: root.dataset.fSid, fp: root.dataset.fFp, last: 0, ref: 0, retry: 0, ws: null, es: null, c: null, q: null, w: [], dead: false, sse: mode === "sse" || typeof WebSocket === "undefined" };
  const here = () => location.pathname + location.search;
  const target = () => endpoint || here();
  // A shell on a static site joins a backend on another origin: its socket
  // goes to that host, and its fetches carry cookies only when data-f-cred
  // says so.
  const abs = /^https?:\/\//i.test(endpoint || "") ? endpoint : null;
  const cred = root.dataset.fCred || "same-origin";
  const proto = root.dataset.fProto;
  const state = (s) => { root.dataset.fState = s; };
  // W6015 means the runtime and the backend speak different protocols: one
  // reload per build fetches the current static site, then the root gives up.
  const guard = "fletch.reload." + (root.dataset.fBuild || "");
  const store = () => { try { return globalThis.sessionStorage; } catch { return null; } };
  const mismatch = (d) => {
    st.dead = true;
    const ss = store();
    if (ss && !ss.getItem(guard)) {
      ss.setItem(guard, "1");
      return location.reload();
    }
    state("error");
    console.error("fletch: " + d.code + " " + d.msg);
  };
  // POST headers for SSE+POST: CSRF middleware in front of the page wants
  // the token the dead render put on the root, or the page's meta tag.
  const csrf = root.dataset.fCsrf || globalThis.document?.querySelector('meta[name="csrf-token"]')?.content;
  const hdrs = (h) => (csrf && (h["X-CSRF-Token"] = csrf), h);

  const setSig = (id, v) => { sig[id] = v; };
  const setText = (el, v) => {
    const s = v == null ? "" : String(v);
    const a = el.firstChild;
    if (a && a.nodeType === COMMENT && /^f\d+$/.test(a.data)) {
      const c = closeOf(a, a.data, "/" + a.data);
      clear(a, c);
      if (s) c.parentNode.insertBefore(document.createTextNode(s), c);
    } else el.textContent = s;
  };
  const setAttr = (el, name, v) => {
    if (name.startsWith("class:")) return el.classList.toggle(name.slice(6), !!v);
    if (name === "hidden" && isDialog(el) && el.hasAttribute("data-f-show")) return setShown(el, !v);
    v = safeAttr(name, v);
    if (v === false || v == null) el.removeAttribute(name);
    else el.setAttribute(name, v === true ? "" : v);
    if (name in el && typeof el[name] === "boolean") el[name] = !!v;
  };
  const pushers = [];
  const watchers = new Set();
  const bindings = () => {
    for (const el of root.querySelectorAll("[data-f-show],[data-f-text],[data-f-attr],[data-f-bind]")) {
      if (el.parentElement?.closest("[data-f-ignore]")) continue;
      const show = el.getAttribute("data-f-show");
      if (show) setShown(el, run(code(show), sig, setSig));
      const text = el.getAttribute("data-f-text");
      if (text) setText(el, run(code(text), sig, setSig));
      const attr = el.getAttribute("data-f-attr");
      if (attr) for (const [name, ops] of Object.entries(code(attr))) setAttr(el, name, run(ops, sig, setSig));
      const bind = el.getAttribute("data-f-bind");
      if (bind) for (const [prop, id] of Object.entries(code(bind))) {
        if (prop === "checked") { if (el.checked !== !!sig[id]) el.checked = !!sig[id]; }
        else if (el.value !== String(sig[id] ?? "")) el.value = sig[id] ?? "";
      }
    }
    for (const push of pushers) push();
    for (const fn of watchers) fn();
  };
  const live = new Map();
  const hooks = () => {
    const seen = new Set();
    for (const el of root.querySelectorAll("[data-f-hook]")) {
      const def = hookDefs[el.getAttribute("data-f-hook")];
      if (!def) continue;
      seen.add(el);
      let h = live.get(el);
      if (h) {
        h.updated?.();
        continue;
      }
      const off = [];
      h = Object.assign(Object.create(def), {
        el,
        pushEvent,
        handleEvent: (n, fn) => {
          const l = (e) => fn(e.detail);
          root.addEventListener("fletch:event:" + n, l);
          off.push(() => root.removeEventListener("fletch:event:" + n, l));
        },
        _off: off,
      });
      live.set(el, h);
      h.mounted?.();
    }
    for (const [el, h] of live) {
      if (seen.has(el)) continue;
      live.delete(el);
      for (const f of h._off) f();
      h.destroyed?.();
    }
  };
  rescans.add(hooks);
  const pushEvent = (n, p, cb) => {
    const ref = ++st.ref;
    if (cb) cb(ref);
    send({ t: "push", ref, n, p });
  };
  const emit = (events) => {
    for (const [n, p] of events || []) root.dispatchEvent(new CustomEvent("fletch:event:" + n, { detail: p, bubbles: true }));
  };

  const signals = (patch) => {
    for (const id in patch || {}) {
      if (patch[id] === null) delete sig[id];
      else sig[id] = patch[id];
    }
  };
  signals(JSON.parse(root.dataset.fSig || "{}"));
  bindings();

  // SSE+POST events go out one at a time so the server sees them in order.
  // Events sent while no transport is open wait in st.w, up to 32, and go
  // out after the next join.
  const send = (m) => {
    if (st.ws && st.ws.readyState === 1) return st.ws.send(JSON.stringify(m));
    if (m.t === "ping") return;
    if (!st.c) return st.w.length < 32 ? st.w.push(m) : lost(m.ref, "too many events before connect");
    const es = st.es;
    m.c = st.c;
    const post = () => fetch(target(), { method: "POST", credentials: cred, headers: hdrs({ "Content-Type": "application/json" }), body: JSON.stringify(m) })
      .then((r) => { if (!r.ok) drop(es); }, () => drop(es));
    st.q = st.q ? st.q.then(post) : post();
  };

  // Optimistic ops by event ref. The server answers an event with a diff
  // that carries "err" when the action failed.
  const pending = new Map();
  const settle = (ref) => {
    for (const [r, p] of pending) if (p.acked && r !== ref) pending.delete(r);
  };

  // calls holds the resolve and reject of each root.fletch.call by ref.
  const calls = new Map();
  const settleCall = (ref, i, v) => {
    const c = calls.get(ref);
    if (c) {
      calls.delete(ref);
      c[i](v);
    }
  };

  const fail = (e) => {
    settleCall(e.ref, 1, e.d);
    const p = pending.get(e.ref);
    if (p) {
      rollback(sig, p.snap, p.server);
      pending.delete(e.ref);
      bindings();
    }
    root.dispatchEvent(new CustomEvent("fletch:error", { detail: e }));
  };
  // W6014 is the client's own code for an event the server never answered.
  const lost = (ref, msg) => fail({ t: "err", ref, d: { code: "W6014", msg } });
  const flush = () => { for (const m of st.w.splice(0)) send(m); };
  // cut rejects the calls sent on a transport that closed: their answer
  // would have come on it. Queued calls wait for the next one.
  const cut = () => {
    const q = new Set(st.w.map((m) => m.ref));
    for (const r of [...calls.keys()]) if (!q.has(r)) lost(r, "connection lost");
  };

  const frame = (f) => {
    switch (f.t) {
      case "mount":
      case "diff": {
        if (f.t === "mount") {
          pending.clear();
          store()?.removeItem(guard);
          state(f.stale ? "stale" : "live");
          if (f.stale) root.dispatchEvent(new CustomEvent("fletch:skew", { detail: f }));
        } else if (f.t === "diff" && root.dataset.fState === "stale") state("live");
        if (f.sid) st.sid = f.sid;
        settle(f.ref);
        st.fp = apply(root, f.d, st.fp);
        st.last = f.seq;
        signals(f.d.sig);
        const p = pending.get(f.ref);
        if (p) {
          p.acked = true;
          for (const id in f.d.sig || {}) p.server.add(id);
        }
        bindings();
        hooks();
        emit(f.e);
        if (f.err) fail({ t: "err", ref: f.ref, d: f.err });
        else settleCall(f.ref, 0);
        break;
      }
      case "redirect":
        if (navigable(f.to)) location.assign(f.to);
        break;
      case "resume":
        for (const x of f.frames) frame(x);
        st.last = f.seq;
        break;
      case "err":
        if (f.d?.code === "W6015") return mismatch(f.d);
        fail(f);
        break;
    }
  };

  // recovery is what a reconnect sends so a remounted session can restore
  // client state: every signal and the named form controls.
  const recovery = (join) => {
    join.sig = {};
    for (const id in sig) join.sig[id] = sig[id];
    join.form = {};
    for (const el of root.querySelectorAll("input[name],select[name],textarea[name]")) {
      if (el.type === "password" || el.type === "file" || (el.type === "checkbox" || el.type === "radio") && !el.checked) continue;
      join.form[el.name] = el.value;
    }
  };

  const join = () => {
    const j = { t: "join", sid: st.sid, fp: st.fp, url: here() };
    if (proto) j.v = Number(proto);
    if (!st.sid) j.shell = true;
    if (st.last) j.last = st.last;
    recovery(j);
    return j;
  };
  const retry = () => st.dead || (state("offline"), setTimeout(connect, Math.min(5000, 200 * 2 ** st.retry++)));

  const ws = () => {
    const ws = new WebSocket(abs ? abs.replace(/^http/i, "ws") : (location.protocol === "https:" ? "wss://" : "ws://") + location.host + target());
    let opened = false;
    st.ws = ws;
    ws.onopen = () => {
      opened = true;
      st.retry = 0;
      ws.send(JSON.stringify(join()));
      flush();
    };
    ws.onmessage = (m) => frame(JSON.parse(m.data));
    ws.onclose = () => {
      if (st.ws !== ws) return;
      st.ws = null;
      cut();
      if (!opened && mode !== "ws") st.sse = true;
      retry();
    };
  };

  // drop ends the SSE stream s, unless a newer one replaced it, and
  // reconnects with a fresh join carrying the current sid and seq.
  const drop = (s) => {
    if (!s || st.es !== s) return;
    s.abort();
    st.es = st.c = st.q = null;
    cut();
    retry();
  };
  // sse POSTs the join and reads the reply as an event stream, so the
  // signed sid and recovery state never appear in a URL.
  const sse = () => {
    const s = new AbortController();
    st.es = s;
    fetch(target(), { method: "POST", credentials: cred, signal: s.signal, headers: hdrs({ Accept: "text/event-stream", "Content-Type": "application/json" }), body: JSON.stringify(join()) })
      .then(async (r) => {
        if (!r.ok) {
          // A refused join answers its error frame, such as W0404 from Mount.
          const d = /^data: (.*)$/m.exec(await r.text());
          if (d && st.es === s) frame(JSON.parse(d[1]));
          throw 0;
        }
        const rd = r.body.pipeThrough(new TextDecoderStream()).getReader();
        let buf = "";
        for (;;) {
          const { value, done } = await rd.read();
          if (done) throw 0;
          const ev = (buf + value).split("\n\n");
          buf = ev.pop();
          for (const e of ev) {
            const d = /^data: (.*)$/m.exec(e);
            if (!d || st.es !== s) continue;
            const f = JSON.parse(d[1]);
            if (f.t === "open") {
              st.c = f.c;
              st.retry = 0;
              flush();
            } else frame(f);
          }
        }
      })
      .catch(() => drop(s));
  };
  const connect = () => st.dead || (state("connecting"), st.sse ? sse() : ws());

  for (const type of EVENTS) {
    root.addEventListener(type, (ev) => {
      const bound = (type === "input" || type === "change") && ev.target.getAttribute && ev.target.getAttribute("data-f-bind");
      if (bound) {
        for (const [prop, id] of Object.entries(code(bound))) sig[id] = prop === "checked" ? ev.target.checked : ev.target.value;
        bindings();
      }
      const el = ev.target.closest && ev.target.closest("[data-f-" + type + "],[data-f-" + type + "-op]");
      if (!el || !root.contains(el)) return;
      const mods = (el.getAttribute("data-f-" + type + "-mod") || "").split(" ").filter(Boolean);
      if (!modsMatch(mods, ev, el)) return;
      if (type === "submit" || mods.includes("prevent")) ev.preventDefault();
      if (mods.includes("stop")) ev.stopPropagation();
      const op = el.getAttribute("data-f-" + type + "-op");
      const h = el.getAttribute("data-f-" + type);
      const snap = op ? runOptimistic(code(op), sig, setSig) : new Map();
      if (op) bindings();
      if (!h) return;
      const m = { t: "evt", ref: ++st.ref, h };
      if (type === "submit") m.form = formPayload(new FormData(el));
      const ids = new Set(snap.keys());
      for (const b of [el, ...el.querySelectorAll("[data-f-bind]")]) {
        const j = b.getAttribute("data-f-bind");
        if (j) for (const id of Object.values(code(j))) ids.add(id);
      }
      if (ids.size) {
        m.sig = {};
        for (const id of ids) m.sig[id] = sig[id] ?? null;
      }
      const state = {};
      for (const id in sig) if (!ids.has(Number(id))) state[id] = sig[id];
      if (Object.keys(state).length) m.state = state;
      if (snap.size) pending.set(m.ref, { snap, server: new Set(), acked: false });
      send(m);
    });
  }

  // <island> compiles to an element with data-f-island, data-f-src (the
  // .wasm URL), data-f-load (eager, visible, or interaction), and data-f-sigs
  // ("name:id" pairs). visible and interaction watch the element's parent.
  for (const el of root.querySelectorAll("[data-f-island]")) {
    const src = el.getAttribute("data-f-src");
    if (!src) continue;
    const ids = {};
    for (const part of (el.getAttribute("data-f-sigs") || "").split(" ")) {
      const at = part.indexOf(":");
      if (at > 0) ids[part.slice(0, at)] = Number(part.slice(at + 1));
    }
    let once;
    const go = () => once || (once = island(src, ids, sig, (id, v) => { sig[id] = v; bindings(); })
      .then((push) => { pushers.push(push); push(); }, (e) => root.dispatchEvent(new CustomEvent("fletch:error", { detail: e }))));
    const host = el.parentElement || el;
    const load = el.getAttribute("data-f-load");
    if (load === "visible" && typeof IntersectionObserver !== "undefined") {
      new IntersectionObserver((es, o) => es.some((e) => e.isIntersecting) && (o.disconnect(), go())).observe(host);
    } else if (load === "interaction") {
      for (const type of ["pointerdown", "focusin", "keydown", "input"]) host.addEventListener(type, go, { once: true });
    } else go();
  }
  hooks();
  // root.fletch is the API of this root for scripts beside the runtime,
  // such as the $fletch Alpine plugin: sig is the signal store by id, set
  // writes one signal and re-runs bindings, watch(fn) calls fn after every
  // bindings run until the returned function is called, push sends a named
  // event to HandleEvent, and call does too and returns a Promise that
  // settles with the server's answer. Fletch.onBoot functions get each root
  // once its API is set.
  root.fletch = {
    sig,
    push: (n, p) => { pushEvent(n, p); },
    call: (n, p) => new Promise((resolve, reject) => pushEvent(n, p, (ref) => calls.set(ref, [resolve, reject]))),
    set: (id, v) => { sig[id] = v; bindings(); },
    watch: (fn) => (watchers.add(fn), () => watchers.delete(fn)),
  };
  for (const fn of (Fletch.onBoot ||= new Set())) fn(root);
  if (!st.sid && !endpoint) return st;
  setInterval(() => send({ t: "ping" }), 25000);
  connect();
  return st;
}

if (typeof document !== "undefined") {
  for (const root of document.querySelectorAll("[data-f-live]")) boot(root);
}
