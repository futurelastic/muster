// Package pluginloader makes a plugin of the 1.x line of the agent runtime with a
// plugin system prove that it loaded (muster #631): the runtime is given a small
// module of the service's own in the plugin's place, which imports the plugin and
// writes a receipt carrying this start's nonce. The runtime itself says nothing
// when a plugin fails to load, so a start with no receipt is refused.
//
// Both drivers that start that runtime use it: the one over its server and the one
// over the Agent Client Protocol.
package pluginloader

import (
	"encoding/json"
	"io"
	"os"
)

// Hook is the runtime's hook that runs before every tool call and can deny it. A
// plugin without it checks nothing, whatever else it does (muster #656).
const Hook = "tool.execute.before"

// What a loader writes after the nonce: whether the plugin's hooks include Hook.
// Both are spelled out, so a receipt read short is neither.
const (
	Guard   = " guard"
	NoGuard = " no-guard"
)

// Source is the module the runtime is given in the plugin's place. It exports one
// function only: the runtime calls every function a module exports. module is the
// plugin's file URL, receipt the path the receipt is written to.
func Source(module, receipt, nonce string) string {
	return "// Written by the service for this start (muster #631).\n" +
		"import * as plugin from " + jsString(module) + ";\n" +
		"import { writeFileSync } from \"node:fs\";\n" +
		"\n" +
		"export default async function (input, options) {\n" +
		"  const found = [...new Set(Object.values(plugin).filter((v) => typeof v === \"function\"))];\n" +
		"  if (found.length !== 1 || typeof plugin.default?.server === \"function\")\n" +
		"    throw new Error(\"muster: the plugin file must export exactly one function\");\n" +
		"  const hooks = await found[0](input, options);\n" +
		"  if (hooks === null || typeof hooks !== \"object\")\n" +
		"    throw new Error(\"muster: the plugin function returned no hooks\");\n" +
		"  const guard = typeof hooks[" + jsString(Hook) + "] === \"function\";\n" +
		"  writeFileSync(" + jsString(receipt) + ", " + jsString(nonce) + " + (guard ? " + jsString(Guard) +
		" : " + jsString(NoGuard) + "), { mode: 0o600 });\n" +
		"  return hooks;\n" +
		"}\n"
}

// Read reports whether path holds the receipt of the start with this nonce, and
// whether the plugin that wrote it has Hook.
func Read(path, nonce string) (loaded, guard bool) {
	f, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer f.Close()
	got, err := io.ReadAll(io.LimitReader(f, int64(len(nonce)+len(NoGuard))+1))
	if err != nil {
		return false, false
	}
	switch string(got) {
	case nonce + Guard:
		return true, true
	case nonce + NoGuard:
		return true, false
	}
	return false, false
}

// jsString is s as a JavaScript string literal. JSON's is one.
func jsString(s string) string {
	b, _ := json.Marshal(s) // a string always encodes
	return string(b)
}
