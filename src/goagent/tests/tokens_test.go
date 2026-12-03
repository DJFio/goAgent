package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTruncatedCommandKeepsHeadForLater(t *testing.T) {
	allowShellForTest(t)
	c := &Config{WorkDir: t.TempDir(), Allowlist: []string{"sh"}}
	id := "big-out"
	var body strings.Builder
	for i := 0; i < 200; i++ {
		body.WriteString("L")
		body.WriteString(strings.Repeat("x", 40))
		body.WriteByte('\n')
	}
	task := Task{
		ID: id, Action: "shell",
		Command:    []string{"sh", "-c", "printf '%s' " + shellQuote(body.String())},
		StdoutPath: filepath.Join(c.WorkDir, "mcp-tasks", id+".stdout"),
	}
	res := executeTaskCtx(context.Background(), c, nil, &task, c.WorkDir)
	if res.Status != "ok" || !strings.HasPrefix(res.StdoutTail, "обрезано: показано последние") || !strings.Contains(res.StdoutTail, "из ") {
		t.Fatalf("%s %q", res.Status, res.StdoutTail[:min(80, len(res.StdoutTail))])
	}
	shown := commandToolResult(res)
	if shown["structuredContent"].(map[string]any)["status"] != "ok" {
		t.Fatalf("%#v", shown["structuredContent"])
	}
	text := shown["content"].([]any)[0].(map[string]any)["text"].(string)
	if strings.Count(text, "обрезано:") != 1 {
		t.Fatalf("passport repeated: %s", text[:80])
	}
	now := time.Now().Format(time.RFC3339)
	if err := saveMCPTask(c, storedTask{Task: mcpTaskState{
		TaskID: id, Status: "completed", CreatedAt: now, TTL: int64(time.Hour / time.Millisecond),
	}, Result: []byte(`{"kept":true}`)}); err != nil {
		t.Fatal(err)
	}
	raw, err := mcpTaskResult(c, rpcMessage{ID: json.RawMessage(`"1"`), Params: json.RawMessage(`{"taskId":"big-out","offset":1,"limit":1}`)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "Lxxxx") || strings.Contains(string(raw), `"kept":true`) {
		t.Fatalf("%s", raw)
	}
	full, err := mcpTaskResult(c, rpcMessage{ID: json.RawMessage(`"2"`), Params: json.RawMessage(`{"taskId":"big-out"}`)}, false)
	if err != nil || !strings.Contains(string(full), `"kept"`) {
		t.Fatalf("%v %s", err, full)
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func TestResourceListCarriesSize(t *testing.T) {
	c := &Config{WorkDir: t.TempDir(), MachineID: "mac", Allowlist: []string{"git"}}
	var saw bool
	for _, res := range mcpResources(c) {
		size, ok := res["size"].(int)
		if !ok || size <= 0 {
			t.Fatalf("%v", res)
		}
		if res["uri"] == "goagent://handbrake-presets" {
			saw = true
		}
	}
	if !saw {
		t.Fatal("presets resource missing")
	}
}

func TestSubscribeNotifiesAllowlist(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	prev := sup
	sup = &supervisor{c: c, dc: dc}
	t.Cleanup(func() {
		sup = prev
		resourceSubMu.Lock()
		delete(resourceSubs, "goagent://allowlist")
		resourceSubMu.Unlock()
	})
	body, err := mcpSubscribe(rpcMessage{ID: json.RawMessage(`"1"`), Params: json.RawMessage(`{"uri":"goagent://nope"}`)}, true)
	if err != nil || !strings.Contains(string(body), "cannot be subscribed") {
		t.Fatalf("%v %s", err, body)
	}
	if _, err := mcpSubscribe(rpcMessage{ID: json.RawMessage(`"2"`), Params: json.RawMessage(`{"uri":"goagent://allowlist"}`)}, true); err != nil {
		t.Fatal(err)
	}
	notifyResource("goagent://allowlist")
	var saw bool
	for path, file := range f.files {
		if strings.Contains(path, "/notifications/") && strings.Contains(string(file), "notifications/resources/updated") && strings.Contains(string(file), "goagent://allowlist") {
			saw = true
		}
	}
	if !saw {
		t.Fatal("resource update was not written")
	}
}

func TestCompletionFindsAllowlistAndDiskPath(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Allowlist = []string{"git", "grep", "uname"}
	f.files["disk:/agent/out.mp4"] = []byte("x")
	f.files["disk:/agent/other.txt"] = []byte("y")
	names, err := mcpComplete(c, dc, rpcMessage{ID: json.RawMessage(`"1"`), Params: json.RawMessage(`{"ref":{"type":"ref/resource","uri":"goagent://allowlist/{name}"},"argument":{"name":"name","value":"g"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	text := string(names)
	if !strings.Contains(text, "git") || !strings.Contains(text, "grep") || strings.Contains(text, "uname") {
		t.Fatalf("%s", text)
	}
	paths, err := mcpComplete(c, dc, rpcMessage{ID: json.RawMessage(`"2"`), Params: json.RawMessage(`{"ref":{"type":"ref/resource","uri":"disk:/{path}"},"argument":{"name":"path","value":"disk:/agent/ou"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	got := string(paths)
	if !strings.Contains(got, "disk:/agent/out.mp4") || strings.Contains(got, "other.txt") {
		t.Fatalf("%s", got)
	}
}
