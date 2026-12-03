package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type bufWriteCloser struct{ bytes.Buffer }

func (b *bufWriteCloser) Close() error { return nil }

func agentLog(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "goagent.log"))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestMCPLogOffByDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{\n  \"token\": \"t\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.MCPLog {
		t.Fatal("mcp_log default on")
	}
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	answerMCPHTTP(c, dc, []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if strings.Contains(agentLog(t, c.WorkDir), "mcp http") {
		t.Fatal("logged while off")
	}
}

func TestMCPLogPrintsCommandFromEachChannel(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.MCPLog = true
	body, code := answerMCPHTTP(c, dc, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"shell","arguments":{"command":["git","status"]}}}`))
	if code != http.StatusOK || !bytes.Contains(body, []byte("server not initialized")) {
		t.Fatalf("http %d %s", code, body)
	}
	st := &State{}
	_, err := dispatchMCP(c, dc, st, mcpIncoming{
		Item: Item{Name: "ping.json", Path: c.MCPRequests() + "/ping.json"},
		Msg:  rpcMessage{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "ping"},
	}, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	handleNotification(c, st, "file", rpcMessage{Method: "notifications/initialized"})
	if !st.MCPInitialized {
		t.Fatal("initialized flag")
	}
	var stdin bufWriteCloser
	bridge := &mcpBridge{c: c, spec: bridgeSpec{Name: "helper"}, stdin: &stdin}
	if err := bridge.writeMsg(wireMsg{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  "tools/call",
		Params:  json.RawMessage(`{"name":"echo","arguments":{"text":"hi"}}`),
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := bridge.writeMsg(wireMsg{JSONRPC: "2.0", ID: json.RawMessage(`1`), Result: json.RawMessage(`{}`)}, true); err != nil {
		t.Fatal(err)
	}
	text := agentLog(t, c.WorkDir)
	for _, part := range []string{
		`mcp http tools/call {"name":"shell","arguments":{"command":["git","status"]}}`,
		"mcp file ping",
		"mcp file notifications/initialized",
		`mcp bridge helper tools/call {"name":"echo","arguments":{"text":"hi"}}`,
	} {
		if !strings.Contains(text, part) {
			t.Fatalf("missing %q in %s", part, text)
		}
	}
	if strings.Count(text, "mcp bridge helper") != 1 {
		t.Fatalf("response was logged: %s", text)
	}
}

func TestMCPLogStopsAfterSwitchOff(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.MCPLog = true
	answerMCPHTTP(c, dc, []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	c.MCPLog = false
	answerMCPHTTP(c, dc, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	text := agentLog(t, c.WorkDir)
	if !strings.Contains(text, "mcp http ping") || strings.Contains(text, "tools/list") {
		t.Fatalf("%s", text)
	}
}

func TestMCPLogTruncatesLongParams(t *testing.T) {
	f := newFakeDisk()
	c, dc := newTestClient(t, f)
	c.MCPLog = true
	long := strings.Repeat("a", 3000)
	raw := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"note":"` + long + `"}}`
	answerMCPHTTP(c, dc, []byte(raw))
	text := agentLog(t, c.WorkDir)
	if !strings.Contains(text, "mcp http ping") || !strings.Contains(text, "…") || strings.Contains(text, long) {
		t.Fatalf("truncation: %s", text)
	}
}

func TestMCPLogSettingsKeepOtherConfig(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	s := testSupervisor(t, c, dc)
	s.reconcile()
	path := filepath.Join(c.WorkDir, "config", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{\n  \"token\": \"secret\",\n  \"extra\": true\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.configPath = path
	if err := enableMCPLog(path, c); err != nil {
		t.Fatal(err)
	}
	if !c.MCPLog {
		t.Fatal("flag did not enable")
	}
	on, skip, err := readMCPLog(path)
	if err != nil || !on || skip {
		t.Fatalf("saved %v %v %v", on, skip, err)
	}
	res, err := http.Post("http://"+s.webAddr+"/api/mcplog", "application/json", strings.NewReader(`{"on":false}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"on":false`)) {
		t.Fatalf("%s %s", res.Status, body)
	}
	if c.MCPLog {
		t.Fatal("memory stayed on")
	}
	text := string(mustRead(t, path))
	if !strings.Contains(text, `"token": "secret"`) || !strings.Contains(text, `"extra": true`) || !strings.Contains(text, `"mcp_log": false`) {
		t.Fatalf("%s", text)
	}
	bad, err := http.Post("http://"+s.webAddr+"/api/mcplog", "application/json", strings.NewReader(`{`))
	if err != nil {
		t.Fatal(err)
	}
	bad.Body.Close()
	if bad.StatusCode != http.StatusBadRequest || string(mustRead(t, path)) != text {
		t.Fatal("bad json rewrote config")
	}
	page, err := http.Get("http://" + s.webAddr + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer page.Body.Close()
	html, _ := io.ReadAll(page.Body)
	for _, part := range []string{"id=\"mcplog\"", "id=\"mcplog-skip-render\"", "Лог MCP", "--mcplog", "не писать опрос рендера"} {
		if !bytes.Contains(html, []byte(part)) {
			t.Fatalf("page missing %s", part)
		}
	}
	skipOn, err := http.Post("http://"+s.webAddr+"/api/mcplog", "application/json", strings.NewReader(`{"skip_render":true}`))
	if err != nil {
		t.Fatal(err)
	}
	skipOn.Body.Close()
	if skipOn.StatusCode != http.StatusOK {
		t.Fatalf("skip %s", skipOn.Status)
	}
	if c.MCPLog || !c.MCPLogSkipRender {
		t.Fatalf("memory log %v skip %v", c.MCPLog, c.MCPLogSkipRender)
	}
	saved := string(mustRead(t, path))
	if !strings.Contains(saved, `"token": "secret"`) || !strings.Contains(saved, `"mcp_log": false`) || !strings.Contains(saved, `"mcp_log_skip_render": true`) {
		t.Fatalf("%s", saved)
	}
	got, err := http.Get("http://" + s.webAddr + "/api/mcplog")
	if err != nil {
		t.Fatal(err)
	}
	defer got.Body.Close()
	listed, _ := io.ReadAll(got.Body)
	if !bytes.Contains(listed, []byte(`"on":false`)) || !bytes.Contains(listed, []byte(`"skip_render":true`)) {
		t.Fatalf("get %s", listed)
	}
}

func TestRenderWatchMCPLogCanBeSkipped(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	bin, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{
		"mcp": map[string]any{
			"davinci-resolve": map[string]any{
				"type":    "local",
				"enabled": true,
				"command": []string{bin},
				"env":     map[string]string{"GOAGENT_BRIDGE_HELPER": "1"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(bridgePath(c)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bridgePath(c), append(body, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	c.MCPLog = true
	c.MCPLogSkipRender = true
	s := testSupervisor(t, c, dc)
	s.reconcile()
	waitBridgeTool(t, c, "davinci-resolve__echo")
	s.mu.Lock()
	bridge := s.bridges["davinci-resolve"]
	s.mu.Unlock()
	bridge.mu.Lock()
	bridge.tools = append(bridge.tools, mcpTool{upstream: "run_script"})
	bridge.mu.Unlock()

	probeResolveRendering()
	text := agentLog(t, c.WorkDir)
	if strings.Contains(text, `"name":"run_script"`) {
		t.Fatalf("render probe was logged: %s", text)
	}
	if _, callErr := runMCPTool(c, dc, "davinci-resolve__echo", []byte(`{"text":"x"}`), t.TempDir()); callErr != nil {
		t.Fatal(callErr)
	}
	text = agentLog(t, c.WorkDir)
	if !strings.Contains(text, `mcp bridge davinci-resolve tools/call`) || !strings.Contains(text, `"name":"echo"`) || strings.Contains(text, `"name":"run_script"`) {
		t.Fatalf("external call: %s", text)
	}
	c.MCPLogSkipRender = false
	probeResolveRendering()
	text = agentLog(t, c.WorkDir)
	if !strings.Contains(text, `"name":"run_script"`) {
		t.Fatalf("probe stayed silent: %s", text)
	}
}
