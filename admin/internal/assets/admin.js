(function () {
  "use strict";
  var root = document.documentElement;
  var themeKey = "admin." + (root.getAttribute("data-admin-panel") || "panel") + ".theme";

  function storedTheme() {
    try {
      var v = window.localStorage.getItem(themeKey);
      return v === "light" || v === "dark" ? v : "system";
    } catch (e) {
      return "system";
    }
  }

  function applyTheme(mode) {
    if (mode === "light" || mode === "dark") root.setAttribute("data-theme", mode);
    else root.removeAttribute("data-theme");
  }

  if (storedTheme() !== "system") applyTheme(storedTheme());

  function currentTheme() {
    var v = root.getAttribute("data-theme");
    return v === "light" || v === "dark" ? v : "system";
  }

  function formObject(form) {
    var out = {};
    new FormData(form).forEach(function (value, name) {
      if (typeof value !== "string") return;
      if (Object.prototype.hasOwnProperty.call(out, name)) {
        if (!Array.isArray(out[name])) out[name] = [out[name]];
        out[name].push(value);
      } else {
        out[name] = value;
      }
    });
    form.querySelectorAll("[data-field]").forEach(function (field) {
      var name = field.getAttribute("data-field");
      if (!Object.prototype.hasOwnProperty.call(out, name) && field.querySelector('input[type="checkbox"]')) out[name] = [];
    });
    return out;
  }

  function controlChanged(el) {
    if (el.type === "hidden") return false;
    if (el.type === "checkbox" || el.type === "radio") return el.checked !== el.defaultChecked;
    if (el.tagName === "SELECT") {
      for (var i = 0; i < el.options.length; i++) if (el.options[i].selected !== el.options[i].defaultSelected) return true;
      return false;
    }
    return el.value !== el.defaultValue;
  }

  document.addEventListener("alpine:init", function () {
    var Alpine = window.Alpine;

    Alpine.data("adminShell", function () {
      return {
        navOpen: false,
        get shellClass() {
          return this.navOpen ? "nav-open" : "";
        },
        toggleNav: function () {
          this.navOpen = !this.navOpen;
        },
      };
    });

    Alpine.data("adminTheme", function () {
      return {
        mode: currentTheme(),
        get isSystem() {
          return this.mode === "system";
        },
        get isLight() {
          return this.mode === "light";
        },
        get isDark() {
          return this.mode === "dark";
        },
        get label() {
          return "Theme: " + this.mode;
        },
        cycle: function () {
          this.mode = this.mode === "system" ? "light" : this.mode === "light" ? "dark" : "system";
          try {
            if (this.mode === "system") window.localStorage.removeItem(themeKey);
            else window.localStorage.setItem(themeKey, this.mode);
          } catch (e) {}
          applyTheme(this.mode);
        },
      };
    });

    // adminIndex drives an index table, or a relation manager when its root
    // says data-ev="rel": every event goes to "<ev>.<name>".
    Alpine.data("adminIndex", function () {
      return {
        init: function () {
          this.$fletch.on("admin:url", function (d) {
            if (d && typeof d.url === "string" && d.url.charAt(0) === "/" && d.url.charAt(1) !== "/") window.history.replaceState(null, "", d.url);
          });
        },
        ev: function (e, name) {
          var host = e && e.target && e.target.closest ? e.target.closest("[data-ev]") : null;
          return (host ? host.getAttribute("data-ev") : this.$root.getAttribute("data-ev") || "index") + "." + name;
        },
        search: function (e) {
          this.$fletch.push(this.ev(e, "search"), { q: e.target.value });
        },
        sort: function (e) {
          this.$fletch.push(this.ev(e, "sort"), { key: e.currentTarget.getAttribute("data-sort"), add: !!e.shiftKey });
        },
        goto: function (e) {
          var page = parseInt(e.currentTarget.getAttribute("data-page"), 10);
          if (page > 0) this.$fletch.push(this.ev(e, "page"), { page: page });
        },
        perPage: function (e) {
          this.$fletch.push(this.ev(e, "per"), { per: parseInt(e.target.value, 10) });
        },
        lens: function (e) {
          this.$fletch.push("index.lens", { key: e.currentTarget.getAttribute("data-key") || "" });
        },
        tab: function (e) {
          this.$fletch.push("rel.tab", { key: e.currentTarget.getAttribute("data-key") });
        },
        applyFilter: function (e) {
          var box = e.currentTarget;
          var input = box.getAttribute("data-input");
          var value = "";
          if (input === "select") {
            var picked = [];
            box.querySelectorAll("input:checked").forEach(function (el) {
              picked.push(el.value);
            });
            value = picked.join(",");
          } else if (input === "bool") {
            value = box.querySelector("select").value;
          } else if (input === "daterange" || input === "numberrange") {
            var from = box.querySelector('[data-part="from"]').value.trim();
            var to = box.querySelector('[data-part="to"]').value.trim();
            value = from || to ? from + ".." + to : "";
          } else {
            value = box.querySelector('[data-part="text"]').value.trim();
          }
          this.$fletch.push("index.filter", { key: box.getAttribute("data-filter"), value: value });
        },
        removeFilter: function (e) {
          this.$fletch.push("index.filter", { key: e.currentTarget.getAttribute("data-filter"), value: "" });
        },
        clearFilters: function () {
          this.$fletch.push("index.clearFilters", {});
        },
        view: function (e) {
          this.$fletch.push("index.view", { id: e.currentTarget.getAttribute("data-id") });
        },
        deleteView: function (e) {
          this.$fletch.push("index.deleteView", { id: e.currentTarget.getAttribute("data-id") });
        },
        saveView: function (e) {
          var box = e.currentTarget.closest("[data-save-view]");
          var name = box.querySelector('[data-part="name"]');
          var shared = box.querySelector('[data-part="shared"]');
          this.$fletch.push("index.saveView", { name: name.value, shared: !!(shared && shared.checked) });
          name.value = "";
        },
        applyColumns: function (e) {
          var cols = [];
          e.currentTarget.querySelectorAll("input:checked").forEach(function (el) {
            cols.push(el.value);
          });
          this.$fletch.push("index.columns", { cols: cols });
        },
        select: function (e) {
          this.$fletch.push("index.select", { id: e.target.getAttribute("data-id"), on: e.target.checked });
        },
        selectPage: function (e) {
          this.$fletch.push("index.selectPage", { on: e.target.checked });
        },
        selectAll: function () {
          this.$fletch.push("index.selectAll", {});
        },
        clearSelection: function () {
          this.$fletch.push("index.clearSelection", {});
        },
        openAction: function (e) {
          var b = e.currentTarget;
          this.$fletch.push("action.open", { key: b.getAttribute("data-key"), res: b.getAttribute("data-res") || "", row: b.getAttribute("data-row") || "" });
        },
        detach: function (e) {
          this.$fletch.push("rel.detach", { id: e.currentTarget.getAttribute("data-id") });
        },
        create: function () {
          this.$fletch.push("rel.create", {});
        },
        editRow: function (e) {
          this.$fletch.push("rel.edit", { id: e.currentTarget.getAttribute("data-id") });
        },
        deleteRow: function (e) {
          this.$fletch.push("rel.delete", { id: e.currentTarget.getAttribute("data-id") });
        },
        confirmDelete: function () {
          this.$fletch.push("rel.deleteConfirm", {});
        },
        closeRel: function () {
          this.$fletch.push("rel.close", {});
        },
      };
    });

    Alpine.data("adminMenu", function () {
      return {
        open: false,
        get expanded() {
          return this.open ? "true" : "false";
        },
        toggle: function () {
          this.open = !this.open;
        },
        close: function () {
          this.open = false;
        },
      };
    });

    Alpine.data("adminToasts", function () {
      return {
        items: [],
        seq: 0,
        init: function () {
          var self = this;
          this.listener = function (e) {
            var d = e.detail || {};
            if (typeof d.msg !== "string" || !d.msg) return;
            var tone = ["success", "info", "warning", "danger", "neutral"].indexOf(d.tone) >= 0 ? d.tone : "neutral";
            var id = ++self.seq;
            self.items.push({ id: id, msg: d.msg, cls: "is-" + tone });
            if (self.items.length > 4) self.items.shift();
            window.setTimeout(function () {
              self.items = self.items.filter(function (t) { return t.id !== id; });
            }, tone === "danger" ? 9000 : 5000);
          };
          document.addEventListener("fletch:event:admin:toast", this.listener);
        },
        destroy: function () {
          document.removeEventListener("fletch:event:admin:toast", this.listener);
        },
        dismiss: function () {
          var id = this.t.id;
          this.items = this.items.filter(function (t) { return t.id !== id; });
        },
      };
    });

    // adminCombobox is a search box whose results the server renders. It
    // sends data-search with the typed text and data-pick with a chosen id.
    Alpine.data("adminCombobox", function () {
      return {
        shown: true,
        active: -1,
        send: function (kind, payload) {
          var name = this.$root.getAttribute(kind);
          if (!name) return;
          payload.field = this.$root.getAttribute("data-field") || "";
          this.$fletch.push(name, payload);
        },
        search: function (e) {
          this.shown = true;
          this.active = -1;
          this.send("data-search", { q: e.target.value });
        },
        open: function (e) {
          this.shown = true;
          if (!this.$root.querySelector(".combo-list")) this.send("data-search", { q: e.target.value });
        },
        close: function () {
          this.shown = false;
        },
        options: function () {
          return Array.prototype.slice.call(this.$root.querySelectorAll(".combo-opt"));
        },
        mark: function () {
          var self = this;
          this.options().forEach(function (o, i) {
            o.classList.toggle("is-active", i === self.active);
            if (i === self.active) o.scrollIntoView({ block: "nearest" });
          });
        },
        next: function () {
          var n = this.options().length;
          if (n) this.active = (this.active + 1) % n;
          this.mark();
        },
        prev: function () {
          var n = this.options().length;
          if (n) this.active = (this.active - 1 + n) % n;
          this.mark();
        },
        choose: function () {
          var o = this.options()[this.active];
          if (o) o.click();
        },
        pick: function (e) {
          this.shown = false;
          this.send("data-pick", { id: e.currentTarget.getAttribute("data-id") });
        },
        clear: function () {
          this.send("data-pick", { id: "" });
        },
      };
    });

    // adminUpload asks the server where to send a file (upload.begin), sends
    // it there, and finishes with the token (upload.done). The server
    // names the key; the browser never does.
    Alpine.data("adminUpload", function () {
      return {
        busy: false,
        over_: false,
        pct: 0,
        status: "",
        failed: false,
        message: "",
        file: null,
        init: function () {
          var self = this;
          var field = this.$root.getAttribute("data-field");
          this.$fletch.on("admin:upload", function (d) {
            if (d && d.field === field && self.file) self.send(d);
          });
        },
        get dzClass() {
          return this.over_ ? "is-over" : "";
        },
        over: function () {
          this.over_ = true;
        },
        leave: function () {
          this.over_ = false;
        },
        drop: function (e) {
          this.over_ = false;
          if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0]) this.start(e.dataTransfer.files[0]);
        },
        pick: function (e) {
          if (e.target.files && e.target.files[0]) this.start(e.target.files[0]);
          e.target.value = "";
        },
        start: function (file) {
          this.file = file;
          this.failed = false;
          this.busy = true;
          this.pct = 0;
          this.status = "Preparing…";
          this.$fletch.push("upload.begin", { field: this.$root.getAttribute("data-field"), type: file.type, size: file.size });
        },
        fail: function (msg) {
          this.busy = false;
          this.failed = true;
          this.message = msg;
          this.file = null;
        },
        send: function (d) {
          var self = this;
          var xhr = new XMLHttpRequest();
          var url;
          try {
            url = new URL(d.url, window.location.href);
          } catch (e) {
            this.fail("The upload could not start.");
            return;
          }
          xhr.open(d.method || "PUT", url.href);
          var headers = d.headers || {};
          Object.keys(headers).forEach(function (k) {
            xhr.setRequestHeader(k, headers[k]);
          });
          if (url.origin === window.location.origin) {
            var live = this.$root.closest("[data-f-live]");
            if (live && live.getAttribute("data-f-csrf")) xhr.setRequestHeader("X-CSRF-Token", live.getAttribute("data-f-csrf"));
            if (!headers["Content-Type"] && this.file.type) xhr.setRequestHeader("Content-Type", this.file.type);
          }
          xhr.upload.onprogress = function (e) {
            if (e.lengthComputable) {
              self.pct = Math.round((e.loaded / e.total) * 100);
              self.status = self.pct + "%";
            }
          };
          xhr.onload = function () {
            if (xhr.status >= 200 && xhr.status < 300) {
              self.status = "Checking…";
              self.$fletch.call("upload.done", { field: d.field, token: d.token }).then(
                function () {
                  self.busy = false;
                  self.file = null;
                },
                function () {
                  self.fail("The file was not accepted.");
                }
              );
            } else {
              self.fail(xhr.status === 415 ? "The file's contents do not match its type." : xhr.status === 413 ? "The file is too large." : "The upload failed.");
            }
          };
          xhr.onerror = function () {
            self.fail("The upload failed.");
          };
          xhr.send(this.file);
        },
        clear: function () {
          this.$fletch.push("upload.clear", { field: this.$root.getAttribute("data-field") });
        },
      };
    });

    Alpine.data("adminModal", function () {
      return {
        busy: false,
        init: function () {
          var self = this;
          this.$nextTick(function () {
            var first = self.$root.querySelector(".modal-body input:not([type=hidden]), .modal-body select, .modal-body textarea, .modal-foot button[type=submit]");
            if (first) first.focus();
          });
        },
        cancel: function () {
          this.$fletch.push("action.cancel", {});
        },
        run: function (e) {
          var self = this;
          if (this.busy) return;
          var form = e.target;
          this.busy = true;
          this.$fletch.call("action.run", { run: form.getAttribute("data-run"), values: formObject(form) }).then(
            function () {
              self.busy = false;
            },
            function () {
              self.busy = false;
            }
          );
        },
      };
    });

    // adminDash switches the dashboard's period.
    Alpine.data("adminDash", function () {
      return {
        init: function () {
          this.$fletch.on("admin:url", function (d) {
            if (d && typeof d.url === "string" && d.url.charAt(0) === "/" && d.url.charAt(1) !== "/") window.history.replaceState(null, "", d.url);
          });
        },
        pick: function (e) {
          this.$fletch.push("dash.range", { key: e.currentTarget.getAttribute("data-key") });
        },
      };
    });

    Alpine.data("adminPaletteButton", function () {
      return {
        open: function () {
          window.dispatchEvent(new CustomEvent("admin-palette"));
        },
      };
    });

    // adminPalette is the Cmd+K dialog. The server renders the results;
    // arrow keys move a highlight over them and Enter follows it.
    Alpine.data("adminPalette", function () {
      return {
        open: false,
        active: -1,
        show: function () {
          var self = this;
          this.back = document.activeElement;
          this.open = true;
          this.active = -1;
          this.$nextTick(function () {
            self.$refs.q.focus();
            self.$refs.q.select();
          });
        },
        hide: function () {
          this.open = false;
          if (this.back && this.back.focus) this.back.focus();
        },
        toggle: function () {
          if (this.open) this.hide();
          else this.show();
        },
        search: function () {
          this.active = -1;
          this.$fletch.push("palette.search", { q: this.$refs.q.value });
        },
        items: function () {
          return this.$root.querySelectorAll(".palette-item");
        },
        mark: function () {
          var items = this.items();
          for (var i = 0; i < items.length; i++) {
            var on = i === this.active;
            items[i].classList.toggle("is-active", on);
            items[i].setAttribute("aria-selected", on ? "true" : "false");
            if (on) items[i].scrollIntoView({ block: "nearest" });
          }
        },
        next: function () {
          var n = this.items().length;
          if (n) this.active = (this.active + 1) % n;
          this.mark();
        },
        prev: function () {
          var n = this.items().length;
          if (n) this.active = (this.active - 1 + n) % n;
          this.mark();
        },
        go: function () {
          var items = this.items();
          var el = items[this.active >= 0 ? this.active : 0];
          if (el) window.location.assign(el.getAttribute("href"));
        },
      };
    });

    // adminRuns polls the server for runs in progress, for nodes whose
    // broker does not reach the worker.
    Alpine.data("adminRuns", function () {
      return {
        init: function () {
          var self = this;
          this.timer = window.setInterval(function () {
            if (self.$root.querySelector(".run.is-active")) self.$fletch.push("runs.poll", {});
          }, 2000);
        },
        destroy: function () {
          window.clearInterval(this.timer);
        },
      };
    });

    // adminForm sits on a wrapper, not the <form>: a control named
    // "attributes" would shadow form.attributes and hide its directives.
    Alpine.data("adminForm", function () {
      return {
        saving: false,
        count: 0,
        timer: 0,
        get dirty() {
          return this.count > 0;
        },
        get dirtyText() {
          return this.count === 1 ? "1 unsaved change" : this.count + " unsaved changes";
        },
        recount: function () {
          var names = {};
          this.$root.querySelectorAll("input[name], select[name], textarea[name]").forEach(function (el) {
            if (controlChanged(el)) names[el.name] = true;
          });
          this.count = Object.keys(names).length;
        },
        changed: function (e) {
          this.recount();
          if (e.target.closest && e.target.closest("[data-dep]")) this.$fletch.push("form.change", formObject(this.$root.querySelector("form")));
        },
        typed: function (e) {
          this.recount();
          var t = e.target;
          if (!t.closest || !t.closest("[data-dep]") || t.type === "checkbox" || t.tagName === "SELECT") return;
          var self = this;
          window.clearTimeout(this.timer);
          this.timer = window.setTimeout(function () {
            self.$fletch.push("form.change", formObject(self.$root.querySelector("form")));
          }, 300);
        },
        close: function () {
          this.$fletch.push("rel.close", {});
        },
        save: function () {
          var self = this;
          if (this.saving) return;
          this.saving = true;
          this.$fletch.call("form.save", formObject(this.$root.querySelector("form"))).then(
            function () {
              self.saving = false;
            },
            function () {
              self.saving = false;
            }
          );
        },
      };
    });

    Alpine.data("adminConfirm", function () {
      return {
        asking: false,
        get idle() {
          return !this.asking;
        },
        ask: function () {
          this.asking = true;
        },
        cancel: function () {
          this.asking = false;
        },
      };
    });

    Alpine.data("adminDialog", function () {
      return {
        open: false,
        show: function () {
          this.open = true;
        },
        hide: function () {
          this.open = false;
        },
      };
    });

    Alpine.data("adminTags", function () {
      return {
        name: "",
        tags: [],
        draft: "",
        init: function () {
          this.name = this.$root.getAttribute("data-name") || "";
          try {
            var v = JSON.parse(this.$root.getAttribute("data-values") || "[]");
            if (Array.isArray(v)) this.tags = v.filter(function (s) { return typeof s === "string"; });
          } catch (e) {}
        },
        add: function () {
          var self = this;
          this.draft.split(",").forEach(function (part) {
            var t = part.trim();
            if (t && self.tags.indexOf(t) < 0) self.tags.push(t);
          });
          this.draft = "";
          this.$nextTick(function () {
            self.$root.dispatchEvent(new Event("change", { bubbles: true }));
          });
        },
        back: function () {
          if (this.draft === "" && this.tags.length) this.tags.pop();
        },
        remove: function () {
          var t = this.t;
          this.tags = this.tags.filter(function (x) { return x !== t; });
        },
      };
    });

    Alpine.data("adminKeyValue", function () {
      return {
        rows: [],
        seq: 0,
        init: function () {
          var self = this;
          try {
            var v = JSON.parse(this.$root.getAttribute("data-value") || "{}");
            if (v && typeof v === "object" && !Array.isArray(v)) {
              Object.keys(v).sort().forEach(function (k) {
                self.rows.push({ id: ++self.seq, k: k, v: String(v[k]) });
              });
            }
          } catch (e) {}
          if (!this.rows.length) this.rows.push({ id: ++this.seq, k: "", v: "" });
        },
        get json() {
          var o = {};
          this.rows.forEach(function (r) {
            if (r.k.trim()) o[r.k.trim()] = r.v;
          });
          return Object.keys(o).length ? JSON.stringify(o) : "";
        },
        sync: function () {},
        add: function () {
          this.rows.push({ id: ++this.seq, k: "", v: "" });
        },
        remove: function () {
          var id = this.row.id;
          this.rows = this.rows.filter(function (r) { return r.id !== id; });
        },
      };
    });

    Alpine.data("adminMarkdown", function () {
      return {
        writing: true,
        get previewing() {
          return !this.writing;
        },
        init: function () {
          var self = this;
          var field = this.$root.getAttribute("data-field");
          // The value comes in data-value: Live does not patch inside this
          // data-f-ignore editor, and anything rendered into the textarea
          // would be submitted as typed.
          var area = this.$root.querySelector("textarea");
          if (area) area.defaultValue = area.value = this.$root.getAttribute("data-value") || "";
          this.$fletch.on("admin:preview", function (d) {
            var out = self.$root.querySelector(".md-preview");
            // The CSP build has no x-html; the server sends the app renderer's sanitized HTML.
            if (out && d && d.field === field && typeof d.html === "string") out.innerHTML = d.html;
          });
        },
        write: function () {
          this.writing = true;
        },
        preview: function () {
          var area = this.$root.querySelector("textarea");
          this.writing = false;
          this.$fletch.push("form.preview", { field: this.$root.getAttribute("data-field"), text: area ? area.value : "" });
        },
      };
    });
  });
})();
