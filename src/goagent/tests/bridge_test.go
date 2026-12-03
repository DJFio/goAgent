package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("GOAGENT_BRIDGE_HELPER") == "1" {
		runBridgeHelper()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runBridgeHelper() {
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		var msg map[string]any
		if err := dec.Decode(&msg); err != nil {
			return
		}
		method, _ := msg["method"].(string)
		if method == "" {
			continue
		}
		switch method {
		case "initialize":
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg["id"],
				"result": map[string]any{
					"protocolVersion": "2025-11-25",
					"capabilities":    map[string]any{},
					"serverInfo":      map[string]any{"name": "helper", "version": "0"},
				},
			})
		case "notifications/initialized":
		case "tools/list":
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      "from-helper",
				"method":  "roots/list",
			})
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg["id"],
				"result": map[string]any{
					"tools": []any{map[string]any{
						"name":        "echo",
						"description": "Эхо",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"text": map[string]any{"type": "string"},
							},
							"additionalProperties": false,
						},
					}},
				},
			})
		case "tools/call":
			text := ""
			if params, ok := msg["params"].(map[string]any); ok {
				if args, ok := params["arguments"].(map[string]any); ok {
					text, _ = args["text"].(string)
				}
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg["id"],
				"result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": text}},
					"isError": false,
				},
			})
		default:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg["id"],
				"error":   map[string]any{"code": -32601, "message": "method not found"},
			})
		}
	}
}

func TestParseBridges(t *testing.T) {
	specs, skipped, err := parseBridges([]byte(`{
		"mcp": {
			"davinci-resolve": {
				"type": "local",
				"enabled": true,
				"command": ["/Applications/DaVinci Resolve/DaVinci Resolve.app/Contents/Applications/ResolveMCP"]
			}
		}
	}`))
	if err != nil || len(specs) != 1 || !specs[0].Enabled || len(specs[0].Command) != 1 {
		t.Fatalf("example: %+v skipped %v err %v", specs, skipped, err)
	}
	if specs[0].Command[0] != "/Applications/DaVinci Resolve/DaVinci Resolve.app/Contents/Applications/ResolveMCP" {
		t.Fatal(specs[0].Command)
	}
	specs, _, err = parseBridges([]byte(`{"mcpServers":{"echo":{"command":"npx","args":["-y","pkg"]}}}`))
	if err != nil || len(specs) != 1 || len(specs[0].Command) != 3 || specs[0].Command[0] != "npx" {
		t.Fatalf("cursor: %+v %v", specs, err)
	}
	specs, skipped, err = parseBridges([]byte(`{"mcp":{"web":{"type":"remote","url":"http://example"}}}`))
	if err != nil || len(specs) != 0 || len(skipped) != 1 || skipped[0] != "web" {
		t.Fatalf("remote: %+v %v %v", specs, skipped, err)
	}
	specs, skipped, err = parseBridges([]byte(`{"mcp":{
		"myahome":{"type":"http","url":"http://192.168.6.61:8761/mcp","token":"secret"},
		"plain":{"url":"https://example.test/mcp","headers":{"Authorization":"Bearer given","X-Trace":"1"},"token":"nope"},
		"sse":{"type":"sse","url":"http://example/sse"}
	}}`))
	if err != nil || len(skipped) != 1 || skipped[0] != "sse" || len(specs) != 2 {
		t.Fatalf("http: %+v skipped %v err %v", specs, skipped, err)
	}
	if specs[0].Name != "myahome" || specs[0].URL != "http://192.168.6.61:8761/mcp" || len(specs[0].Command) != 0 {
		t.Fatalf("myahome %+v", specs[0])
	}
	if specs[0].Headers["Authorization"] != "Bearer secret" || !specs[0].Enabled {
		t.Fatalf("token %+v", specs[0].Headers)
	}
	if specs[1].Headers["Authorization"] != "Bearer given" || specs[1].Headers["X-Trace"] != "1" {
		t.Fatalf("headers win %+v", specs[1].Headers)
	}
	other, _, err := parseBridges([]byte(`{"myahome":{"type":"http","url":"http://192.168.6.61:8761/mcp","token":"other"}}`))
	if err != nil || other[0].key() == specs[0].key() {
		t.Fatal("token is not part of the bridge key")
	}
	specs, _, err = parseBridges([]byte(`{"echo":{"command":["/bin/echo"]}}`))
	if err != nil || !specs[0].Enabled {
		t.Fatalf("default enabled: %+v %v", specs, err)
	}
}

func TestParseHTTPBridgeRejectsBadURL(t *testing.T) {
	for _, raw := range []string{
		`{"h":{"type":"http"}}`,
		`{"h":{"type":"http","url":"   "}}`,
		`{"h":{"type":"http","url":"ftp://files/mcp"}}`,
		`{"h":{"url":"http://user:secret@192.168.6.61:8761/mcp"}}`,
		`{"h":{"type":"http","url":"/mcp"}}`,
	} {
		if _, _, err := parseBridges([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestBridgeForwardsToolAndStops(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	bin, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	writeBridge(t, c, true, bin)
	s := testSupervisor(t, c, dc)
	s.reconcile()
	waitBridgeTool(t, c, "demo__echo")
	res, callErr := runMCPTool(c, dc, "demo__echo", []byte(`{"text":"привет"}`), t.TempDir())
	if callErr != nil {
		t.Fatal(callErr)
	}
	if res["isError"] == true {
		t.Fatalf("call: %+v", res)
	}
	blocks, _ := res["content"].([]any)
	if len(blocks) != 1 || blocks[0].(map[string]any)["text"] != "привет" {
		t.Fatalf("result %+v", res)
	}
	s.mu.Lock()
	pid := s.bridges["demo"].cmd.Process.Pid
	s.mu.Unlock()
	if _, callErr := runPluginsTool(c, dc, []byte(`{"action":"stop","name":"demo"}`)); callErr != nil {
		t.Fatal(callErr)
	}
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if syscall.Kill(pid, 0) == nil {
		t.Fatal("bridge still running")
	}
	res, callErr = runMCPTool(c, dc, "demo__echo", []byte(`{"text":"x"}`), t.TempDir())
	if callErr != nil || res["isError"] != true {
		t.Fatalf("after stop: %+v %v", res, callErr)
	}
	if _, err := runPluginsTool(c, dc, []byte(`{"action":"redownload","name":"demo"}`)); err == nil {
		t.Fatal("redownload of a bridge succeeded")
	}
}

func TestBridgeStaysOffWhenDisabled(t *testing.T) {
	c, dc := newTestClient(t, newFakeDisk())
	bin, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	writeBridge(t, c, false, bin)
	s := testSupervisor(t, c, dc)
	s.reconcile()
	if s.running("demo") {
		t.Fatal("disabled bridge started")
	}
	for _, tool := range mcpTools(c) {
		if tool.Name == "demo__echo" {
			t.Fatal("disabled bridge published a tool")
		}
	}
}

func writeBridge(t *testing.T, c *Config, enabled bool, bin string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"mcp": map[string]any{
			"demo": map[string]any{
				"type":    "local",
				"enabled": enabled,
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
}

func waitBridgeTool(t *testing.T, c *Config, name string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, tool := range mcpTools(c) {
			if tool.Name == name {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, _ := os.ReadFile(filepath.Join(c.WorkDir, "goagent.log"))
	t.Fatalf("tool %s missing\n%s", name, b)
}

func TestHTTPBridgeForwardsSend(t *testing.T) {
	var mu sync.Mutex
	var note string
	var calls []recordedCall
	sendTool := map[string]any{
		"name":        "send",
		"title":       "Сообщение в Telegram",
		"description": "Ставит текст в очередь бота.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text": map[string]any{"type": "string"},
				"chat": map[string]any{"type": "string", "enum": []string{"home", "admin"}},
			},
			"required":             []string{"text"},
			"additionalProperties": false,
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/mcp" || r.Method != http.MethodPost || len(raw) == 0 || raw[0] != '{' {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var msg map[string]any
		if json.Unmarshal(raw, &msg) != nil {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"parse error"}}`))
			return
		}
		method, _ := msg["method"].(string)
		if strings.HasPrefix(method, "notifications/") {
			mu.Lock()
			note = string(raw)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte("not-json"))
			return
		}
		mu.Lock()
		calls = append(calls, recordedCall{method: method, proto: r.Header.Get("MCP-Protocol-Version")})
		mu.Unlock()
		switch method {
		case "initialize":
			params, _ := msg["params"].(map[string]any)
			ver, _ := params["protocolVersion"].(string)
			writeBridgeRPC(w, msg["id"], map[string]any{"protocolVersion": ver})
		case "tools/list":
			writeBridgeRPC(w, msg["id"], map[string]any{"tools": []any{sendTool}})
		case "tools/call":
			params, _ := msg["params"].(map[string]any)
			args, _ := params["arguments"].(map[string]any)
			if params["name"] != "send" {
				writeBridgeErr(w, msg["id"], "unknown tool")
				return
			}
			if args["chat"] == "other" {
				writeBridgeErr(w, msg["id"], "arguments must match the tool schema")
				return
			}
			writeBridgeRPC(w, msg["id"], map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "в очереди, home"}},
				"isError": false,
			})
		default:
			writeBridgeErr(w, msg["id"], "method not found")
		}
	}))
	defer srv.Close()

	c, dc := newTestClient(t, newFakeDisk())
	writeHTTPBridge(t, c, true, srv.URL+"/mcp", "secret")
	found := false
	for _, view := range describePlugins(c) {
		if view.Name != "myahome" {
			continue
		}
		found = true
		if view.Kind != "bridge" || view.Description != "HTTP MCP: "+srv.URL+"/mcp" || strings.Contains(view.Description, "secret") {
			t.Fatalf("view %+v", view)
		}
	}
	if !found {
		t.Fatal("myahome missing from the list")
	}
	s := testSupervisor(t, c, dc)
	s.reconcile()
	waitBridgeTool(t, c, "myahome__send")
	var schema []byte
	for _, tool := range mcpTools(c) {
		if tool.Name == "myahome__send" {
			schema, _ = json.Marshal(tool.InputSchema)
		}
	}
	if !strings.Contains(string(schema), `"chat"`) || !strings.Contains(string(schema), "admin") {
		t.Fatalf("schema %s", schema)
	}

	mu.Lock()
	gotNote := note
	gotCalls := append([]recordedCall(nil), calls...)
	mu.Unlock()
	var noteMsg map[string]any
	if json.Unmarshal([]byte(gotNote), &noteMsg) != nil || noteMsg["method"] != "notifications/initialized" {
		t.Fatalf("notification %s", gotNote)
	}
	if _, ok := noteMsg["id"]; ok {
		t.Fatalf("notification has id %s", gotNote)
	}
	if len(gotCalls) < 2 || gotCalls[0].method != "initialize" || gotCalls[0].proto != "" || gotCalls[1].method != "tools/list" || gotCalls[1].proto != mcpProtocol {
		t.Fatalf("calls %+v", gotCalls)
	}

	res, callErr := runMCPTool(c, dc, "myahome__send", []byte(`{"text":"привет","chat":"home"}`), t.TempDir())
	if callErr != nil || res["isError"] == true {
		t.Fatalf("call %+v %v", res, callErr)
	}
	blocks, _ := res["content"].([]any)
	if len(blocks) != 1 || blocks[0].(map[string]any)["text"] != "в очереди, home" {
		t.Fatalf("result %+v", res)
	}
	bad, callErr := runMCPTool(c, dc, "myahome__send", []byte(`{"text":"x","chat":"other"}`), t.TempDir())
	if callErr != nil || bad["isError"] != true {
		t.Fatalf("schema error %+v %v", bad, callErr)
	}
	badText := bad["content"].([]any)[0].(map[string]any)["text"]
	if badText != "arguments must match the tool schema" {
		t.Fatalf("error text %v", badText)
	}
	logText := string(mustRead(t, filepath.Join(c.WorkDir, "goagent.log")))
	if strings.Contains(logText, "secret") || strings.Contains(logText, "Bearer") {
		t.Fatalf("token leaked\n%s", logText)
	}

	if _, callErr := runPluginsTool(c, dc, []byte(`{"action":"stop","name":"myahome"}`)); callErr != nil {
		t.Fatal(callErr)
	}
	stopped, callErr := runMCPTool(c, dc, "myahome__send", []byte(`{"text":"x"}`), t.TempDir())
	if callErr != nil || stopped["isError"] != true {
		t.Fatalf("after stop %+v %v", stopped, callErr)
	}
}

func TestHTTPBridgeRejectsEmptyAndUnauthorized(t *testing.T) {
	cases := []struct {
		name string
		want string
		h    http.HandlerFunc
	}{
		{
			name: "unauthorized",
			want: "bridge http 401",
			h: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
			},
		},
		{
			name: "empty-200",
			want: "bad bridge response",
			h: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			},
		},
		{
			name: "error-message",
			want: "protocolVersion is required",
			h: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"protocolVersion is required"}}`))
			},
		},
		{
			name: "notification-200",
			want: "bridge http 200",
			h: func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var msg map[string]any
				_ = json.Unmarshal(raw, &msg)
				method, _ := msg["method"].(string)
				if strings.HasPrefix(method, "notifications/") {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"jsonrpc":"2.0"}`))
					return
				}
				writeBridgeRPC(w, msg["id"], map[string]any{"protocolVersion": mcpProtocol})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.h)
			defer srv.Close()
			c, dc := newTestClient(t, newFakeDisk())
			writeHTTPBridge(t, c, true, srv.URL+"/mcp", "secret")
			s := testSupervisor(t, c, dc)
			s.reconcile()
			waitLog(t, c.WorkDir, tc.want)
			for _, tool := range mcpTools(c) {
				if tool.Name == "myahome__send" {
					t.Fatal("failed handshake published a tool")
				}
			}
		})
	}
}

func TestHTTPBridgeStaysOffWhenDisabled(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits++
	}))
	defer srv.Close()
	c, dc := newTestClient(t, newFakeDisk())
	writeHTTPBridge(t, c, false, srv.URL+"/mcp", "secret")
	s := testSupervisor(t, c, dc)
	s.reconcile()
	s.mu.Lock()
	_, on := s.bridges["myahome"]
	s.mu.Unlock()
	if on || hits != 0 {
		t.Fatalf("disabled bridge started hits %d", hits)
	}
}

func TestExampleMCPFileParsesHTTP(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "install", "mcp.json.example"))
	if err != nil {
		t.Fatal(err)
	}
	specs, skipped, err := parseBridges(b)
	if err != nil || len(skipped) != 0 || len(specs) != 2 {
		t.Fatalf("%+v %v %v", specs, skipped, err)
	}
	if specs[0].Name != "any-http-mcp-server" || specs[0].Enabled || specs[0].URL != "http://127.0.0.1:8761/mcp" {
		t.Fatalf("http %+v", specs[0])
	}
	if specs[0].Headers["Authorization"] != "Bearer MCP_TOKEN" {
		t.Fatalf("token %v", specs[0].Headers)
	}
	if specs[1].Name != "davinci-resolve" || specs[1].URL != "" || !specs[1].Enabled {
		t.Fatalf("stdio %+v", specs[1])
	}
}

type recordedCall struct {
	method string
	proto  string
}

func writeBridgeRPC(w http.ResponseWriter, id any, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func writeBridgeErr(w http.ResponseWriter, id any, message string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": message},
	})
}

func writeHTTPBridge(t *testing.T, c *Config, enabled bool, rawURL, token string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"mcp": map[string]any{
			"myahome": map[string]any{
				"type":    "http",
				"enabled": enabled,
				"url":     rawURL,
				"token":   token,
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
}

func waitLog(t *testing.T, dir, part string) {
	t.Helper()
	path := filepath.Join(dir, "goagent.log")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(b), part) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	b, _ := os.ReadFile(path)
	t.Fatalf("log missing %q\n%s", part, b)
}
