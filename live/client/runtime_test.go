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
import { run, runOptimistic, rollback, modsMatch, formPayload, renderScope } from "./runtime.js";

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
console.log("ok");
`

// nodeForTests returns the node binary, skipping t unless the run opted in.
func nodeForTests(t *testing.T) string {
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
