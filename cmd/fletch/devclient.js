(() => {
  if (window.__fletchDev) return;
  window.__fletchDev = true;

  // Console output, uncaught errors, and unhandled rejections go to
  // fletch dev in batches, where the browser_logs tool reads them.
  const logQueue = [];
  let logTimer = 0;
  const flushLogs = () => {
    clearTimeout(logTimer);
    logTimer = 0;
    if (!logQueue.length) return;
    const body = JSON.stringify(logQueue.splice(0, 50));
    fetch("/_fletch/dev/browser-logs", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body,
      keepalive: body.length < 60000,
    }).catch(() => {});
    if (logQueue.length) logTimer = setTimeout(flushLogs, 250);
  };
  const pushLog = (entry) => {
    entry.url = location.href;
    logQueue.push(entry);
    if (logQueue.length > 200) logQueue.splice(0, logQueue.length - 200);
    if (!logTimer) logTimer = setTimeout(flushLogs, 250);
  };
  const show = (v) => {
    if (typeof v === "string") return v;
    if (v instanceof Error) return String(v);
    try {
      const s = JSON.stringify(v);
      return s === undefined ? String(v) : s;
    } catch {
      return String(v);
    }
  };
  for (const level of ["log", "info", "warn", "error", "debug"]) {
    const original = console[level];
    if (typeof original !== "function") continue;
    console[level] = function (...args) {
      try {
        const err = args.find((a) => a instanceof Error);
        pushLog({ kind: "console", level, message: args.map(show).join(" ").slice(0, 4096), stack: err ? String(err.stack || "") : "" });
      } catch {}
      return original.apply(this, args);
    };
  }
  addEventListener("error", (e) => {
    if (!(e instanceof ErrorEvent)) return;
    pushLog({
      kind: "error",
      level: "error",
      message: e.message,
      source: e.filename ? `${e.filename}:${e.lineno}:${e.colno}` : "",
      stack: e.error && e.error.stack ? String(e.error.stack) : "",
    });
  });
  addEventListener("unhandledrejection", (e) => {
    const r = e.reason;
    pushLog({
      kind: "unhandledrejection",
      level: "error",
      message: r instanceof Error ? r.message : show(r),
      stack: r instanceof Error ? String(r.stack || "") : "",
    });
  });
  addEventListener("pagehide", flushLogs);
  const swapCSS = (paths) => {
    const stamp = Date.now();
    for (const link of document.querySelectorAll('link[rel="stylesheet"]')) {
      const url = new URL(link.href, location.href);
      if (url.origin !== location.origin) continue;
      const name = url.pathname.replace(/^\/assets\//, "");
      if (paths && paths.length && !paths.includes(name)) continue;
      url.searchParams.set("fletch-dev", stamp);
      const next = link.cloneNode();
      next.href = url.toString();
      next.onload = () => link.remove();
      link.after(next);
    }
  };
  const RAW = /^(SCRIPT|STYLE|TEXTAREA)$/;
  const patchText = (patches) => {
    const walk = document.createTreeWalker(document.documentElement, NodeFilter.SHOW_TEXT);
    const nodes = [];
    while (walk.nextNode()) if (!RAW.test(walk.currentNode.parentNode.nodeName)) nodes.push(walk.currentNode);
    for (const p of patches || []) {
      for (const n of nodes) {
        if (p.whole ? n.data === p.from : n.data.includes(p.from)) n.data = p.whole ? p.to : n.data.split(p.from).join(p.to);
      }
    }
  };
  const apply = (type, data) => {
    if (type === "css") swapCSS(JSON.parse(data).paths);
    else if (type === "statics") patchText(JSON.parse(data).patches);
    else location.reload();
  };

  // HTTP/1.1 allows 6 sockets per origin across all tabs, and an event
  // stream holds one for good. So one tab per origin, the holder of the
  // lock, keeps the only stream and relays its events to the other tabs.
  const shared = "BroadcastChannel" in window && "locks" in navigator;
  const listen = (channel) => {
    const es = new EventSource("/_fletch/dev");
    for (const type of ["css", "statics", "reload", "error"]) {
      es.addEventListener(type, (e) => {
        if (e.data === undefined) return; // a connection error; EventSource retries
        if (channel) channel.postMessage({ type, data: e.data });
        apply(type, e.data);
      });
    }
    return es;
  };

  // The channel opens at once, so a tab still loading gets the events the
  // stream holder relays; only the stream itself waits for load.
  let channel = null;
  const subscribe = () => {
    if (!shared || channel) return;
    channel = new BroadcastChannel("fletch-dev");
    channel.onmessage = (e) => apply(e.data.type, e.data.data);
  };

  let session = null;
  let timer = 0;
  const start = () => {
    clearTimeout(timer);
    subscribe();
    if (session) return;
    const s = (session = { es: null, abort: null, release: null });
    if (!shared) {
      s.es = listen(null);
      return;
    }
    s.abort = new AbortController();
    navigator.locks
      .request("fletch-dev-sse", { signal: s.abort.signal }, () => {
        if (session !== s) return;
        s.es = listen(channel);
        return new Promise((resolve) => (s.release = resolve));
      })
      .catch((err) => {
        if (err.name !== "AbortError" && session === s && !s.es) s.es = listen(null);
      });
  };
  const stop = () => {
    clearTimeout(timer);
    if (channel) channel.close();
    channel = null;
    const s = session;
    session = null;
    if (!s) return;
    if (s.abort) s.abort.abort();
    if (s.es) s.es.close();
    if (s.release) s.release();
  };
  // Start after the page's own CSS, scripts, and images have their sockets.
  const schedule = () => {
    subscribe();
    if (document.readyState === "complete") start();
    else timer = setTimeout(start, 2000);
  };

  addEventListener("load", start);
  addEventListener("pageshow", schedule);
  addEventListener("pagehide", stop);
  addEventListener("beforeunload", () => {
    stop();
    // Another handler may cancel the navigation and keep this page.
    timer = setTimeout(start, 3000);
  });
  schedule();
})();
