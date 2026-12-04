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

    Alpine.data("adminIndex", function () {
      return {
        init: function () {
          this.$fletch.on("admin:url", function (d) {
            if (d && typeof d.url === "string" && d.url.charAt(0) === "/") window.history.replaceState(null, "", d.url);
          });
        },
        search: function (e) {
          this.$fletch.push("index.search", { q: e.target.value });
        },
        sort: function (e) {
          var key = e.currentTarget.getAttribute("data-sort");
          this.$fletch.push("index.sort", { key: key, add: !!e.shiftKey });
        },
        goto: function (e) {
          var page = parseInt(e.currentTarget.getAttribute("data-page"), 10);
          if (page > 0) this.$fletch.push("index.page", { page: page });
        },
        perPage: function (e) {
          this.$fletch.push("index.per", { per: parseInt(e.target.value, 10) });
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
