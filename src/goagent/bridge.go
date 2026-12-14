package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Мост публикует чужой MCP как «имя__инструмент».
// Локальная команда из ~/goagent/config/mcp.json говорит по stdin/stdout:
// одно JSON-RPC на строку. Запись с url или type http — один JSON-RPC на POST.
// Уведомление — ответ 202, тело не разбирается. Обычный ответ — 200,
// полезная часть в result, текст ошибки в error.message.
// Запрос сервера по stdio (roots, sampling) получает «method not found».

const (
	bridgeCallTimeout = 60 * time.Second
	bridgeMaxLine     = 8 << 20
)

type bridgeSpec struct {
	Name    string
	Command []string
	Env     map[string]string
	Headers map[string]string
	URL     string
	Enabled bool
}

func (s bridgeSpec) key() string {
	if s.URL != "" {
		parts := []string{"http", s.URL}
		keys := make([]string, 0, len(s.Headers))
		for k := range s.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			parts = append(parts, k+"="+s.Headers[k])
		}
		return strings.Join(parts, "\x00")
	}
	parts := append([]string{}, s.Command...)
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, k+"="+s.Env[k])
	}
	return strings.Join(parts, "\x00")
}

func bridgeBlurb(spec bridgeSpec) string {
	if spec.URL != "" {
		return "HTTP MCP: " + spec.URL
	}
	return "Локальный MCP: " + strings.Join(spec.Command, " ")
}

type bridgeFileEntry struct {
	Type    string            `json:"type"`
	Command json.RawMessage   `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	Headers map[string]string `json:"headers"`
	Token   string            `json:"token"`
	Enabled *bool             `json:"enabled"`
	URL     string            `json:"url"`
}

func bridgePath(c *Config) string {
	return filepath.Join(c.WorkDir, "config", "mcp.json")
}

func readBridgeFile(c *Config) ([]bridgeSpec, []string, error) {
	b, err := os.ReadFile(bridgePath(c))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	return parseBridges(b)
}

func loadBridges(c *Config) []bridgeSpec {
	specs, _, err := readBridgeFile(c)
	if err != nil {
		logf(c.WorkDir, "mcp.json: %v", err)
		return nil
	}
	return specs
}

func parseBridges(b []byte) ([]bridgeSpec, []string, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(b, &root); err != nil {
		return nil, nil, err
	}
	raw := b
	if inner, ok := root["mcpServers"]; ok && len(inner) > 0 && inner[0] == '{' {
		raw = inner
	} else if inner, ok := root["mcp"]; ok && len(inner) > 0 && inner[0] == '{' {
		raw = inner
	}
	var servers map[string]bridgeFileEntry
	if err := json.Unmarshal(raw, &servers); err != nil {
		return nil, nil, err
	}
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	var specs []bridgeSpec
	var skipped []string
	for _, name := range names {
		e := servers[name]
		if e.Type == "remote" || e.Type == "sse" {
			skipped = append(skipped, name)
			continue
		}
		if err := checkPluginName(name); err != nil || strings.Contains(name, "__") {
			return nil, nil, fmt.Errorf("%s: bad bridge name", name)
		}
		enabled := true
		if e.Enabled != nil {
			enabled = *e.Enabled
		}
		if e.Type == "http" || strings.TrimSpace(e.URL) != "" {
			if strings.TrimSpace(e.URL) == "" {
				return nil, nil, fmt.Errorf("%s: url is required", name)
			}
			rawURL, err := bridgeURL(e.URL)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", name, err)
			}
			specs = append(specs, bridgeSpec{
				Name: name, URL: rawURL, Headers: bridgeHeaders(e), Enabled: enabled,
			})
			continue
		}
		if e.Type != "" && e.Type != "local" && e.Type != "stdio" {
			skipped = append(skipped, name)
			continue
		}
		cmd, err := bridgeCommand(e.Command, e.Args)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", name, err)
		}
		specs = append(specs, bridgeSpec{Name: name, Command: cmd, Env: e.Env, Enabled: enabled})
	}
	return specs, skipped, nil
}

func bridgeURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return "", fmt.Errorf("url must be http or https")
	}
	u.Fragment = ""
	return u.String(), nil
}

func bridgeHeaders(e bridgeFileEntry) map[string]string {
	keys := make([]string, 0, len(e.Headers))
	for k := range e.Headers {
		if strings.TrimSpace(k) != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := map[string]string{}
	seen := map[string]bool{}
	for _, k := range keys {
		canon := strings.ToLower(strings.TrimSpace(k))
		if seen[canon] {
			continue
		}
		seen[canon] = true
		out[http.CanonicalHeaderKey(strings.TrimSpace(k))] = e.Headers[k]
	}
	token := strings.TrimSpace(e.Token)
	if token != "" && !seen["authorization"] {
		out["Authorization"] = "Bearer " + token
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func bridgeCommand(raw json.RawMessage, args []string) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, fmt.Errorf("command is required")
	}
	var cmd []string
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil || s == "" {
			return nil, fmt.Errorf("command is required")
		}
		cmd = []string{expandPath(s)}
	} else {
		if err := json.Unmarshal(raw, &cmd); err != nil || len(cmd) == 0 || cmd[0] == "" {
			return nil, fmt.Errorf("command must be a string or array")
		}
		for i := range cmd {
			cmd[i] = expandPath(cmd[i])
		}
	}
	for _, arg := range args {
		cmd = append(cmd, expandPath(arg))
	}
	return cmd, nil
}

func bridgeSpecs(c *Config) []bridgeSpec {
	taken := map[string]bool{}
	for _, r := range installedRoutines(filepath.Join(c.WorkDir, "plugins")) {
		taken[r.Name] = true
	}
	var out []bridgeSpec
	for _, spec := range loadBridges(c) {
		if taken[spec.Name] || isBuiltinService(spec.Name) {
			continue
		}
		out = append(out, spec)
	}
	return out
}

func bridgeByName(c *Config, name string) (bridgeSpec, bool) {
	for _, spec := range bridgeSpecs(c) {
		if spec.Name == name {
			return spec, true
		}
	}
	return bridgeSpec{}, false
}

func bridgeWanted(c *Config, spec bridgeSpec) bool {
	sw := currentSwitches(c)
	if sw.Off[spec.Name] {
		return false
	}
	if on, ok := sw.On[spec.Name]; ok {
		return on
	}
	return spec.Enabled
}

type mcpBridge struct {
	spec       bridgeSpec
	c          *Config
	work       string
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     io.ReadCloser
	log        *os.File
	done       chan struct{}
	writeMu    sync.Mutex
	mu         sync.Mutex
	next       int64
	pending    map[string]chan json.RawMessage
	tools      []mcpTool
	ready      bool
	httpClient *http.Client
	ctx        context.Context
	cancel     context.CancelFunc
	closeOnce  sync.Once
	protocol   string
}

func newMCPBridge(c *Config, spec bridgeSpec) (*mcpBridge, error) {
	if spec.URL != "" {
		return newHTTPBridge(c, spec)
	}
	if len(spec.Command) == 0 {
		return nil, fmt.Errorf("no command")
	}
	if err := os.MkdirAll(filepath.Join(c.WorkDir, "services"), 0o755); err != nil {
		return nil, err
	}
	lf, err := os.OpenFile(filepath.Join(c.WorkDir, "services", spec.Name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(spec.Command[0], spec.Command[1:]...)
	cmd.Env = envWith(spec.Env)
	cmd.Stderr = lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		lf.Close()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		lf.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		lf.Close()
		return nil, err
	}
	b := &mcpBridge{
		spec: spec, c: c, work: c.WorkDir, cmd: cmd, stdin: stdin, stdout: stdout, log: lf,
		done: make(chan struct{}), pending: map[string]chan json.RawMessage{},
	}
	go func() {
		_ = cmd.Wait()
		close(b.done)
	}()
	go b.readLoop()
	return b, nil
}

func newHTTPBridge(c *Config, spec bridgeSpec) (*mcpBridge, error) {
	ctx, cancel := context.WithCancel(context.Background())
	return &mcpBridge{
		spec: spec, c: c, work: c.WorkDir,
		done: make(chan struct{}), pending: map[string]chan json.RawMessage{},
		httpClient: &http.Client{CheckRedirect: refuseRedirect},
		ctx:        ctx, cancel: cancel,
	}, nil
}

func refuseRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func envWith(extra map[string]string) []string {
	base := os.Environ()
	for k, v := range extra {
		pref := k + "="
		replaced := false
		for i, e := range base {
			if strings.HasPrefix(e, pref) {
				base[i] = pref + v
				replaced = true
			}
		}
		if !replaced {
			base = append(base, pref+v)
		}
	}
	return base
}

func (b *mcpBridge) exited() bool {
	if b.ctx != nil {
		select {
		case <-b.ctx.Done():
			return true
		default:
			return false
		}
	}
	select {
	case <-b.done:
		return true
	default:
		return false
	}
}

func (b *mcpBridge) kill() {
	if b.cancel != nil {
		b.cancel()
		b.closeOnce.Do(func() { close(b.done) })
		return
	}
	if b.cmd != nil && b.cmd.Process != nil {
		_ = syscall.Kill(-b.cmd.Process.Pid, syscall.SIGKILL)
	}
}

func (b *mcpBridge) stop() {
	if b.ctx != nil {
		b.kill()
		if b.log != nil {
			_ = b.log.Close()
			b.log = nil
		}
		return
	}
	if b.stdin != nil {
		_ = b.stdin.Close()
	}
	b.kill()
	select {
	case <-b.done:
	case <-time.After(2 * time.Second):
	}
	if b.log != nil {
		_ = b.log.Close()
		b.log = nil
	}
}

func (b *mcpBridge) readLoop() {
	r := bufio.NewReader(b.stdout)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > bridgeMaxLine {
			logf(b.work, "bridge %s: message too large", b.spec.Name)
			b.kill()
			return
		}
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			b.dispatch(line)
		}
		if err != nil {
			return
		}
	}
}

func (b *mcpBridge) dispatch(line []byte) {
	var msg wireMsg
	if json.Unmarshal(line, &msg) != nil {
		return
	}
	if msg.Method != "" && len(msg.ID) > 0 && string(msg.ID) != "null" {
		_ = b.writeMsg(wireMsg{
			JSONRPC: "2.0", ID: msg.ID,
			Error: &rpcErrorBody{Code: rpcMethodNotFound, Message: "method not found"},
		}, true)
		return
	}
	if len(msg.ID) == 0 || string(msg.ID) == "null" {
		return
	}
	b.mu.Lock()
	ch := b.pending[string(msg.ID)]
	delete(b.pending, string(msg.ID))
	b.mu.Unlock()
	if ch != nil {
		ch <- append([]byte(nil), line...)
	}
}

type wireMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcErrorBody   `json:"error,omitempty"`
}

func (b *mcpBridge) writeMsg(msg wireMsg, log bool) error {
	if b.spec.URL != "" {
		return b.httpNotify(msg, log)
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	_, err = b.stdin.Write(append(body, '\n'))
	if err == nil && log && msg.Method != "" {
		logMCP(b.c, "bridge "+b.spec.Name, msg.Method, msg.Params)
	}
	return err
}

func (b *mcpBridge) call(method string, params any, timeout time.Duration, log bool) (json.RawMessage, error) {
	if b.spec.URL != "" {
		return b.httpCall(method, params, timeout, log)
	}
	if b.exited() {
		return nil, fmt.Errorf("bridge closed")
	}
	rawParams, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.next++
	id := json.RawMessage(strconvI64(b.next))
	ch := make(chan json.RawMessage, 1)
	b.pending[string(id)] = ch
	b.mu.Unlock()
	if err := b.writeMsg(wireMsg{JSONRPC: "2.0", ID: id, Method: method, Params: rawParams}, log); err != nil {
		return nil, err
	}
	select {
	case raw := <-ch:
		var resp wireMsg
		if json.Unmarshal(raw, &resp) != nil {
			return nil, fmt.Errorf("bad bridge response")
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("%s", resp.Error.Message)
		}
		return resp.Result, nil
	case <-b.done:
		return nil, fmt.Errorf("bridge closed")
	case <-time.After(timeout):
		b.mu.Lock()
		delete(b.pending, string(id))
		b.mu.Unlock()
		return nil, fmt.Errorf("bridge timeout")
	}
}

func strconvI64(n int64) string {
	return fmt.Sprintf("%d", n)
}

func (b *mcpBridge) httpCall(method string, params any, timeout time.Duration, log bool) (json.RawMessage, error) {
	if b.exited() {
		return nil, fmt.Errorf("bridge closed")
	}
	rawParams, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.next++
	id := json.RawMessage(strconvI64(b.next))
	b.mu.Unlock()
	status, body, err := b.post(wireMsg{JSONRPC: "2.0", ID: id, Method: method, Params: rawParams}, timeout, log)
	if err != nil {
		return nil, err
	}
	return bridgeResult(status, body)
}

func (b *mcpBridge) httpNotify(msg wireMsg, log bool) error {
	if b.exited() {
		return fmt.Errorf("bridge closed")
	}
	msg.ID = nil
	status, _, err := b.post(msg, bridgeCallTimeout, log)
	if err != nil {
		return err
	}
	if status != http.StatusAccepted {
		return fmt.Errorf("bridge http %d", status)
	}
	return nil
}

func (b *mcpBridge) post(msg wireMsg, timeout time.Duration, log bool) (int, []byte, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return 0, nil, err
	}
	parent := context.Background()
	if b.ctx != nil {
		parent = b.ctx
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.spec.URL, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range b.spec.Headers {
		req.Header.Set(k, v)
	}
	if b.protocol != "" {
		req.Header.Set("MCP-Protocol-Version", b.protocol)
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		if b.exited() || errors.Is(err, context.Canceled) {
			return 0, nil, fmt.Errorf("bridge closed")
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, nil, fmt.Errorf("bridge timeout")
		}
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, bridgeMaxLine+1))
	if err != nil {
		return 0, nil, err
	}
	if len(raw) > bridgeMaxLine {
		return 0, nil, fmt.Errorf("message too large")
	}
	if log && msg.Method != "" {
		logMCP(b.c, "bridge "+b.spec.Name, msg.Method, msg.Params)
	}
	return resp.StatusCode, raw, nil
}

func bridgeResult(status int, body []byte) (json.RawMessage, error) {
	if status != http.StatusOK {
		return nil, fmt.Errorf("bridge http %d", status)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, fmt.Errorf("bad bridge response")
	}
	var resp wireMsg
	if json.Unmarshal(body, &resp) != nil {
		return nil, fmt.Errorf("bad bridge response")
	}
	if resp.Error != nil {
		if resp.Error.Message == "" {
			return nil, fmt.Errorf("bridge error")
		}
		return nil, fmt.Errorf("%s", resp.Error.Message)
	}
	return resp.Result, nil
}

func (b *mcpBridge) handshake() {
	var init struct {
		ProtocolVersion string         `json:"protocolVersion"`
		Capabilities    map[string]any `json:"capabilities"`
		ClientInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"clientInfo"`
	}
	init.ProtocolVersion = mcpProtocol
	init.Capabilities = map[string]any{}
	init.ClientInfo.Name = "goagent"
	init.ClientInfo.Version = version
	raw, err := b.call("initialize", init, bridgeCallTimeout, true)
	if err != nil {
		logf(b.work, "bridge %s: %v", b.spec.Name, err)
		b.kill()
		return
	}
	var agreed struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(raw, &agreed) != nil || agreed.ProtocolVersion == "" {
		logf(b.work, "bridge %s: bad initialize result", b.spec.Name)
		b.kill()
		return
	}
	b.protocol = agreed.ProtocolVersion
	if err := b.writeMsg(wireMsg{JSONRPC: "2.0", Method: "notifications/initialized"}, true); err != nil {
		logf(b.work, "bridge %s: %v", b.spec.Name, err)
		b.kill()
		return
	}
	tools, err := b.fetchTools()
	if err != nil {
		logf(b.work, "bridge %s: %v", b.spec.Name, err)
		b.kill()
		return
	}
	b.mu.Lock()
	b.tools = tools
	b.ready = true
	b.mu.Unlock()
	logf(b.work, "bridge %s: %d tools", b.spec.Name, len(tools))
}

func (b *mcpBridge) fetchTools() ([]mcpTool, error) {
	var out []mcpTool
	cursor := ""
	for page := 0; page < 20; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := b.call("tools/list", params, bridgeCallTimeout, true)
		if err != nil {
			return nil, err
		}
		var result struct {
			Tools []struct {
				Name        string          `json:"name"`
				Title       string          `json:"title"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"inputSchema"`
				Annotations json.RawMessage `json:"annotations"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if json.Unmarshal(raw, &result) != nil {
			return nil, fmt.Errorf("bad tools/list")
		}
		for _, tool := range result.Tools {
			if tool.Name == "" || strings.Contains(tool.Name, "__") {
				continue
			}
			out = append(out, bridgeTool(b.spec.Name, tool.Name, tool.Title, tool.Description, tool.InputSchema, tool.Annotations))
		}
		if result.NextCursor == "" || result.NextCursor == cursor {
			break
		}
		cursor = result.NextCursor
	}
	return out, nil
}

func bridgeTool(server, name, title, desc string, schema, annotations json.RawMessage) mcpTool {
	if title == "" {
		title = name
	}
	if desc == "" {
		desc = "Инструмент MCP " + server
	}
	parsed := map[string]any{"type": "object", "additionalProperties": true}
	rawSchema := ""
	if len(schema) > 0 && string(schema) != "null" {
		var obj map[string]any
		if json.Unmarshal(schema, &obj) == nil {
			parsed = obj
			rawSchema = string(schema)
		}
	}
	ann := map[string]any{"openWorldHint": true}
	if len(annotations) > 0 && string(annotations) != "null" {
		var obj map[string]any
		if json.Unmarshal(annotations, &obj) == nil {
			ann = obj
		}
	}
	return mcpTool{
		Name: namePrefix(server, name), Title: title, Description: desc,
		InputSchema: parsed, Annotations: ann, Execution: toolExecution(),
		upstream: name, schemaRaw: rawSchema,
	}
}

func namePrefix(server, tool string) string {
	return server + "__" + tool
}

func (b *mcpBridge) toolList() []mcpTool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.ready {
		return nil
	}
	return append([]mcpTool(nil), b.tools...)
}

func (b *mcpBridge) callTool(name string, args json.RawMessage, log bool) (map[string]any, *toolRPCError) {
	b.mu.Lock()
	ready := b.ready
	known := false
	for _, tool := range b.tools {
		if tool.upstream == name {
			known = true
			break
		}
	}
	b.mu.Unlock()
	if !ready {
		return toolText("мост ещё запускается: "+b.spec.Name, map[string]any{"status": "error"}, true), nil
	}
	if !known {
		return nil, &toolRPCError{rpcInvalidParams, "unknown tool: " + namePrefix(b.spec.Name, name)}
	}
	raw, err := b.call("tools/call", struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}{name, args}, bridgeCallTimeout, log)
	if err != nil {
		return toolText(err.Error(), map[string]any{"status": "error"}, true), nil
	}
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		return toolText(string(raw), nil, false), nil
	}
	return out, nil
}

func (s *supervisor) warnOnce(key, format string, args ...any) {
	s.warnMu.Lock()
	defer s.warnMu.Unlock()
	if s.warned[key] {
		return
	}
	if s.warned == nil {
		s.warned = map[string]bool{}
	}
	s.warned[key] = true
	logf(s.c.WorkDir, format, args...)
}

func (s *supervisor) bridgeTools() []mcpTool {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	list := make([]*mcpBridge, 0, len(s.bridges))
	for _, b := range s.bridges {
		list = append(list, b)
	}
	s.mu.Unlock()
	var out []mcpTool
	for _, b := range list {
		out = append(out, b.toolList()...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *supervisor) forwardBridge(name string, args json.RawMessage, log bool) (map[string]any, *toolRPCError, bool) {
	server, tool, ok := strings.Cut(name, "__")
	if !ok || server == "" || tool == "" {
		return nil, nil, false
	}
	if _, known := bridgeByName(s.c, server); !known {
		return nil, nil, false
	}
	s.mu.Lock()
	b := s.bridges[server]
	alive := b != nil && !b.exited()
	s.mu.Unlock()
	if !alive {
		return toolText("мост не запущен: "+server, map[string]any{"status": "error"}, true), nil, true
	}
	res, callErr := b.callTool(tool, args, log)
	return res, callErr, true
}

func (s *supervisor) ensureBridge(spec bridgeSpec) {
	if b := s.bridges[spec.Name]; b != nil && !b.exited() && b.spec.key() == spec.key() {
		return
	}
	if s.bridges[spec.Name] != nil {
		s.stopBridge(spec.Name)
	}
	b, err := newMCPBridge(s.c, spec)
	if err != nil {
		logf(s.c.WorkDir, "bridge %s: %v", spec.Name, err)
		return
	}
	s.bridges[spec.Name] = b
	go b.handshake()
	logf(s.c.WorkDir, "bridge %s: started", spec.Name)
}

func (s *supervisor) stopBridge(name string) {
	b := s.bridges[name]
	if b == nil {
		return
	}
	b.stop()
	delete(s.bridges, name)
	logf(s.c.WorkDir, "bridge %s: stopped", name)
}

func (s *supervisor) syncBridges(want map[string]bridgeSpec) {
	for name, b := range s.bridges {
		spec, ok := want[name]
		if ok && !b.exited() && b.spec.key() == spec.key() {
			continue
		}
		s.stopBridge(name)
	}
	for name, spec := range want {
		if b := s.bridges[name]; b != nil && !b.exited() {
			continue
		}
		s.ensureBridge(spec)
	}
}
