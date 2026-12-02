"use strict";

// Every value from the app is set with textContent or an attribute, never
// parsed as HTML; sent mail's HTML is shown only in a sandboxed iframe.

const state = { panels: [], active: "", requests: [], mailSel: 0, timer: 0 };

function el(tag, attrs, ...kids) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") n.className = v;
    else if (k === "text") n.textContent = v;
    else if (k.startsWith("on")) n.addEventListener(k.slice(2), v);
    else n.setAttribute(k, v === true ? "" : v);
  }
  for (const k of kids.flat(Infinity)) {
    if (k === undefined || k === null || k === false) continue;
    n.append(k instanceof Node ? k : document.createTextNode(String(k)));
  }
  return n;
}

async function api(name) {
  const res = await fetch("/api/" + name, { cache: "no-store" });
  const body = await res.json();
  if (!res.ok) throw new Error(body && body.error ? body.error : res.statusText);
  return body;
}

function link(href, text) {
  return href ? el("a", { href, target: "_blank", rel: "noopener" }, text || href) : text;
}

function table(headers, rows) {
  return el("div", { class: "table-wrap" },
    el("table", {},
      el("thead", {}, el("tr", {}, headers.map((h) => el("th", { scope: "col" }, h)))),
      el("tbody", {}, rows)));
}

function empty(text) { return el("p", { class: "empty" }, text); }

function statusClass(code) { return "mono s" + String(code).charAt(0); }

function bytes(n) {
  if (n < 1024) return n + " B";
  if (n < 1048576) return (n / 1024).toFixed(1) + " KiB";
  return (n / 1048576).toFixed(1) + " MiB";
}

function duration(s) {
  const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), sec = s % 60;
  return (h ? h + "h " : "") + (h || m ? m + "m " : "") + sec + "s";
}

function searchBox(label, onInput) {
  return el("input", { type: "search", placeholder: label, "aria-label": label, oninput: (e) => onInput(e.target.value.toLowerCase()) });
}

const render = {
  async overview(main) {
    const o = await api("overview");
    document.getElementById("app-name").textContent = o.app + " · " + o.version;
    const stat = (k, v) => el("div", { class: "stat" }, el("div", { class: "k" }, k), el("div", { class: "v" }, v));
    const subs = Object.entries(o.subsystems || {}).sort(([a], [b]) => a.localeCompare(b));
    main.append(
      el("h1", {}, "Overview"),
      el("p", { class: "lede" }, "Running in ", el("strong", {}, o.mode), " mode since ", new Date(o.started).toLocaleTimeString(), "."),
      el("div", { class: "grid" },
        stat("App", link(o.app_url, o.app_url)),
        stat("Uptime", duration(o.uptime_seconds)),
        stat("Fletch", o.version),
        stat("Go", o.go_version),
        stat("Goroutines", o.goroutines),
        stat("Heap in use", bytes(o.memory.heap_alloc_bytes)),
        stat("Routes", o.routes + (o.live_pages ? " (" + o.live_pages + " live)" : "")),
        stat("Commands", o.commands),
        stat("Database", o.database),
        stat("Requests seen", o.requests)),
      el("h2", {}, "Subsystems"),
      table(["Subsystem", "Provider", "Settings"], subs.map(([name, s]) =>
        el("tr", {},
          el("td", {}, name),
          el("td", { class: "mono" }, s.provider || ""),
          el("td", { class: "mono muted wrap" }, Object.entries(s.settings || {}).map(([k, v]) => k + "=" + v).join("  "))))));
  },

  async routes(main) {
    const routes = await api("routes");
    const body = el("tbody");
    const draw = (q) => {
      body.replaceChildren(...routes
        .filter((r) => !q || (r.method + " " + r.path + " " + (r.name || "") + " " + r.kind).toLowerCase().includes(q))
        .map((r) => el("tr", {},
          el("td", { class: "mono m" }, r.method || "*"),
          el("td", { class: "mono" }, r.link ? link(r.link, r.path) : r.path),
          el("td", { class: "mono" }, r.name || ""),
          el("td", {}, el("span", { class: "tag" + (r.kind === "live" ? " live" : "") }, r.kind)),
          el("td", { class: "mono muted" }, r.handler || ""))));
    };
    draw("");
    main.append(
      el("h1", {}, "Routes"),
      el("p", { class: "lede" }, (() => {
        const mounts = routes.filter((r) => r.kind === "mount").length;
        return (routes.length - mounts) + " routes" + (mounts ? " and " + mounts + " mounts" : "") + ". GET routes without parameters link to the app.";
      })()),
      el("div", { class: "tools" }, searchBox("Filter routes", draw)),
      el("div", { class: "table-wrap" }, el("table", {},
        el("thead", {}, el("tr", {}, ["Method", "Path", "Name", "Kind", "Handler"].map((h) => el("th", { scope: "col" }, h)))),
        body)));
  },

  async requests(main) {
    state.requests = await api("requests");
    const body = el("tbody", { id: "req-body" });
    let filter = "";
    const row = (r) => el("tr", {},
      el("td", { class: "mono muted" }, new Date(r.time).toLocaleTimeString()),
      el("td", { class: "mono m" }, r.method),
      el("td", { class: "mono" }, r.path),
      el("td", { class: statusClass(r.status) }, r.status),
      el("td", { class: "mono" }, r.duration_ms < 1 ? Math.round(r.duration_ms * 1000) + " µs" : r.duration_ms.toFixed(1) + " ms"),
      el("td", { class: "mono muted" }, bytes(r.bytes)),
      el("td", { class: "error" }, r.error || ""));
    const draw = () => body.replaceChildren(...state.requests
      .filter((r) => !filter || (r.method + " " + r.path + " " + r.status).toLowerCase().includes(filter))
      .map(row));
    state.addRequest = (r) => {
      if (!filter || (r.method + " " + r.path + " " + r.status).toLowerCase().includes(filter)) body.prepend(row(r));
      while (body.children.length > 200) body.lastChild.remove();
    };
    draw();
    main.append(
      el("h1", {}, "Requests"),
      el("p", { class: "lede" }, "The latest 200 requests to the app, newest first. New ones appear as they finish."),
      el("div", { class: "tools" }, searchBox("Filter requests", (q) => { filter = q; draw(); })),
      el("div", { class: "table-wrap" }, el("table", {},
        el("thead", {}, el("tr", {}, ["Time", "Method", "Path", "Status", "Duration", "Size", "Error"].map((h) => el("th", { scope: "col" }, h)))),
        body)));
  },

  async jobs(main) {
    const j = await api("jobs");
    main.append(el("h1", {}, "Jobs"),
      el("p", { class: "lede" }, "Queue ", el("code", {}, j.provider), ". Workers ",
        j.settings && j.settings.workers_running === "true" ? "are running in this process." :
          j.settings && j.settings.workers_enabled === "true" ? "start with the app." : "are off in this process."));
    if (j.summary) {
      const stat = (k, v) => el("div", { class: "stat" }, el("div", { class: "k" }, k), el("div", { class: "v" }, v));
      main.append(el("div", { class: "grid" }, stat("Pending", j.summary.pending), stat("Delayed", j.summary.delayed), stat("Dead", j.summary.dead)));
    }
    main.append(el("h2", {}, "Handlers"));
    if (!j.listed) main.append(empty("This queue provider cannot list its handlers."));
    else if (!j.handlers.length) main.append(empty("No job handlers are registered. Add one with quiver.Handle."));
    else main.append(table(["Job kind"], j.handlers.map((k) => el("tr", {}, el("td", { class: "mono" }, k)))));
    main.append(el("h2", {}, "Schedules"));
    if (j.listed && !j.schedules.length) main.append(empty("No periodic jobs. Add one with quiver.Every."));
    else if (j.schedules.length) main.append(table(["Name", "Schedule"], j.schedules.map((s) =>
      el("tr", {}, el("td", { class: "mono" }, s.name), el("td", { class: "mono" }, s.spec)))));
  },

  async mail(main) {
    const m = await api("mail");
    main.append(el("h1", {}, "Mail"));
    if (!m.inbox) {
      main.append(empty("The mailer is " + m.provider + ", which delivers mail for real, so there is no dev inbox. The default mailer, mail.Outbox, keeps sent mail here instead."));
      return;
    }
    main.append(el("p", { class: "lede" }, "Mail the app sent to the dev outbox. Nothing here was delivered."));
    if (!m.messages.length) {
      main.append(empty("No mail sent yet."));
      return;
    }
    if (!m.messages.some((x) => x.id === state.mailSel)) state.mailSel = m.messages[0].id;
    const detail = el("div", { class: "msg" });
    const list = el("ul", { "aria-label": "Messages" });
    const show = (msg) => {
      state.mailSel = msg.id;
      for (const b of list.querySelectorAll("button")) b.setAttribute("aria-pressed", String(b.dataset.id === String(msg.id)));
      const rows = [["From", msg.from], ["To", (msg.to || []).join(", ")], ["Cc", (msg.cc || []).join(", ")], ["Bcc", (msg.bcc || []).join(", ")], ["Subject", msg.subject]]
        .concat(Object.entries(msg.headers || {}))
        .filter(([, v]) => v);
      detail.replaceChildren(...[
        el("dl", {}, rows.map(([k, v]) => [el("dt", {}, k), el("dd", {}, v)])),
        msg.html ? [el("h2", {}, "HTML"), el("iframe", { sandbox: "", title: "HTML body of " + (msg.subject || "the message"), srcdoc: msg.html })] : null,
        msg.text ? [el("h2", {}, "Text"), el("pre", {}, msg.text)] : null,
      ].flat().filter(Boolean));
    };
    for (const msg of m.messages) {
      list.append(el("li", {}, el("button", { "data-id": msg.id, "aria-pressed": "false", onclick: () => show(msg) },
        el("div", { class: "subj" }, msg.subject || "(no subject)"),
        el("div", { class: "to" }, "to " + (msg.to || []).concat(msg.cc || []).join(", ")))));
    }
    main.append(el("div", { class: "mail" }, list, detail));
    show(m.messages.find((x) => x.id === state.mailSel));
  },

  async commands(main) {
    const cmds = await api("commands");
    main.append(el("h1", {}, "Commands"),
      el("p", { class: "lede" }, "Run one with ", el("code", {}, "fletch <command>"), " or the app binary."));
    if (!cmds.length) { main.append(empty("No commands.")); return; }
    main.append(table(["Command", "Usage", "Summary", "Flags"], cmds.map((c) => el("tr", {},
      el("td", { class: "mono m" }, c.name, c.builtin ? el("span", { class: "tag" }, " built-in") : null, c.hidden ? el("span", { class: "tag" }, " hidden") : null),
      el("td", { class: "mono" }, c.usage),
      el("td", {}, c.summary || ""),
      el("td", { class: "mono muted" }, (c.flags || []).map((f) => el("div", {}, "--" + f.name + (f.type === "bool" ? "" : " " + f.type) + (f.default ? " (" + f.default + ")" : ""))))))));
  },

  async generic(main, panel) {
    const data = await api(panel.id);
    main.append(el("h1", {}, panel.title));
    if (Array.isArray(data) && data.length && data.every((x) => x && typeof x === "object" && !Array.isArray(x))) {
      const cols = [...new Set(data.flatMap((x) => Object.keys(x)))];
      main.append(table(cols, data.map((x) => el("tr", {}, cols.map((c) =>
        el("td", { class: "mono" }, typeof x[c] === "object" && x[c] !== null ? JSON.stringify(x[c]) : x[c] ?? ""))))));
    } else if (Array.isArray(data) && !data.length) {
      main.append(empty("Nothing to show."));
    } else {
      main.append(el("pre", {}, JSON.stringify(data, null, 2)));
    }
  },
};

async function show(id) {
  const panel = state.panels.find((p) => p.id === id) || state.panels[0];
  if (!panel) return;
  state.active = panel.id;
  state.addRequest = null;
  clearInterval(state.timer);
  for (const a of document.querySelectorAll("#nav a")) {
    if (a.dataset.id === panel.id) a.setAttribute("aria-current", "page");
    else a.removeAttribute("aria-current");
  }
  const main = document.getElementById("main");
  const next = el("div");
  try {
    await (render[panel.id] ? render[panel.id](next) : render.generic(next, panel));
  } catch (err) {
    next.replaceChildren(el("h1", {}, panel.title), el("p", { class: "empty error" }, "Could not load this panel: " + err.message));
  }
  if (state.active !== panel.id) return;
  main.replaceChildren(next);
  if (panel.id === "overview") state.timer = setInterval(() => { if (state.active === "overview") refresh(); }, 5000);
}

async function refresh() {
  const main = document.getElementById("main");
  const scroll = window.scrollY;
  const next = el("div");
  const panel = state.panels.find((p) => p.id === state.active);
  try {
    await (render[panel.id] ? render[panel.id](next) : render.generic(next, panel));
  } catch { return; }
  if (state.active !== panel.id) return;
  main.replaceChildren(next);
  window.scrollTo(0, scroll);
}

function connect() {
  const conn = document.getElementById("conn");
  const label = conn.querySelector(".label");
  const es = new EventSource("/api/events");
  es.addEventListener("hello", () => { conn.className = "conn live"; label.textContent = "live"; });
  es.addEventListener("request", (e) => {
    const r = JSON.parse(e.data);
    state.requests.unshift(r);
    state.requests.length = Math.min(state.requests.length, 200);
    const badge = document.querySelector('#nav a[data-id="requests"] .badge');
    if (badge) badge.textContent = String(r.id);
    if (state.active === "requests" && state.addRequest) state.addRequest(r);
  });
  es.addEventListener("mail", (e) => {
    const badge = document.querySelector('#nav a[data-id="mail"] .badge');
    if (badge) badge.textContent = String(JSON.parse(e.data).count);
    if (state.active === "mail") refresh();
  });
  es.onerror = () => { conn.className = "conn down"; label.textContent = "reconnecting"; };
}

async function main() {
  state.panels = await (await fetch("/api/panels", { cache: "no-store" })).json();
  document.getElementById("nav").replaceChildren(...state.panels.map((p) =>
    el("li", {}, el("a", { href: "#" + p.id, "data-id": p.id }, el("span", {}, p.title), el("span", { class: "badge" })))));
  window.addEventListener("hashchange", () => show(location.hash.slice(1)));
  connect();
  api("overview").then((o) => { document.getElementById("app-name").textContent = o.app + " · " + o.version; }, () => {});
  await show(location.hash.slice(1) || "overview");
}

main();
