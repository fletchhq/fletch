/* $fletch: an Alpine magic that talks to the nearest Live root ([data-f-live]). See docs/alpine.md. */
(() => {
  const Fletch = (globalThis.Fletch ||= {});

  // ready resolves with the root's runtime API once the Live runtime has
  // booted it; Alpine may start first.
  const waiting = new Map();
  (Fletch.onBoot ||= new Set()).add((root) => {
    for (const resolve of waiting.get(root) || []) resolve(root.fletch);
    waiting.delete(root);
  });
  const ready = (root) =>
    root.fletch
      ? Promise.resolve(root.fletch)
      : new Promise((resolve) => waiting.set(root, [...(waiting.get(root) || []), resolve]));

  const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);

  // signalId finds a signal by its Go field name, case-insensitively, as
  // Crest's $name does.
  const signalId = (root, name) => {
    const ids = JSON.parse(root.dataset.fSignals || "null");
    if (!ids) throw new Error("$fletch.signal: this Live root has no signal names; enable them with fletch.WithAlpine or live.WithSignalNames");
    const key = Object.keys(ids).find((k) => k.toLowerCase() === String(name).toLowerCase());
    if (key === undefined) throw new Error("$fletch.signal: no signal " + name + "; this view has " + (Object.keys(ids).join(", ") || "none"));
    return ids[key];
  };

  const current = (root, id) => (root.fletch ? root.fletch.sig[id] : JSON.parse(root.dataset.fSig || "{}")[id]);

  function plugin(Alpine) {
    Alpine.magic("fletch", (el, { cleanup }) => {
      const root = el.closest("[data-f-live]");
      const need = () => {
        if (!root) throw new Error("$fletch: the element is not inside a Live root ([data-f-live])");
        return root;
      };
      return {
        root,
        // push sends a named event to the view's HandleEvent.
        push(name, payload) {
          ready(need()).then((api) => api.push(name, payload));
        },
        // call is push that settles when the server has answered: it
        // resolves after the diff is applied, or rejects with the error
        // ({ code, msg, field }) when HandleEvent failed.
        call(name, payload) {
          return ready(need())
            .then((api) => api.call(name, payload))
            .then(
              () => undefined,
              (d) => Promise.reject(Object.assign(new Error(d?.msg || "fletch: call failed"), d)),
            );
        },
        // on receives the view's PushEvent(name, ...) payloads until the
        // element is torn down. It returns nothing: Alpine calls a function
        // an x-init expression returns, which would unsubscribe at once.
        on(name, fn) {
          const r = need();
          const listener = (e) => fn(e.detail);
          r.addEventListener("fletch:event:" + name, listener);
          cleanup(() => r.removeEventListener("fletch:event:" + name, listener));
        },
        // signal entangles an Alpine property with a Live signal: use it as
        // a data value, x-data="{ open: $fletch.signal('Open') }". Writes go
        // to the client signal store, as bind: does; the server sees a
        // Shared signal with the next event.
        signal(name) {
          const r = need();
          const id = signalId(r, name);
          const initial = current(r, id);
          const box = Alpine.reactive({ v: initial });
          let unwatch = () => {};
          let gone = false;
          ready(r).then((api) => {
            if (gone) return;
            if (same(box.v, initial)) box.v = api.sig[id];
            else api.set(id, box.v);
            unwatch = api.watch(() => {
              if (!same(box.v, api.sig[id])) box.v = api.sig[id];
            });
          });
          cleanup(() => {
            gone = true;
            unwatch();
          });
          return Alpine.interceptor((_, get, set) => {
            const release = Alpine.entangle(
              {
                get: () => box.v,
                set: (v) => {
                  box.v = v;
                  if (r.fletch && !same(r.fletch.sig[id], v)) r.fletch.set(id, v);
                },
              },
              { get, set },
            );
            cleanup(release);
            return box.v;
          })();
        },
      };
    });
  }

  Fletch.alpine = plugin;
  if (globalThis.Alpine) globalThis.Alpine.plugin(plugin);
  else document.addEventListener("alpine:init", () => globalThis.Alpine?.plugin(plugin), { once: true });
})();
