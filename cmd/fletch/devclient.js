(() => {
  if (window.__fletchDev) return;
  window.__fletchDev = true;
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
