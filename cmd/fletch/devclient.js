(() => {
  if (window.__fletchDev) return;
  window.__fletchDev = true;
  const es = new EventSource("/_fletch/dev");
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
  es.addEventListener("css", (e) => swapCSS(JSON.parse(e.data).paths));
  es.addEventListener("statics", (e) => patchText(JSON.parse(e.data).patches));
  es.addEventListener("reload", () => location.reload());
  es.addEventListener("error", (e) => { if (e.data) location.reload(); });
})();
