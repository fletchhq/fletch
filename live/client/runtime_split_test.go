package client

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const runtimeSplitTest = `
import assert from "node:assert/strict";
import { boot } from "./runtime.js";

const tick = () => new Promise((r) => setImmediate(r));
const timers = [];
const sockets = [];
let reloads = 0;
globalThis.location = { protocol: "https:", host: "example.com", pathname: "/counter", search: "", reload: () => reloads++ };
globalThis.setInterval = () => 0;
globalThis.setTimeout = (fn) => timers.push(fn);
globalThis.CustomEvent = class { constructor(type, init) { this.type = type; this.detail = init.detail; } };
globalThis.WebSocket = class {
  constructor(url) { this.url = url; this.readyState = 1; this.sent = []; sockets.push(this); }
  send(m) { this.sent.push(JSON.parse(m)); }
};
const mem = new Map();
globalThis.sessionStorage = { getItem: (k) => mem.get(k) ?? null, setItem: (k, v) => mem.set(k, v), removeItem: (k) => mem.delete(k) };
const logged = [];
console.error = (m) => logged.push(m);
const shell = (extra) => {
  const events = [];
  return {
    events,
    dataset: { fSid: "", fFp: "fp", fSig: "{}", fEndpoint: "https://app.other-host.com/_fletch/live/counter", fProto: "2", fBuild: "b1", ...extra },
    firstChild: null,
    querySelectorAll: () => [],
    addEventListener() {},
    dispatchEvent(e) { events.push(e.type); },
    contains: () => true,
  };
};

// The socket goes to the backend's host, wss because the endpoint is https.
const a = shell();
boot(a);
assert.equal(sockets[0].url, "wss://app.other-host.com/_fletch/live/counter");
assert.equal(a.dataset.fState, "connecting");
sockets[0].onopen();
const j = sockets[0].sent[0];
assert.equal(j.v, 2);
assert.equal(j.shell, true);
assert.equal(j.sid, "");
sockets[0].onmessage({ data: JSON.stringify({ t: "mount", seq: 1, rec: "remount", sid: "s1", stale: true, d: { fp: "fp" } }) });
assert.equal(a.dataset.fState, "stale");
assert.deepEqual(a.events, ["fletch:skew"]);
sockets[0].onmessage({ data: JSON.stringify({ t: "diff", seq: 2, d: {} }) });
assert.equal(a.dataset.fState, "live");

// An http endpoint maps to ws.
boot(shell({ fEndpoint: "http://localhost:4000/_fletch/live/counter" }));
assert.equal(sockets[1].url, "ws://localhost:4000/_fletch/live/counter");

// Forced SSE carries cookies when data-f-cred says so, to the absolute URL.
const calls = [];
globalThis.fetch = async (url, init) => { calls.push([url, init]); return new Response(null, { status: 503 }); };
boot(shell({ fTransport: "sse", fCred: "include" }));
await tick();
assert.equal(calls[0][0], "https://app.other-host.com/_fletch/live/counter");
assert.equal(calls[0][1].credentials, "include");
boot(shell({ fTransport: "sse" }));
await tick();
assert.equal(calls[1][1].credentials, "same-origin");

// W6015 reloads once per build, then the root stops with data-f-state=error.
const n = sockets.length;
const b = shell();
boot(b);
sockets[n].onopen();
sockets[n].onmessage({ data: JSON.stringify({ t: "err", d: { code: "W6015", msg: "runtime protocol 1, backend 2: redeploy the static site" } }) });
assert.equal(reloads, 1);
assert.equal(mem.get("fletch.reload.b1"), "1");
const pending = timers.length;
sockets[n].onclose();
assert.equal(timers.length, pending, "no reconnect after W6015");

const c = shell();
boot(c);
sockets[n + 1].onopen();
sockets[n + 1].onmessage({ data: JSON.stringify({ t: "err", d: { code: "W6015", msg: "still" } }) });
assert.equal(reloads, 1, "second mismatch must not reload again");
assert.equal(c.dataset.fState, "error");
assert.ok(logged.some((m) => m.includes("W6015")));
sockets[n + 1].onclose();
assert.equal(timers.length, pending);

// A successful mount clears the guard for the next deploy.
const d = shell();
boot(d);
sockets[n + 2].onopen();
sockets[n + 2].onmessage({ data: JSON.stringify({ t: "mount", seq: 1, rec: "remount", sid: "s", d: { fp: "fp" } }) });
assert.equal(mem.has("fletch.reload.b1"), false);
console.log("ok");
`

func TestRuntimeSplitDeploy(t *testing.T) {
	node := nodeForTests(t)
	dir, _ := filepath.Abs(".")
	cmd := exec.Command(node, "--input-type=module", "-e", runtimeSplitTest)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v\n%s", err, out)
	}
}
