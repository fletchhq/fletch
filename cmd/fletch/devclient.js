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
  es.addEventListener("css", (e) => swapCSS(JSON.parse(e.data).paths));
  es.addEventListener("reload", () => location.reload());
  es.addEventListener("error", (e) => { if (e.data) location.reload(); });
})();
