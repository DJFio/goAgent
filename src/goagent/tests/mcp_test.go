package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func putMCP(f *fakeDisk, dir, name, body string) {
	f.files[dir+"/"+name] = []byte(body)
}

func mcpResponse(t *testing.T, f *fakeDisk, c *Config, name string) map[string]any {
	t.Helper()
	raw, ok := f.files[c.MCPResponses()+"/"+name]
	if !ok {
		t.Fatalf("no mcp response %s", name)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func rpcErrorCode(t *testing.T, m map[string]any) float64 {
	t.Helper()
	errObj, ok := m["error"].(map[string]any)
	if !ok {
		t.Fatalf("expected error, got %#v", m["result"])
	}
	return errObj["code"].(float64)
}

func readyMCP(f *fakeDisk, c *Config) {
	putMCP(f, c.MCPRequests(), "00-init.json", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`)
	putMCP(f, c.MCPRequests(), "00-ready.json", `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
}

func TestMCPBeforeInitialize(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Token = "secret-token-value"
	putMCP(f, c.MCPRequests(), "ping.json", `{"jsonrpc":"2.0","id":"p","method":"ping"}`)
	putMCP(f, c.MCPRequests(), "tools.json", `{"jsonrpc":"2.0","id":"t","method":"tools/list"}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	ping := mcpResponse(t, f, c, "ping.json")
	if _, ok := ping["result"].(map[string]any); !ok {
		t.Fatalf("ping %#v", ping)
	}
	if rpcErrorCode(t, mcpResponse(t, f, c, "tools.json")) != rpcInvalidRequest {
		t.Fatal(mcpResponse(t, f, c, "tools.json"))
	}
	for path, body := range f.files {
		if strings.Contains(string(body), "secret-token-value") {
			t.Fatalf("token leaked into %s", path)
		}
	}
}

func TestMCPToolsResourcesPrompts(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Token = "secret-token-value"
	c.Allowlist = []string{"git", "uname"}
	own := "gitbackup-" + runtime.GOOS + "-" + runtime.GOARCH
	foreign := "skip-linux-amd64"
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		foreign = "skip-darwin-arm64"
	}
	for _, name := range []string{own, "hello", foreign, "note.sha256"} {
		if err := os.WriteFile(filepath.Join(c.WorkDir, "plugins", name), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	helloManifest := `{"title":"Проверка связи","description":"Печатает message","inputSchema":{"type":"object","properties":{"message":{"type":"string"}},"additionalProperties":false}}`
	backupManifest := `{"description":"Снимок каталога","inputSchema":{"type":"object","properties":{"repo_path":{"type":"string","minLength":1}},"required":["repo_path"],"additionalProperties":false},"prompts":[{"name":"backup-repo","description":"Снимок","arguments":[{"name":"repo_path","required":true}],"template":"Сними репозиторий {{repo_path}} инструментом {{tool}}."}]}`
	if err := os.WriteFile(filepath.Join(c.WorkDir, "plugins", "hello.plugin.json"), []byte(helloManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.WorkDir, "plugins", "gitbackup.plugin.json"), []byte(backupManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	readyMCP(f, c)
	putMCP(f, c.MCPRequests(), "01-tools.json", `{"jsonrpc":"2.0","id":"tools","method":"tools/list"}`)
	putMCP(f, c.MCPRequests(), "02-cursor.json", `{"jsonrpc":"2.0","id":"cur","method":"tools/list","params":{"cursor":"x"}}`)
	putMCP(f, c.MCPRequests(), "03-read.json", `{"jsonrpc":"2.0","id":"r","method":"resources/read","params":{"uri":"goagent://allowlist"}}`)
	putMCP(f, c.MCPRequests(), "04-miss.json", `{"jsonrpc":"2.0","id":"m","method":"resources/read","params":{"uri":"goagent://missing"}}`)
	putMCP(f, c.MCPRequests(), "05-prompt.json", `{"jsonrpc":"2.0","id":"p","method":"prompts/get","params":{"name":"backup-repo","arguments":{"repo_path":"~/Projects/MyApp"}}}`)
	putMCP(f, c.MCPRequests(), "06-prompt-bad.json", `{"jsonrpc":"2.0","id":"pb","method":"prompts/get","params":{"name":"backup-repo"}}`)
	putMCP(f, c.MCPRequests(), "07-nope.json", `{"jsonrpc":"2.0","id":"n","method":"no/such"}`)
	putMCP(f, c.MCPRequests(), "08-bad.json", `{`)
	putMCP(f, c.MCPRequests(), "09-old.json", `{"jsonrpc":"2.0","id":9,"method":"initialize","params":{"protocolVersion":"1999-01-01","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.files[c.MCPRequests()+"/01-tools.json"]; ok {
		t.Fatal("addressed mcp request was not removed")
	}
	tools := mcpResponse(t, f, c, "01-tools.json")
	raw, _ := json.Marshal(tools)
	text := string(raw)
	if !strings.Contains(text, `"name":"shell"`) || !strings.Contains(text, `"name":"read"`) || !strings.Contains(text, `"name":"search"`) || !strings.Contains(text, `"name":"disk"`) || !strings.Contains(text, `"name":"public"`) || !strings.Contains(text, `"name":"compare"`) || !strings.Contains(text, "goagent://allowlist") || !strings.Contains(text, `"name":"gitbackup"`) || !strings.Contains(text, "repo_path") || !strings.Contains(text, `"name":"hello"`) {
		t.Fatalf("tools: %s", text)
	}
	if strings.Contains(text, "git, uname") {
		t.Fatalf("allowlist embedded in tools: %s", text)
	}
	if strings.Contains(text, `"name": "skip"`) || strings.Contains(text, "secret-token-value") {
		t.Fatalf("tools leaked: %s", text)
	}
	if rpcErrorCode(t, mcpResponse(t, f, c, "02-cursor.json")) != rpcInvalidParams {
		t.Fatal("cursor")
	}
	read := mcpResponse(t, f, c, "03-read.json")
	readRaw, _ := json.Marshal(read)
	if !strings.Contains(string(readRaw), "uname") || strings.Contains(string(readRaw), "secret-token-value") {
		t.Fatalf("read: %s", readRaw)
	}
	if rpcErrorCode(t, mcpResponse(t, f, c, "04-miss.json")) != rpcInvalidParams {
		t.Fatal("missing resource")
	}
	prompt := mcpResponse(t, f, c, "05-prompt.json")
	promptRaw, _ := json.Marshal(prompt)
	if !strings.Contains(string(promptRaw), "~/Projects/MyApp") || !strings.Contains(string(promptRaw), `"role":"user"`) {
		t.Fatalf("prompt: %s", promptRaw)
	}
	if rpcErrorCode(t, mcpResponse(t, f, c, "06-prompt-bad.json")) != rpcInvalidParams {
		t.Fatal("prompt args")
	}
	if rpcErrorCode(t, mcpResponse(t, f, c, "07-nope.json")) != rpcMethodNotFound {
		t.Fatal("method")
	}
	if rpcErrorCode(t, mcpResponse(t, f, c, "08-bad.json")) != rpcParseError {
		t.Fatal("parse")
	}
	init := mcpResponse(t, f, c, "09-old.json")
	result := init["result"].(map[string]any)
	if result["protocolVersion"] != mcpProtocol {
		t.Fatalf("version %#v", result["protocolVersion"])
	}
	instructions, _ := result["instructions"].(string)
	if !strings.Contains(instructions, "call-rules") || !strings.Contains(instructions, "goagent://allowlist") || strings.Contains(instructions, "4000") || !strings.Contains(instructions, "Доступ по порядку: MCP, обратный SSH, файловый MCP через Яндекс Диск, задания") {
		t.Fatalf("instructions %s", instructions)
	}
	rules, err := mcpGetPrompt(c, rpcMessage{ID: json.RawMessage(`"rules"`), Params: json.RawMessage(`{"name":"call-rules"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rules), "4000") || !strings.Contains(string(rules), "8000") || !strings.Contains(string(rules), "command not in allowlist") || !strings.Contains(string(rules), "agents/mcp.md") || !strings.Contains(string(rules), "не выполняется") {
		t.Fatalf("call-rules %s", rules)
	}
}

func TestMCPCallAndTask(t *testing.T) {
	allowShellForTest(t)
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Allowlist = []string{"sh"}
	readyMCP(f, c)
	done := make(chan struct{})
	commandTaskDone = func(id string) {
		if id == "01-call" {
			close(done)
		}
	}
	t.Cleanup(func() { commandTaskDone = nil })
	putMCP(f, c.MCPRequests(), "01-call.json", `{"jsonrpc":"2.0","id":"call","method":"tools/call","params":{"name":"shell","arguments":{"command":["sh","-c","printf hi"]},"task":{},"_meta":{"progressToken":"tok"}}}`)
	putMCP(f, c.MCPRequests(), "03-denied.json", `{"jsonrpc":"2.0","id":"deny","method":"tools/call","params":{"name":"shell","arguments":{"command":["rm","-rf","/"]}}}`)
	putMCP(f, c.MCPRequests(), "04-unknown.json", `{"jsonrpc":"2.0","id":"u","method":"tools/call","params":{"name":"nope","arguments":{}}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	call := mcpResponse(t, f, c, "01-call.json")
	task := call["result"].(map[string]any)["task"].(map[string]any)
	if task["taskId"] != "01-call" || task["status"] != "working" {
		t.Fatalf("task %#v", task)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shell task did not finish")
	}
	putMCP(f, c.MCPRequests(), "02-result.json", `{"jsonrpc":"2.0","id":"res","method":"tasks/result","params":{"taskId":"01-call"}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	got := mcpResponse(t, f, c, "02-result.json")
	raw, _ := json.Marshal(got)
	if !strings.Contains(string(raw), "hi") || got["result"].(map[string]any)["isError"] == true {
		t.Fatalf("result %s", raw)
	}
	denied := mcpResponse(t, f, c, "03-denied.json")
	deniedResult, _ := denied["result"].(map[string]any)
	deniedRaw, _ := json.Marshal(deniedResult)
	if deniedResult["isError"] != true || !strings.Contains(string(deniedRaw), "allowlist") {
		t.Fatalf("denied %s", deniedRaw)
	}
	if rpcErrorCode(t, mcpResponse(t, f, c, "04-unknown.json")) != rpcInvalidParams {
		t.Fatal("unknown tool")
	}
	var sawProgress bool
	for path, body := range f.files {
		if strings.Contains(path, "/notifications/") && strings.Contains(string(body), "notifications/progress") && strings.Contains(string(body), "tok") {
			sawProgress = true
		}
	}
	if !sawProgress {
		t.Fatal("progress notification missing")
	}
}

func TestMCPUploadFailureDoesNotRerun(t *testing.T) {
	allowShellForTest(t)
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Allowlist = []string{"sh"}
	counter := filepath.Join(t.TempDir(), "n")
	readyMCP(f, c)
	cmd := "printf x >> " + strconv.Quote(counter)
	putMCP(f, c.MCPRequests(), "job.json", `{"jsonrpc":"2.0","id":"job","method":"tools/call","params":{"name":"shell","arguments":{"command":["sh","-c",`+strconv.Quote(cmd)+`]}}}`)
	f.failPut[c.MCPResponses()+"/job.json"] = true
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if got := len(mustRead(t, counter)); got != 1 {
		t.Fatalf("runs after first poll: %d", got)
	}
	if loadState(agentStatePath(c)).Processed[c.MCPRequests()+"/job.json"] {
		t.Fatal("marked processed before upload")
	}
	f.failPut[c.MCPResponses()+"/job.json"] = false
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if got := len(mustRead(t, counter)); got != 1 {
		t.Fatalf("runs after second poll: %d", got)
	}
	raw, _ := json.Marshal(mcpResponse(t, f, c, "job.json"))
	if !strings.Contains(string(raw), "x") && !strings.Contains(string(raw), `"exit_code": 0`) {
		t.Fatalf("response %s", raw)
	}
}

func TestMCPBroadcastKeptAndCancel(t *testing.T) {
	allowShellForTest(t)
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Allowlist = []string{"sh"}
	counter := filepath.Join(t.TempDir(), "n")
	readyMCP(f, c)
	cmd := "printf x >> " + strconv.Quote(counter)
	putMCP(f, c.MCPAllRequests(), "all.json", `{"jsonrpc":"2.0","id":"all","method":"tools/list"}`)
	putMCP(f, c.MCPRequests(), "stop.json", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`)
	putMCP(f, c.MCPRequests(), "run.json", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"shell","arguments":{"command":["sh","-c",`+strconv.Quote(cmd)+`]}}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.files[c.MCPAllRequests()+"/all.json"]; !ok {
		t.Fatal("broadcast mcp request was deleted")
	}
	if _, ok := f.files[c.MCPResponses()+"/all.json"]; !ok {
		t.Fatal("broadcast got no response")
	}
	if _, err := os.Stat(counter); !os.IsNotExist(err) {
		t.Fatal("cancelled tool ran")
	}
	if rpcErrorCode(t, mcpResponse(t, f, c, "run.json")) != rpcRequestCanceled {
		t.Fatal(mcpResponse(t, f, c, "run.json"))
	}
}

func TestMCPSetLevel(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	readyMCP(f, c)
	putMCP(f, c.MCPRequests(), "bad.json", `{"jsonrpc":"2.0","id":"b","method":"logging/setLevel","params":{"level":"loud"}}`)
	putMCP(f, c.MCPRequests(), "ok.json", `{"jsonrpc":"2.0","id":"o","method":"logging/setLevel","params":{"level":"error"}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if rpcErrorCode(t, mcpResponse(t, f, c, "bad.json")) != rpcInvalidParams {
		t.Fatal("bad level")
	}
	if loadState(agentStatePath(c)).MCPLogLevel != "error" {
		t.Fatal("level not stored")
	}
}

func TestAllowlistDoesNotChangeToolList(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	readyMCP(f, c)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if notes := mcpNoteCount(f, c, "notifications/tools/list_changed"); notes != 0 {
		t.Fatalf("notify on first sight: %d", notes)
	}
	c.Allowlist = append(c.Allowlist, "ffmpeg")
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if notes := mcpNoteCount(f, c, "notifications/tools/list_changed"); notes != 0 {
		t.Fatalf("allowlist changed the tool list: %d", notes)
	}
}

func mcpNoteCount(f *fakeDisk, c *Config, method string) int {
	n := 0
	prefix := c.MCPNotes() + "/"
	for path, body := range f.files {
		if strings.HasPrefix(path, prefix) && strings.Contains(string(body), method) {
			n++
		}
	}
	return n
}

func TestFileTaskPercent(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	readyMCP(f, c)
	src := filepath.Join(t.TempDir(), "clip.bin")
	if err := os.WriteFile(src, bytes.Repeat([]byte("x"), 64<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(map[string]string{
		"op": "upload", "local": src, "remote": "disk:/agent/out/clip.bin",
	})
	if err != nil {
		t.Fatal(err)
	}
	putMCP(f, c.MCPRequests(), "01-up.json", `{"jsonrpc":"2.0","id":"up","method":"tools/call","params":{"name":"file","arguments":`+string(args)+`,"task":{},"_meta":{"progressToken":"tok"}}}`)
	hold := make(chan struct{})
	var once sync.Once
	fileProgressHook = func(done, total int64) {
		if done <= 0 {
			return
		}
		once.Do(func() {
			hold <- struct{}{}
			<-hold
		})
	}
	defer func() { fileProgressHook = nil }()
	pollErr := make(chan error, 1)
	go func() { pollErr <- poll(c, dc) }()
	select {
	case <-hold:
	case <-time.After(5 * time.Second):
		t.Fatal("no progress")
	}
	select {
	case err := <-pollErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("poll stuck")
	}
	task := mcpResponse(t, f, c, "01-up.json")["result"].(map[string]any)["task"].(map[string]any)
	if task["status"] != "working" || task["taskId"] != "01-up" {
		t.Fatalf("create %#v", task)
	}
	rec, err := loadMCPTask(c, "01-up")
	if err != nil || rec.Task.Status != "working" || !strings.HasSuffix(rec.Task.StatusMessage, "%") {
		t.Fatalf("in flight %+v %v", rec.Task, err)
	}
	rememberFileProgress(c, "01-up", 42, 100, "")
	putMCP(f, c.MCPRequests(), "02-get.json", `{"jsonrpc":"2.0","id":"g","method":"tasks/get","params":{"taskId":"01-up"}}`)
	putMCP(f, c.MCPRequests(), "03-early.json", `{"jsonrpc":"2.0","id":"e","method":"tasks/result","params":{"taskId":"01-up"}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	got := mcpResponse(t, f, c, "02-get.json")["result"].(map[string]any)
	if got["status"] != "working" || got["statusMessage"] != "42%" {
		t.Fatalf("tasks/get %#v", got)
	}
	if _, ok := f.files[c.MCPResponses()+"/03-early.json"]; ok {
		t.Fatal("tasks/result answered while the file was still moving")
	}
	close(hold)
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec, err = loadMCPTask(c, "01-up")
		if err == nil && rec.Task.Status == "completed" && rec.Task.StatusMessage == "100%" {
			if _, running := fileCancels.Load("01-up"); !running {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("finished %+v %v", rec.Task, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	putMCP(f, c.MCPRequests(), "04-result.json", `{"jsonrpc":"2.0","id":"r","method":"tasks/result","params":{"taskId":"01-up"}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	result := mcpResponse(t, f, c, "04-result.json")["result"].(map[string]any)
	if result["isError"] == true {
		t.Fatalf("result %#v", result)
	}
	sc := result["structuredContent"].(map[string]any)
	if sc["bytes"] != float64(64<<10) && sc["bytes"] != int64(64<<10) {
		t.Fatalf("bytes %#v", sc["bytes"])
	}
	var saw bool
	for path, body := range f.files {
		if strings.Contains(path, "/notifications/") && strings.Contains(string(body), "notifications/progress") && strings.Contains(string(body), "tok") && strings.Contains(string(body), `"total"`) {
			saw = true
		}
	}
	if !saw {
		t.Fatal("progress notification missing")
	}
}

func TestShellTaskCancelKillsGroup(t *testing.T) {
	allowShellForTest(t)
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Allowlist = []string{"sh"}
	readyMCP(f, c)
	dir := t.TempDir()
	leader := filepath.Join(dir, "leader")
	child := filepath.Join(dir, "child")
	done := make(chan struct{})
	commandTaskDone = func(id string) {
		if id == "01-run" {
			close(done)
		}
	}
	t.Cleanup(func() { commandTaskDone = nil })
	putMCP(f, c.MCPRequests(), "01-run.json", `{"jsonrpc":"2.0","id":"run","method":"tools/call","params":{"name":"shell","arguments":{"command":["sh","-c",`+strconv.Quote(hangScript(leader, child))+`]},"task":{}}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	leaderPID := waitPidFile(t, leader)
	childPID := waitPidFile(t, child)
	t.Cleanup(func() { _ = syscall.Kill(-leaderPID, syscall.SIGKILL) })
	putMCP(f, c.MCPRequests(), "02-cancel.json", `{"jsonrpc":"2.0","id":"c","method":"tasks/cancel","params":{"taskId":"01-run"}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	task := mcpResponse(t, f, c, "02-cancel.json")["result"].(map[string]any)
	if task["status"] != "cancelled" {
		t.Fatalf("cancel %#v", task)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled shell did not finish")
	}
	waitDead(t, leaderPID)
	waitDead(t, childPID)
	putMCP(f, c.MCPRequests(), "03-result.json", `{"jsonrpc":"2.0","id":"r","method":"tasks/result","params":{"taskId":"01-run"}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	if rpcErrorCode(t, mcpResponse(t, f, c, "03-result.json")) != rpcRequestCanceled {
		t.Fatal(mcpResponse(t, f, c, "03-result.json"))
	}
}

func TestDirectShellCancelKillsGroup(t *testing.T) {
	allowShellForTest(t)
	old := cancelWatchInterval
	cancelWatchInterval = 30 * time.Millisecond
	t.Cleanup(func() { cancelWatchInterval = old })
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.Allowlist = []string{"sh"}
	readyMCP(f, c)
	dir := t.TempDir()
	leader := filepath.Join(dir, "leader")
	child := filepath.Join(dir, "child")
	putMCP(f, c.MCPRequests(), "run.json", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"shell","arguments":{"command":["sh","-c",`+strconv.Quote(hangScript(leader, child))+`]}}}`)
	errCh := make(chan error, 1)
	go func() { errCh <- poll(c, dc) }()
	leaderPID := waitPidFile(t, leader)
	childPID := waitPidFile(t, child)
	t.Cleanup(func() { _ = syscall.Kill(-leaderPID, syscall.SIGKILL) })
	f.mu.Lock()
	putMCP(f, c.MCPRequests(), "stop.json", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":5}}`)
	f.mu.Unlock()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("running shell was not cancelled")
	}
	if rpcErrorCode(t, mcpResponse(t, f, c, "run.json")) != rpcRequestCanceled {
		t.Fatal(mcpResponse(t, f, c, "run.json"))
	}
	waitDead(t, leaderPID)
	waitDead(t, childPID)
}

func TestRoutineTaskCancelKillsGroup(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	readyMCP(f, c)
	dir := t.TempDir()
	leader := filepath.Join(dir, "leader")
	child := filepath.Join(dir, "child")
	script := filepath.Join(c.WorkDir, "plugins", "hang")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+hangScript(leader, child)+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	commandTaskDone = func(id string) {
		if id == "01-hang" {
			close(done)
		}
	}
	t.Cleanup(func() { commandTaskDone = nil })
	putMCP(f, c.MCPRequests(), "01-hang.json", `{"jsonrpc":"2.0","id":"h","method":"tools/call","params":{"name":"hang","arguments":{},"task":{}}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	leaderPID := waitPidFile(t, leader)
	childPID := waitPidFile(t, child)
	t.Cleanup(func() { _ = syscall.Kill(-leaderPID, syscall.SIGKILL) })
	putMCP(f, c.MCPRequests(), "02-cancel.json", `{"jsonrpc":"2.0","id":"c","method":"tasks/cancel","params":{"taskId":"01-hang"}}`)
	if err := poll(c, dc); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled routine did not finish")
	}
	waitDead(t, leaderPID)
	waitDead(t, childPID)
}

func TestHTTPCancelStopsShell(t *testing.T) {
	allowShellForTest(t)
	c, dc := newTestClient(t, newFakeDisk())
	c.Allowlist = []string{"sh"}
	if err := saveState(agentStatePath(c), &State{Processed: map[string]bool{}, MCPInitialized: true}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	leader := filepath.Join(dir, "leader")
	child := filepath.Join(dir, "child")
	raw := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"shell","arguments":{"command":["sh","-c",` + strconv.Quote(hangScript(leader, child)) + `]}}}`
	type httpOut struct {
		body []byte
	}
	out := make(chan httpOut, 1)
	go func() {
		body, _ := answerMCPHTTP(c, dc, []byte(raw))
		out <- httpOut{body: body}
	}()
	leaderPID := waitPidFile(t, leader)
	childPID := waitPidFile(t, child)
	t.Cleanup(func() { _ = syscall.Kill(-leaderPID, syscall.SIGKILL) })
	_, code := answerMCPHTTP(c, dc, []byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`))
	if code != 202 {
		t.Fatalf("cancel status %d", code)
	}
	select {
	case res := <-out:
		if !bytes.Contains(res.body, []byte("-32800")) {
			t.Fatalf("response %s", res.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("http shell did not stop")
	}
	waitDead(t, leaderPID)
	waitDead(t, childPID)
}

func hangScript(leader, child string) string {
	return "echo $$ > " + strconv.Quote(leader) + "; sleep 60 & echo $! > " + strconv.Quote(child) + "; wait"
}

func waitPidFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil {
			n, conv := strconv.Atoi(strings.TrimSpace(string(b)))
			if conv == nil && n > 1 {
				return n
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pid file %s missing", path)
	return 0
}

func TestHTTPDigestLeavesNoArtifactDir(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	if err := saveState(agentStatePath(c), &State{Processed: map[string]bool{}, MCPInitialized: true}); err != nil {
		t.Fatal(err)
	}
	body, code := answerMCPHTTP(c, dc, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"digest","arguments":{}}}`))
	if code != 200 || !bytes.Contains(body, []byte("диск")) {
		t.Fatalf("%d %s", code, body)
	}
	entries, err := os.ReadDir(mcpOutboxDir(c))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("mcp-outbox kept %d entries", len(entries))
	}
}

func TestSweepDropsEmptyMCPArtifactDirs(t *testing.T) {
	c, _ := newTestClient(t, newFakeDisk())
	root := mcpOutboxDir(c)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(root, "old-artifacts")
	held := filepath.Join(root, "live-artifacts")
	full := filepath.Join(root, "keep-artifacts")
	queued := filepath.Join(root, "queued-artifacts")
	for _, dir := range []string{empty, held, full, queued} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(full, "a.bin"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(mcpSaved{ArtDir: queued})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "queued.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	release := holdArtDir(held)
	defer release()
	sweepEmptyMCPArtifacts(c)
	if _, err := os.Stat(empty); !os.IsNotExist(err) {
		t.Fatal("empty artifact dir stayed")
	}
	if _, err := os.Stat(held); err != nil {
		t.Fatal("running artifact dir was removed")
	}
	if _, err := os.Stat(filepath.Join(full, "a.bin")); err != nil {
		t.Fatal("file inside artifact dir was removed")
	}
	if _, err := os.Stat(queued); err != nil {
		t.Fatal("queued artifact dir was removed")
	}
}

func waitDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("process %d still alive", pid)
}
