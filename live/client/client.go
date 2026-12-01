// Package client embeds the Live browser runtime: socket and recovery,
// frame decoder, anchor patcher, and signal store with the opcode
// interpreter.
package client

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"net/http"
	"time"
)

//go:embed runtime.js
var source []byte

var path = func() string {
	sum := sha256.Sum256(source)
	return "/_fletch/runtime." + hex.EncodeToString(sum[:4]) + ".js"
}()

// Source returns the runtime ES module.
func Source() []byte { return bytes.Clone(source) }

// Path is the content-hashed URL path the runtime is served at.
func Path() string { return path }

// Handler serves the runtime as an immutable ES module.
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		http.ServeContent(w, r, "runtime.js", time.Time{}, bytes.NewReader(source))
	})
}
