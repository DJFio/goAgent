package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestPluginArgsFollowManifest(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"properties": {"note": {"type": "string", "minLength": 1}, "n": {"type": "integer"}},
		"required": ["note"],
		"additionalProperties": false
	}`)
	if err := validatePluginArgs(schema, []byte(`{"note":"a","n":2}`)); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{}`, `{"note":""}`, `{"note":"a","extra":1}`, `{"note":"a","n":1.5}`} {
		if err := validatePluginArgs(schema, []byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestPluginManifestDownloadedAndBlocksCall(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	counter := filepath.Join(t.TempDir(), "n")
	body := []byte("#!/bin/sh\nprintf x >> " + strconv.Quote(counter) + "\n")
	remote := c.BaseFolder + "/plugins/"
	f.files[remote+"demo"] = body
	f.files[remote+"demo.sha256"] = []byte(sha256sum(body))
	manifest := []byte(`{"description":"Демо из манифеста","inputSchema":{"type":"object","properties":{"note":{"type":"string","minLength":1}},"required":["note"],"additionalProperties":false}}`)
	f.files[remote+"demo.plugin.json"] = manifest
	readyMCP(f, c)
	putMCP(f, c.MCPRequests(), "bad.json", `{"jsonrpc":"2.0","id":"b","method":"tools/call","params":{"name":"demo","arguments":{}}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(c.WorkDir, "plugins", "demo.plugin.json"))
	if err != nil || string(got) != string(manifest) {
		t.Fatalf("manifest %q err %v", got, err)
	}
	mode, err := os.Stat(filepath.Join(c.WorkDir, "plugins", "demo"))
	if err != nil || mode.Mode()&0o111 == 0 {
		t.Fatal("binary not installed")
	}
	if _, err := os.Stat(counter); !os.IsNotExist(err) {
		t.Fatal("routine ran without required argument")
	}
	if rpcErrorCode(t, mcpResponse(t, f, c, "bad.json")) != rpcInvalidParams {
		t.Fatal(mcpResponse(t, f, c, "bad.json"))
	}
	routines := installedRoutines(filepath.Join(c.WorkDir, "plugins"))
	if len(routines) != 1 || routines[0].Description != "Демо из манифеста" {
		t.Fatalf("%+v", routines)
	}
	putMCP(f, c.MCPRequests(), "ok.json", `{"jsonrpc":"2.0","id":"o","method":"tools/call","params":{"name":"demo","arguments":{"note":"a"}}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if string(mustRead(t, counter)) != "x" {
		t.Fatalf("counter %q", mustRead(t, counter))
	}
}
