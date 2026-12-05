package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The runtime's pure helpers run under Node only when
// FLETCH_TEST_NODE_RUNTIME is set: the default go test never runs Node.
const runtimeTest = `
import assert from "node:assert/strict";
import { run, runOptimistic, rollback, modsMatch, formPayload, renderScope, encodeWire, decodeWire } from "./runtime.js";

const sig = [false, false, "draft"];
const set = (id, v) => { sig[id] = v; };

assert.equal(run([["g", 2], ["c", ""], ["!="]], sig, set), true);
assert.equal(run([["g", 0], ["!"], ["g", 1], ["||"]], sig, set), true);

const snap = runOptimistic([["c", true], ["s", 1], ["c", "x"], ["s", 2], ["c", "y"], ["s", 2]], sig, set);
assert.deepEqual([sig[1], sig[2]], [true, "y"]);
assert.deepEqual([...snap], [[1, false], [2, "draft"]]);
sig[2] = "server";
rollback(sig, snap, new Set(["2"]));
assert.deepEqual([sig[1], sig[2]], [false, "server"]);

const el = {};
assert.equal(modsMatch(["escape"], { key: "Escape", target: el }, el), true);
assert.equal(modsMatch(["escape"], { key: "Enter", target: el }, el), false);
assert.equal(modsMatch(["self"], { key: "a", target: {} }, el), false);
assert.equal(modsMatch(["prevent", "stop"], { key: "a", target: {} }, el), true);

assert.deepEqual(formPayload([["title", "Fix"], ["tag", "a"], ["tag", "b"], ["file", new Blob()]]), { title: "Fix", tag: ["a", "b"] });

const tpls = { r: { s: ["<p>", "</p><b", ">"], sk: ["text", "attr"], sn: ["", "hidden"] } };
assert.equal(renderScope(tpls, "r", { 0: "<x>", 1: true }), "<p>&lt;x&gt;</p><b hidden>");
const task = { title: "Fix", assignee: "c", tags: ["bug"], due: "fri" };
const bytes = encodeWire("title:s,assignee:s,tags:S,due:s", task);
assert.deepEqual([...bytes], [3,0,0,0,70,105,120, 1,0,0,0,99, 1,0,0,0,3,0,0,0,98,117,103, 3,0,0,0,102,114,105]);
assert.deepEqual(decodeWire("title:s,assignee:s,tags:S,due:s", bytes), task);
assert.deepEqual([...encodeWire("s", "é")], [2,0,0,0,195,169]);
assert.equal(decodeWire("s", encodeWire("s", "héllo")), "héllo");
assert.equal(decodeWire("b", encodeWire("b", true)), true);
assert.equal(decodeWire("i", encodeWire("i", -7)), -7);
assert.equal(decodeWire("f", encodeWire("f", 1.5)), 1.5);
assert.deepEqual([...encodeWire("i", 1)], [1,0,0,0]);
assert.deepEqual(decodeWire("S", encodeWire("S", [])), []);
assert.deepEqual(decodeWire("n:i,on:b", encodeWire("n:i,on:b", { n: 2, on: true })), { n: 2, on: true });
console.log("ok");
`

// nodeForTests returns the node binary, skipping t unless the run opted in.
func nodeForTests(t *testing.T) string {
	t.Helper()

	if os.Getenv("FLETCH_TEST_NODE_RUNTIME") == "" {
		t.Skip("set FLETCH_TEST_NODE_RUNTIME=1 to run JS runtime checks")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("FLETCH_TEST_NODE_RUNTIME is set but node is not installed")
	}
	return node
}

func TestDefaultRunSkipsNode(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "node"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("FLETCH_TEST_NODE_RUNTIME", "")
	ran := false
	t.Run("gate", func(t *testing.T) {
		nodeForTests(t)
		ran = true
	})
	if ran {
		t.Fatal("node was resolved without FLETCH_TEST_NODE_RUNTIME")
	}
}

func TestRuntimeHelpers(t *testing.T) {
	node := nodeForTests(t)
	dir, _ := filepath.Abs(".")
	cmd := exec.Command(node, "--input-type=module", "-e", runtimeTest)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v\n%s", err, out)
	}
}

const runtimeFixesTest = `
import assert from "node:assert/strict";
import { safeAttr, renderScope, boot, UNSAFE_URL } from "./runtime.js";

assert.equal(safeAttr("onclick", "alert(1)"), false);
assert.equal(safeAttr("OnError", true), false);
assert.equal(safeAttr("href", " \u0001\tJaVa\nScRiPt:alert(1)"), UNSAFE_URL);
assert.equal(safeAttr("src", "vbscript:x"), UNSAFE_URL);
assert.equal(safeAttr("action", "data:text/html,<script>"), UNSAFE_URL);
assert.equal(safeAttr("poster", "data:image/svg+xml,<svg>"), UNSAFE_URL);
assert.equal(safeAttr("src", "data:image/png;base64,AA"), "data:image/png;base64,AA");
assert.equal(safeAttr("href", "/a?b=javascript:c"), "/a?b=javascript:c");
assert.equal(safeAttr("title", "javascript:x"), "javascript:x");

const tpls = { a: { s: ["<a", "", ">x</a>"], sk: ["attr", "attr"], sn: ["href", "onclick"] } };
assert.equal(renderScope(tpls, "a", { 0: "javascript:alert(1)", 1: "alert(1)" }), '<a href="' + UNSAFE_URL + '">x</a>');

// A remount hands out a new sid; the next join must use it.
const sockets = [];
globalThis.location = { protocol: "http:", host: "h", pathname: "/p", search: "" };
globalThis.setInterval = () => 0;
globalThis.setTimeout = (fn) => fn();
globalThis.WebSocket = class {
  constructor() { this.readyState = 1; this.sent = []; sockets.push(this); }
  send(m) { this.sent.push(JSON.parse(m)); }
};
const root = {
  dataset: { fSid: "old", fFp: "fp", fSig: "{}" },
  firstChild: null,
  querySelectorAll: () => [],
  addEventListener() {},
  dispatchEvent() {},
  contains: () => false,
};
boot(root);
sockets[0].onopen();
assert.equal(sockets[0].sent[0].sid, "old");
sockets[0].onmessage({ data: JSON.stringify({ t: "mount", seq: 1, rec: "remount", sid: "new", d: { fp: "fp" } }) });
sockets[0].onclose();
sockets[1].onopen();
assert.equal(sockets[1].sent[0].sid, "new");
assert.equal(sockets[1].sent[0].last, 1);
console.log("ok");
`

func TestRuntimeSafetyAndRemount(t *testing.T) {
	node := nodeForTests(t)
	dir, _ := filepath.Abs(".")
	cmd := exec.Command(node, "--input-type=module", "-e", runtimeFixesTest)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v\n%s", err, out)
	}
}

const runtimeActionErrorTest = `
import assert from "node:assert/strict";
import { safeAttr, renderScope, boot } from "./runtime.js";

assert.equal(safeAttr("srcdoc", "<script>alert(1)</script>"), false);
assert.equal(safeAttr("SrcDoc", "<p>x</p>"), false);
const tpls = { f: { s: ["<iframe", "></iframe>"], sk: ["attr"], sn: ["srcdoc"] } };
assert.equal(renderScope(tpls, "f", { 0: "<script>alert(1)</script>" }), "<iframe></iframe>");

// The client applies the failed action's diff (seq 2) and drops before
// reading anything else: it must still roll back and report the error.
const sockets = [];
globalThis.location = { protocol: "http:", host: "h", pathname: "/p", search: "" };
globalThis.setInterval = () => 0;
globalThis.setTimeout = (fn) => fn();
globalThis.CustomEvent = class { constructor(type, init) { this.type = type; this.detail = init.detail; } };
globalThis.WebSocket = class {
  constructor() { this.readyState = 1; this.sent = []; sockets.push(this); }
  send(m) { this.sent.push(JSON.parse(m)); }
};
const attrs = (a) => ({ ...a, getAttribute(n) { return a[n] ?? null; }, querySelectorAll: () => [] });
const shown = attrs({ "data-f-show": '[["g",1]]' });
shown.hidden = true;
const button = attrs({ "data-f-click": "h0", "data-f-click-op": '[["c",true],["s",1]]' });
const listeners = {};
const errors = [];
const root = {
  dataset: { fSid: "s", fFp: "fp", fSig: "{}" },
  firstChild: null,
  querySelectorAll: () => [shown],
  addEventListener(type, fn) { listeners[type] = fn; },
  dispatchEvent(e) { errors.push(e.detail); },
  contains: () => true,
};
boot(root);
sockets[0].onopen();
sockets[0].onmessage({ data: JSON.stringify({ t: "mount", seq: 1, d: { fp: "fp" } }) });
listeners.click({ type: "click", key: "", target: { closest: () => button }, preventDefault() {}, stopPropagation() {} });
assert.equal(shown.hidden, false);
assert.deepEqual(sockets[0].sent[1], { t: "evt", ref: 1, h: "h0", sig: { 1: true } });
sockets[0].onmessage({ data: JSON.stringify({ t: "diff", seq: 2, ref: 1, d: {}, err: { code: "W6010", field: "title", msg: "is required" } }) });
sockets[0].onclose();
assert.equal(shown.hidden, true);
assert.deepEqual(errors, [{ t: "err", ref: 1, d: { code: "W6010", field: "title", msg: "is required" } }]);
sockets[1].onopen();
assert.equal(sockets[1].sent[0].last, 2);
console.log("ok");
`

func TestRuntimeActionErrorAndSrcdoc(t *testing.T) {
	node := nodeForTests(t)
	dir, _ := filepath.Abs(".")
	cmd := exec.Command(node, "--input-type=module", "-e", runtimeActionErrorTest)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v\n%s", err, out)
	}
}

const runtimeDialogTest = `
import assert from "node:assert/strict";
import { setShown, patcher, boot } from "./runtime.js";

const dialog = (extra = {}) => {
  const d = {
    tagName: "DIALOG", open: false, hidden: true, calls: [],
    showModal() { this.calls.push("showModal"); this.open = true; },
    close() { this.calls.push("close"); this.open = false; },
    ...extra,
  };
  return d;
};

const d = dialog();
setShown(d, true);
assert.deepEqual([d.open, d.hidden, d.calls], [true, false, ["showModal"]]);
setShown(d, true);
assert.deepEqual(d.calls, ["showModal"]);
setShown(d, false);
assert.deepEqual([d.open, d.hidden, d.calls], [false, false, ["showModal", "close"]]);

const old = { tagName: "DIALOG", hidden: false };
setShown(old, false);
assert.equal(old.hidden, true);
const p = { tagName: "P", hidden: true };
setShown(p, true);
assert.equal(p.hidden, false);

// show= on a <dialog> opens it modally when its signal turns true.
const sockets = [];
globalThis.location = { protocol: "http:", host: "h", pathname: "/p", search: "" };
globalThis.setInterval = () => 0;
globalThis.setTimeout = (fn) => fn();
globalThis.WebSocket = class {
  constructor() { this.readyState = 1; this.sent = []; sockets.push(this); }
  send(m) { this.sent.push(JSON.parse(m)); }
};
const attrs = (o, a) => Object.assign(o, { getAttribute(n) { return a[n] ?? null; }, hasAttribute(n) { return n in a; }, querySelectorAll: () => [] });
const modal = attrs(dialog(), { "data-f-show": '[["g",1]]' });
const button = attrs({}, { "data-f-click-op": '[["c",true],["s",1]]' });
const listeners = {};
const root = {
  dataset: { fSid: "s", fFp: "fp", fSig: "{}" },
  firstChild: null,
  querySelectorAll: () => [modal],
  addEventListener(type, fn) { listeners[type] = fn; },
  dispatchEvent() {},
  contains: () => true,
};
boot(root);
assert.equal(modal.open, false);
listeners.click({ type: "click", key: "", target: { closest: () => button }, preventDefault() {}, stopPropagation() {} });
assert.deepEqual([modal.open, modal.hidden, modal.calls], [true, false, ["showModal"]]);
console.log("ok");
`

func TestRuntimeDialogShowModal(t *testing.T) {
	node := nodeForTests(t)
	dir, _ := filepath.Abs(".")
	cmd := exec.Command(node, "--input-type=module", "-e", runtimeDialogTest)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v\n%s", err, out)
	}
}

// A Shared signal a local op set travels in "state" with the next event,
// so the server's diff can set it back: the dialog the first click opened
// closes when the second click's action sets $open to false.
const runtimeLocalSignalTest = `
import assert from "node:assert/strict";
import { boot } from "./runtime.js";

const sockets = [];
globalThis.location = { protocol: "http:", host: "h", pathname: "/p", search: "" };
globalThis.setInterval = () => 0;
globalThis.setTimeout = (fn) => fn();
globalThis.WebSocket = class {
  constructor() { this.readyState = 1; this.sent = []; sockets.push(this); }
  send(m) { this.sent.push(JSON.parse(m)); }
};
const attrs = (o, a) => Object.assign(o, { getAttribute(n) { return a[n] ?? null; }, hasAttribute(n) { return n in a; }, querySelectorAll: () => [] });
const modal = attrs({
  tagName: "DIALOG", open: false, hidden: true,
  showModal() { this.open = true; },
  close() { this.open = false; },
}, { "data-f-show": '[["g",1]]' });
const open = attrs({}, { "data-f-click-op": '[["c",true],["s",1]]' });
const add = attrs({}, { "data-f-click": "h0", "data-f-click-op": '[["c",true],["s",2]]' });
const listeners = {};
const root = {
  dataset: { fSid: "s", fFp: "fp", fSig: '{"0":"","1":false,"2":false}' },
  firstChild: null,
  querySelectorAll: () => [modal],
  addEventListener(type, fn) { listeners[type] = fn; },
  dispatchEvent() {},
  contains: () => true,
};
const click = (el) => listeners.click({ type: "click", key: "", target: { closest: () => el }, preventDefault() {}, stopPropagation() {} });
boot(root);
const ws = sockets[0];
click(open);
assert.equal(modal.open, true);
assert.equal(ws.sent.length, 0);
click(add);
const evt = ws.sent.at(-1);
assert.equal(evt.t, "evt");
assert.deepEqual(evt.sig, { 2: true });
assert.deepEqual(evt.state, { 0: "", 1: true });
ws.onmessage({ data: JSON.stringify({ t: "diff", seq: 2, ref: evt.ref, d: { sig: { 1: false, 2: false } } }) });
assert.equal(modal.open, false);
console.log("ok");
`

func TestRuntimeSendsLocallySetSignals(t *testing.T) {
	node := nodeForTests(t)
	dir, _ := filepath.Abs(".")
	cmd := exec.Command(node, "--input-type=module", "-e", runtimeLocalSignalTest)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v\n%s", err, out)
	}
}

// An island loaded on first interaction reads $draft and writes $preview,
// which a text binding renders. It needs a built island, so it runs only
// when FLETCH_TEST_ISLAND_WASM names the quickparse .wasm.
const runtimeIslandTest = `
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { boot } from "./runtime.js";

globalThis.location = { protocol: "http:", host: "h", pathname: "/p", search: "" };
globalThis.setInterval = () => 0;
globalThis.WebSocket = class { constructor() { this.readyState = 1; } send() {} };
const bytes = readFileSync(process.env.FLETCH_TEST_ISLAND_WASM);
globalThis.fetch = async () => ({ arrayBuffer: async () => bytes });
const real = WebAssembly.instantiateStreaming;
WebAssembly.instantiateStreaming = async (p, imports) => WebAssembly.instantiate(await (await p).arrayBuffer(), imports);

const attrs = (o, a) => Object.assign(o, { getAttribute(n) { return a[n] ?? null; }, hasAttribute(n) { return n in a; }, querySelectorAll: () => [] });
const hostListeners = {};
const parent = { addEventListener(type, fn) { hostListeners[type] = fn; } };
const isl = attrs({ parentElement: parent }, { "data-f-island": "quickparse", "data-f-src": "/q.wasm", "data-f-load": "interaction", "data-f-sigs": "draft:0 preview:1" });
const title = attrs({ textContent: "" }, { "data-f-text": '[["g",1],[".","title"]]' });
const due = attrs({ textContent: "" }, { "data-f-text": '[["g",1],[".","tags"],[".","length"]]' });
const input = attrs({ value: "" }, { "data-f-bind": '{"value":0}' });
const listeners = {};
const root = {
  dataset: { fSid: "s", fFp: "fp", fSig: '{"0":""}' },
  firstChild: null,
  querySelectorAll: (sel) => (sel.includes("data-f-island") ? [isl] : sel.includes("data-f-text") ? [title, due] : []),
  addEventListener(type, fn) { listeners[type] = fn; },
  dispatchEvent(e) { throw new Error("fletch:error " + (e.detail && e.detail.message)); },
  contains: () => true,
};
boot(root);
assert.equal(title.textContent, "", "island must not load before interaction");
hostListeners.focusin();
for (let i = 0; i < 50; i++) await new Promise((r) => setTimeout(r, 10));
input.value = "Fix login @chris #bug #ui due:fri";
listeners.input({ type: "input", target: Object.assign(input, { closest: () => null }) });
assert.equal(title.textContent, "Fix login");
assert.equal(due.textContent, "2");
console.log("ok");
`

func TestRuntimeIslandBridge(t *testing.T) {
	wasm := os.Getenv("FLETCH_TEST_ISLAND_WASM")
	if wasm == "" {
		t.Skip("set FLETCH_TEST_ISLAND_WASM to a built quickparse.wasm")
	}
	node := nodeForTests(t)
	dir, _ := filepath.Abs(".")
	cmd := exec.Command(node, "--input-type=module", "-e", runtimeIslandTest)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "FLETCH_TEST_ISLAND_WASM="+wasm)
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v\n%s", err, out)
	}
}

const runtimeSSECSRFTest = `
import assert from "node:assert/strict";
import { boot } from "./runtime.js";

const tick = () => new Promise((r) => setImmediate(r));
const timers = [];
globalThis.location = { protocol: "http:", host: "h", pathname: "/p", search: "" };
globalThis.setInterval = () => 0;
globalThis.setTimeout = (fn) => timers.push(fn);
globalThis.CustomEvent = class { constructor(type, init) { this.type = type; this.detail = init.detail; } };
const calls = [];
const replies = [];
globalThis.fetch = async (url, init) => { calls.push(init); return replies.shift()(); };
const attrs = (a) => ({ getAttribute(n) { return a[n] ?? null; }, querySelectorAll: () => [] });
const button = attrs({ "data-f-click": "h0" });
const listeners = {};
const errors = [];
const root = {
  dataset: { fSid: "s", fFp: "fp", fSig: "{}", fTransport: "sse", fCsrf: "tok" },
  firstChild: null,
  querySelectorAll: () => [],
  addEventListener(type, fn) { listeners[type] = fn; },
  dispatchEvent(e) { errors.push(e.detail); },
  contains: () => true,
};

// A refused join surfaces its structured error before the retry.
replies.push(() => new Response('data: {"t":"err","d":{"code":"W0404","msg":"Not Found"}}\n\n', { status: 404 }));
boot(root);
await tick(); await tick(); await tick();
assert.deepEqual(errors, [{ t: "err", d: { code: "W0404", msg: "Not Found" } }]);
assert.equal(calls[0].headers["X-CSRF-Token"], "tok");
assert.equal(timers.length, 1);

// The retried join and its events carry the token too.
let push;
replies.push(() => new Response(new ReadableStream({ start(c) { push = (s) => c.enqueue(new TextEncoder().encode(s)); } })));
replies.push(() => new Response(null, { status: 202 }));
timers.shift()();
await tick();
push('data: {"t":"open","c":"c1"}\n\n');
await tick(); await tick();
listeners.click({ type: "click", key: "", target: { closest: () => button }, preventDefault() {}, stopPropagation() {} });
await tick(); await tick();
assert.equal(calls.length, 3);
assert.equal(calls[1].headers["X-CSRF-Token"], "tok");
assert.equal(calls[1].headers.Accept, "text/event-stream");
assert.equal(calls[2].headers["X-CSRF-Token"], "tok");
assert.deepEqual(JSON.parse(calls[2].body), { t: "evt", ref: 1, h: "h0", c: "c1" });

// Without a root token the runtime reads the page's meta tag.
globalThis.document = { querySelector: (q) => (q === 'meta[name="csrf-token"]' ? { content: "meta" } : null) };
replies.push(() => new Response(null, { status: 503 }));
boot({ ...root, dataset: { ...root.dataset, fCsrf: undefined } });
await tick();
assert.equal(calls[3].headers["X-CSRF-Token"], "meta");
console.log("ok");
`

func TestRuntimeSSECSRFAndJoinError(t *testing.T) {
	node := nodeForTests(t)
	dir, _ := filepath.Abs(".")
	cmd := exec.Command(node, "--input-type=module", "-e", runtimeSSECSRFTest)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v\n%s", err, out)
	}
}
