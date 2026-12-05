/* $fletch: an Alpine magic that talks to the nearest Live root ([data-f-live]), and fletchPrecognition: live form validation. See docs/alpine.md. */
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

  // precognition is the fletchPrecognition component: live validation of
  // the form it sits on (or contains) through Precognition requests to the
  // form's own route, one field at a time as the user types. It needs no
  // eval, so it runs on the CSP build:
  //
  //   <form method="post" action="/signup" x-data="fletchPrecognition">
  //     <input name="email" :aria-invalid="hasError('email')">
  //     <p x-show="hasError('email')" x-text="errors.email"></p>
  //
  // data-precognition-debounce (ms, default 300), -action, and -method on
  // the x-data element override the defaults.
  function precognition() {
    let form;
    let detach = () => {};
    let inflight = 0;
    const timers = new Map();
    const latest = new Map();
    return {
      errors: {},
      valid: {},
      touched: {},
      validating: false,
      init() {
        const el = this.$el;
        form = el.tagName === "FORM" ? el : el.querySelector("form") || el.closest("form");
        if (!form) throw new Error("fletchPrecognition: no form on, in, or around the element");
        const wait = Number(el.dataset.precognitionDebounce ?? 300);
        const schedule = (e) => {
          const name = e.target?.name;
          if (!name) return;
          this.touched[name] = true;
          clearTimeout(timers.get(name));
          timers.set(name, setTimeout(() => this.validate(name), wait));
        };
        const now = (e) => {
          const name = e.target?.name;
          if (!name || !this.touched[name]) return;
          clearTimeout(timers.get(name));
          this.validate(name);
        };
        form.addEventListener("input", schedule);
        form.addEventListener("change", schedule);
        form.addEventListener("focusout", now);
        detach = () => {
          form.removeEventListener("input", schedule);
          form.removeEventListener("change", schedule);
          form.removeEventListener("focusout", now);
          for (const t of timers.values()) clearTimeout(t);
        };
      },
      destroy() {
        detach();
      },
      hasError(name) {
        return Object.hasOwn(this.errors, name);
      },
      isValid(name) {
        return this.valid[name] === true;
      },
      isTouched(name) {
        return this.touched[name] === true;
      },
      touch(name) {
        this.touched[name] = true;
      },
      reset() {
        this.errors = {};
        this.valid = {};
        this.touched = {};
      },
      // validate sends one Precognition request for the named fields, or
      // for every field when given none, and resolves once the answer is
      // applied. An answer older than the field's latest request is
      // dropped. Any status but 204 and 422 leaves the state as it was and
      // dispatches fletch:precognition-error on the form.
      validate(...names) {
        const fields = names.flat().filter(Boolean);
        const el = this.$el;
        const method = (el.dataset.precognitionMethod || form.getAttribute("method") || "post").toUpperCase();
        let url = el.dataset.precognitionAction || form.action;
        const data = new FormData(form);
        let body;
        if (method === "GET" || method === "HEAD") url += (url.includes("?") ? "&" : "?") + new URLSearchParams(data);
        else body = form.enctype === "multipart/form-data" ? data : new URLSearchParams(data);
        const headers = { Precognition: "true", Accept: "application/json" };
        if (fields.length) headers["Precognition-Validate-Only"] = fields.join(",");
        const keys = fields.length ? fields : [...new Set([...data.keys()])];
        const ticket = {};
        for (const k of keys) latest.set(k, ticket);
        this.validating = ++inflight > 0;
        const done = () => {
          this.validating = --inflight > 0;
        };
        return fetch(url, { method, body, headers, credentials: "same-origin" })
          .then(async (res) => {
            const current = keys.filter((k) => latest.get(k) === ticket);
            if (res.status === 204) {
              for (const k of current) this.settle(k, null);
              return;
            }
            if (res.status === 422) {
              const errs = (await res.json()).errors || {};
              const lower = Object.fromEntries(Object.entries(errs).map(([k, v]) => [k.toLowerCase(), v]));
              for (const k of current) this.settle(k, lower[k.toLowerCase()]?.[0] ?? null);
              return;
            }
            form.dispatchEvent(new CustomEvent("fletch:precognition-error", { detail: { status: res.status, fields: keys } }));
          })
          .catch((error) => {
            form.dispatchEvent(new CustomEvent("fletch:precognition-error", { detail: { status: 0, error, fields: keys } }));
          })
          .finally(done);
      },
      settle(name, msg) {
        if (msg === null) {
          delete this.errors[name];
          this.valid[name] = true;
        } else {
          this.errors[name] = msg;
          this.valid[name] = false;
        }
      },
    };
  }

  const register = (Alpine) => {
    plugin(Alpine);
    Alpine.data("fletchPrecognition", precognition);
  };

  Fletch.alpine = register;
  if (globalThis.Alpine) globalThis.Alpine.plugin(register);
  else document.addEventListener("alpine:init", () => globalThis.Alpine?.plugin(register), { once: true });
})();
