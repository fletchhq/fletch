// Fletch Live runtime v0. Wire format: see live/wire.go.

const COMMENT = 8;
const ELEMENT = 1;
const ROW_OPEN = "<!--fr-->";
const ROW_CLOSE = "<!--/fr-->";
const EVENTS = ["click", "submit", "change", "input"];

const ESC = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&#34;", "'": "&#39;" };
export const esc = (s) => String(s).replace(/[&<>"']/g, (c) => ESC[c]);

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
    case "attr": return v === true ? " " + name : v === false || v == null ? "" : " " + name + '="' + esc(v) + '"';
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
        walk(n.firstChild, null);
      }
    }
  };
  walk(first, stop);
  return slots;
}

function clear(open, close) {
  while (open.nextSibling !== close) open.nextSibling.remove();
}

function insertHTML(before, html) {
  const t = document.createElement("template");
  t.innerHTML = html;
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
      clear(s.open, s.close);
      insertHTML(s.close, renderScope(tpls, v.t, v));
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
    old.forEach((r, j) => { if (!used.has(j)) for (const n of rangeNodes(r)) n.remove(); });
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
      root.innerHTML = renderScope(tpls, d.fp, d);
      return d.fp;
    }
    patchScope(scan(root.firstChild, null), d);
    return d.fp || fp;
  };
}

export function boot(root) {
  const tpls = {};
  const apply = patcher(tpls);
  const sig = [];
  const ops = new Map();
  const code = (s) => { if (!ops.has(s)) ops.set(s, JSON.parse(s)); return ops.get(s); };
  const st = { sid: root.dataset.fSid, fp: root.dataset.fFp, last: 0, ref: 0, retry: 0, ws: null };

  const setSig = (id, v) => { sig[id] = v; };
  const bindings = () => {
    for (const el of root.querySelectorAll("[data-f-show]")) el.hidden = !run(code(el.getAttribute("data-f-show")), sig, setSig);
  };
  const signals = (patch) => {
    for (const id in patch || {}) {
      if (patch[id] === null) delete sig[id];
      else sig[id] = patch[id];
    }
  };
  signals(JSON.parse(root.dataset.fSig || "{}"));
  bindings();

  const send = (m) => { if (st.ws && st.ws.readyState === 1) st.ws.send(JSON.stringify(m)); };

  const frame = (f) => {
    switch (f.t) {
      case "mount":
      case "diff":
        st.fp = apply(root, f.d, st.fp);
        st.last = f.seq;
        signals(f.d.sig);
        bindings();
        break;
      case "resume":
        for (const x of f.frames) frame(x);
        st.last = f.seq;
        break;
      case "err":
        root.dispatchEvent(new CustomEvent("fletch:error", { detail: f }));
        break;
    }
  };

  const connect = () => {
    const ws = new WebSocket((location.protocol === "https:" ? "wss://" : "ws://") + location.host + location.pathname + location.search);
    st.ws = ws;
    ws.onopen = () => {
      st.retry = 0;
      const join = { t: "join", sid: st.sid, fp: st.fp, url: location.pathname + location.search };
      if (st.last) join.last = st.last;
      ws.send(JSON.stringify(join));
    };
    ws.onmessage = (m) => frame(JSON.parse(m.data));
    ws.onclose = () => {
      if (st.ws !== ws) return;
      st.ws = null;
      setTimeout(connect, Math.min(5000, 200 * 2 ** st.retry++));
    };
  };

  for (const type of EVENTS) {
    root.addEventListener(type, (ev) => {
      const el = ev.target.closest("[data-f-" + type + "],[data-f-" + type + "-op]");
      if (!el || !root.contains(el)) return;
      if (type === "submit") ev.preventDefault();
      const op = el.getAttribute("data-f-" + type + "-op");
      if (op) {
        run(code(op), sig, setSig);
        bindings();
      }
      const h = el.getAttribute("data-f-" + type);
      if (h) send({ t: "evt", ref: ++st.ref, h });
    });
  }
  setInterval(() => send({ t: "ping" }), 25000);
  connect();
  return st;
}

if (typeof document !== "undefined") {
  for (const root of document.querySelectorAll("[data-f-live]")) boot(root);
}
