package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Служба живёт между опросами: агент её поднимает и гасит.
// Рутина по-прежнему запускается на одно задание.
// web, slow, tasks и update включены сразу. mcp — только после start.

const (
	serviceWeb      = "web"
	serviceMCP      = "mcp"
	serviceRender   = "render"
	serviceSlow     = "slow"
	serviceTasks    = "tasks"
	serviceUpdate   = "update"
	serviceShell    = "shell"
	serviceTelegram = "telegram"
)

var (
	sup      *supervisor
	switchMu sync.Mutex
)

type pluginSwitches struct {
	Off map[string]bool `json:"off,omitempty"`
	On  map[string]bool `json:"on,omitempty"`
}

type liveProc struct {
	cmd        *exec.Cmd
	log        *os.File
	done       chan struct{}
	spec       string
	adoptedPID int
}

func (p *liveProc) processID() int {
	if p == nil {
		return 0
	}
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return p.adoptedPID
}

func (p *liveProc) exited() bool {
	if p.done != nil {
		select {
		case <-p.done:
			return true
		default:
			return false
		}
	}
	pid := p.processID()
	if pid <= 0 {
		return true
	}
	return syscall.Kill(pid, 0) != nil
}

type supervisor struct {
	c          *Config
	dc         *DiskClient
	configPath string
	mu         sync.Mutex
	web        *http.Server
	mcp        *http.Server
	webAddr    string
	mcpAddr    string
	ext        map[string]*liveProc
	bridges    map[string]*mcpBridge
	tg         *tgProc
	inHTTP     atomic.Bool
	warnMu     sync.Mutex
	warned     map[string]bool
}

func newSupervisor(c *Config, dc *DiskClient) *supervisor {
	return &supervisor{c: c, dc: dc, ext: map[string]*liveProc{}, bridges: map[string]*mcpBridge{}}
}

func (c *Config) webListen() string { return loopbackAddr(c.WebAddr, "127.0.0.1:8755") }
func (c *Config) mcpListen() string { return loopbackAddr(c.MCPAddr, "127.0.0.1:8756") }

func loopbackAddr(addr, fallback string) string {
	if strings.TrimSpace(addr) == "" {
		return fallback
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil || (host != "127.0.0.1" && host != "localhost" && host != "::1") {
		return fallback
	}
	return addr
}

func switchesPath(c *Config) string {
	return filepath.Join(c.WorkDir, "state", "plugins.state.json")
}

func readSwitches(path string) pluginSwitches {
	b, err := os.ReadFile(path)
	if err != nil {
		return pluginSwitches{}
	}
	var sw pluginSwitches
	if json.Unmarshal(b, &sw) != nil {
		return pluginSwitches{}
	}
	return sw
}

func writeSwitches(path string, sw pluginSwitches) error {
	if sw.Off != nil && len(sw.Off) == 0 {
		sw.Off = nil
	}
	if sw.On != nil && len(sw.On) == 0 {
		sw.On = nil
	}
	b, err := json.MarshalIndent(sw, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func withSwitches(c *Config, fn func(*pluginSwitches)) error {
	switchMu.Lock()
	defer switchMu.Unlock()
	sw := readSwitches(switchesPath(c))
	if sw.Off == nil {
		sw.Off = map[string]bool{}
	}
	if sw.On == nil {
		sw.On = map[string]bool{}
	}
	fn(&sw)
	return writeSwitches(switchesPath(c), sw)
}

func currentSwitches(c *Config) pluginSwitches {
	switchMu.Lock()
	defer switchMu.Unlock()
	return readSwitches(switchesPath(c))
}

func pluginAllowed(c *Config, name string) bool {
	return !currentSwitches(c).Off[name]
}

func pluginAllowedDir(pluginDir, name string) bool {
	return !readSwitches(filepath.Join(filepath.Dir(pluginDir), "state", "plugins.state.json")).Off[name]
}

func serviceWanted(c *Config, name string) bool {
	sw := currentSwitches(c)
	if sw.Off[name] {
		return false
	}
	if on, ok := sw.On[name]; ok {
		return on
	}
	switch name {
	case serviceWeb, serviceSlow, serviceTasks, serviceUpdate:
		return true
	default:
		return false
	}
}

func checkPluginName(name string) error {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return fmt.Errorf("bad plugin name")
	}
	return nil
}

func isBuiltinService(name string) bool {
	switch name {
	case serviceWeb, serviceMCP, serviceRender, serviceSSH, serviceSlow, serviceTasks, serviceUpdate, serviceShell, serviceTelegram:
		return true
	default:
		return false
	}
}

func isService(c *Config, name string) bool {
	if isBuiltinService(name) {
		return true
	}
	if _, ok := bridgeByName(c, name); ok {
		return true
	}
	m, ok := loadPlugin(filepath.Join(c.WorkDir, "plugins"), name)
	return ok && m.Kind == "service"
}

type pluginView struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Builtin     bool   `json:"builtin"`
	Fixed       bool   `json:"fixed,omitempty"`
	Allowed     bool   `json:"allowed"`
	Enabled     bool   `json:"enabled"`
	Running     bool   `json:"running"`
	Addr        string `json:"addr,omitempty"`
	Description string `json:"description,omitempty"`
	Status      string `json:"status,omitempty"`
}

func describePlugins(c *Config) []pluginView {
	out := []pluginView{
		builtinView(c, serviceWeb, "Веб-интерфейс управления плагинами. Эта страница.", c.webListen()),
		builtinView(c, serviceMCP, "MCP. Первый способ доступа.", c.mcpListen()),
		reverseServiceView(c),
		pollServiceView(c, serviceSlow, "Файловый MCP через Яндекс Диск. Третий способ, если MCP и обратный SSH недоступны."),
		pollServiceView(c, serviceTasks, "Задания tasks/ и отчёты results/. Четвёртый способ, если MCP недоступен."),
		pollServiceView(c, serviceUpdate, "Обновления и установка плагинов с Диска."),
		shellServiceView(c),
		renderServiceView(c),
		telegramServiceView(c),
	}
	for _, r := range installedRoutines(filepath.Join(c.WorkDir, "plugins")) {
		if isBuiltinService(r.Name) {
			continue
		}
		item := pluginView{
			Name: r.Name, Kind: r.Kind, Allowed: r.Allowed,
			Description: r.Description, Running: sup.running(r.Name),
		}
		if r.Kind == "service" {
			item.Enabled = serviceWanted(c, r.Name)
		} else {
			item.Enabled = r.Allowed
		}
		out = append(out, item)
	}
	for _, spec := range bridgeSpecs(c) {
		out = append(out, pluginView{
			Name: spec.Name, Kind: "bridge", Builtin: true,
			Description: bridgeBlurb(spec),
			Allowed:     pluginAllowed(c, spec.Name), Enabled: bridgeWanted(c, spec),
			Running: sup.running(spec.Name),
		})
	}
	return out
}

func shellServiceView(c *Config) pluginView {
	on := c == nil || !c.ShellOff
	return pluginView{
		Name: serviceShell, Kind: "service", Builtin: true, Fixed: true,
		Allowed: true, Enabled: on, Running: on,
		Description: "Команды shell из белого списка. Выключено — инструмента нет и команда не запускается.",
	}
}

func applyShellService(c *Config, path, action string) error {
	off := false
	switch action {
	case "start", "allow":
	case "stop", "forbid":
		off = true
	case "redownload":
		return fmt.Errorf("builtin service: %s", serviceShell)
	default:
		return fmt.Errorf("unknown action: %s", action)
	}
	if path == "" {
		return errors.New("нет config.json")
	}
	if err := saveShellOff(path, off); err != nil {
		return err
	}
	if c != nil {
		c.ShellOff = off
	}
	return nil
}

func renderServiceView(c *Config) pluginView {
	dir, preset, remote, on := renderSnapshot(c)
	live := renderWatchCard(c)
	status := ""
	if on {
		switch {
		case live.Rendering:
			status = "идёт в DaVinci"
		case live.Outcome != "":
			status = live.Outcome
		case live.Known:
			status = "ждёт финал DaVinci"
		case live.Detail != "":
			status = live.Detail
		}
	}
	return pluginView{
		Name: serviceRender, Kind: "service", Builtin: true, Fixed: true,
		Allowed: true, Enabled: on, Running: on,
		Description: "Слежение за рендером DaVinci.", Status: joinRenderStatus(status, preset, remote), Addr: dir,
	}
}

func joinRenderStatus(status, preset, remote string) string {
	var parts []string
	for _, part := range []string{status, strings.TrimSpace(preset), strings.TrimSpace(remote)} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " · ")
}

func applyRenderService(c *Config, path, action string) error {
	switch action {
	case "start", "allow":
		return setRenderWatch(c, path, true)
	case "stop", "forbid":
		return setRenderWatch(c, path, false)
	case "redownload":
		return fmt.Errorf("builtin service: %s", serviceRender)
	default:
		return fmt.Errorf("unknown action: %s", action)
	}
}

func pollServiceView(c *Config, name, desc string) pluginView {
	on := serviceWanted(c, name)
	return pluginView{
		Name: name, Kind: "service", Builtin: true, Description: desc,
		Allowed: pluginAllowed(c, name), Enabled: on, Running: on,
	}
}

func builtinView(c *Config, name, desc, addr string) pluginView {
	return pluginView{
		Name: name, Kind: "service", Builtin: true, Description: desc,
		Allowed: pluginAllowed(c, name), Enabled: serviceWanted(c, name),
		Running: sup.running(name), Addr: addr,
	}
}

func (s *supervisor) running(name string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch name {
	case serviceWeb:
		return s.web != nil
	case serviceMCP:
		return s.mcp != nil
	case serviceTelegram:
		return s.tg != nil && !s.tg.exited()
	default:
		if b := s.bridges[name]; b != nil && !b.exited() {
			return true
		}
		p := s.ext[name]
		return p != nil && !p.exited()
	}
}

func (s *supervisor) kick() {
	if s == nil {
		return
	}
	if s.inHTTP.Load() {
		time.AfterFunc(30*time.Millisecond, s.reconcile)
		return
	}
	s.reconcile()
}

// Переключатели читаются до захвата s.mu: список плагинов берёт тот же
// мьютекс в обратном порядке, и удержание обоих сразу зависает.
func (s *supervisor) reconcile() {
	if s == nil {
		return
	}
	webOn := serviceWanted(s.c, serviceWeb)
	mcpOn := serviceWanted(s.c, serviceMCP)
	sshOn := serviceWanted(s.c, serviceSSH)
	tgOn := serviceWanted(s.c, serviceTelegram)
	tgToken := ""
	if tgOn {
		tgToken = strings.TrimSpace(telegramSnapshot(s.c).Token)
	}
	want := map[string]bool{}
	taken := map[string]bool{}
	for _, r := range installedRoutines(filepath.Join(s.c.WorkDir, "plugins")) {
		taken[r.Name] = true
		if r.Kind == "service" && !isBuiltinService(r.Name) && serviceWanted(s.c, r.Name) {
			want[r.Name] = true
		}
	}
	bridgeWant := map[string]bridgeSpec{}
	listed, skipped, err := readBridgeFile(s.c)
	if err != nil {
		s.warnOnce("mcp.json", "mcp.json: %v", err)
	}
	for _, name := range skipped {
		s.warnOnce("bridge-skip:"+name, "bridge %s: remote и sse не поднимаются", name)
	}
	for _, spec := range listed {
		if taken[spec.Name] || isBuiltinService(spec.Name) {
			s.warnOnce("bridge-name:"+spec.Name, "bridge %s: имя занято", spec.Name)
			continue
		}
		if bridgeWanted(s.c, spec) {
			bridgeWant[spec.Name] = spec
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if webOn {
		s.ensureWeb()
	} else {
		s.closeServer(&s.web)
	}
	if mcpOn {
		s.ensureMCP()
	} else {
		s.closeServer(&s.mcp)
	}
	for name := range want {
		s.ensureExt(name)
	}
	for name := range s.ext {
		if name == serviceSSH {
			continue
		}
		if want[name] && !s.ext[name].exited() {
			continue
		}
		s.stopExt(name)
		if want[name] {
			s.ensureExt(name)
		}
	}
	s.syncReverse(sshOn)
	s.syncBridges(bridgeWant)
	s.syncTelegram(tgToken)
}

func (s *supervisor) ensureWeb() {
	if s.web != nil {
		return
	}
	ln, err := net.Listen("tcp", s.c.webListen())
	if err != nil {
		logf(s.c.WorkDir, "web: %v", err)
		return
	}
	srv := &http.Server{Handler: s.webMux()}
	s.web = srv
	s.webAddr = ln.Addr().String()
	go func() {
		err := srv.Serve(ln)
		s.mu.Lock()
		if s.web == srv {
			s.web = nil
		}
		s.mu.Unlock()
		if err != nil && err != http.ErrServerClosed {
			logf(s.c.WorkDir, "web: %v", err)
		}
	}()
	logf(s.c.WorkDir, "web: http://%s", s.webAddr)
}

func (s *supervisor) ensureMCP() {
	if s.mcp != nil {
		return
	}
	ln, err := net.Listen("tcp", s.c.mcpListen())
	if err != nil {
		logf(s.c.WorkDir, "mcp: %v", err)
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", s.handleMCP)
	srv := &http.Server{Handler: mux}
	s.mcp = srv
	s.mcpAddr = ln.Addr().String()
	go func() {
		err := srv.Serve(ln)
		s.mu.Lock()
		if s.mcp == srv {
			s.mcp = nil
		}
		s.mu.Unlock()
		if err != nil && err != http.ErrServerClosed {
			logf(s.c.WorkDir, "mcp: %v", err)
		}
	}()
	logf(s.c.WorkDir, "mcp: http://%s/mcp", s.mcpAddr)
}

func (s *supervisor) closeServer(srv **http.Server) {
	if *srv == nil {
		return
	}
	(*srv).Close()
	*srv = nil
}

func (s *supervisor) ensureExt(name string) {
	if p := s.ext[name]; p != nil {
		if !p.exited() {
			return
		}
		if p.log != nil {
			p.log.Close()
		}
	}
	bin := s.c.routinePath(name)
	if _, err := os.Stat(bin); err != nil {
		logf(s.c.WorkDir, "service %s: %v", name, err)
		return
	}
	if err := os.MkdirAll(filepath.Join(s.c.WorkDir, "services"), 0o755); err != nil {
		logf(s.c.WorkDir, "service %s: %v", name, err)
		return
	}
	logPath := filepath.Join(s.c.WorkDir, "services", name+".log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		logf(s.c.WorkDir, "service %s: %v", name, err)
		return
	}
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "GOAGENT_WORKDIR="+s.c.WorkDir, "GOAGENT_SERVICE="+name)
	cmd.Stdout = lf
	cmd.Stderr = lf
	// Своя группа: остановка убивает службу вместе с её дочерними процессами.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		lf.Close()
		logf(s.c.WorkDir, "service %s: %v", name, err)
		return
	}
	done := make(chan struct{})
	proc := &liveProc{cmd: cmd, log: lf, done: done}
	s.ext[name] = proc
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	logf(s.c.WorkDir, "service %s: started", name)
}

func (s *supervisor) stopExt(name string) {
	p := s.ext[name]
	if p == nil {
		return
	}
	if pid := p.processID(); pid > 1 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		if syscall.Kill(pid, 0) == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	if p.done != nil {
		select {
		case <-p.done:
		case <-time.After(2 * time.Second):
		}
	}
	if p.log != nil {
		p.log.Close()
	}
	delete(s.ext, name)
	logf(s.c.WorkDir, "service %s: stopped", name)
}

func (s *supervisor) stopName(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopExt(name)
}

func (s *supervisor) shutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeServer(&s.web)
	s.closeServer(&s.mcp)
	s.stopTelegram()
	for name := range s.ext {
		s.stopExt(name)
	}
	for name := range s.bridges {
		s.stopBridge(name)
	}
}

func (s *supervisor) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.inHTTP.Store(true)
	defer s.inHTTP.Store(false)
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	body, code := answerMCPHTTP(s.c, s.dc, raw)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if code != http.StatusAccepted && len(body) > 0 {
		_, _ = w.Write(body)
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func answerMCPHTTP(c *Config, dc *DiskClient, raw []byte) ([]byte, int) {
	statePath := agentStatePath(c)
	st := loadState(statePath)
	if !jsonObject(raw) {
		body, _ := rpcFail(nil, rpcParseError, "parse error")
		return body, http.StatusOK
	}
	var msg rpcMessage
	if json.Unmarshal(raw, &msg) != nil {
		body, _ := rpcFail(nil, rpcParseError, "parse error")
		return body, http.StatusOK
	}
	if isNotification(msg) {
		if msg.Method == "notifications/cancelled" {
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			cancelRunningRequest(p.RequestID)
		}
		handleNotification(c, st, "http", msg)
		_ = saveState(statePath, st)
		return nil, http.StatusAccepted
	}
	inc := mcpIncoming{Raw: raw, Msg: msg, WaitTask: true, Item: Item{
		Name: "http.json",
		Path: "mcp-http/" + fmt.Sprint(time.Now().UnixNano()),
	}}
	body, err := dispatchMCP(c, dc, st, inc, map[string]bool{})
	if err != nil {
		body, _ = rpcFail(msg.ID, rpcInternal, err.Error())
	}
	_ = saveState(statePath, st)
	sweepEmptyMCPArtifacts(c)
	return body, http.StatusOK
}

func runPluginsTool(c *Config, dc *DiskClient, args json.RawMessage) (map[string]any, *toolRPCError) {
	var p struct {
		Action string `json:"action"`
		Name   string `json:"name"`
	}
	if err := unmarshalExact(args, &p); err != nil || p.Action == "" {
		return nil, &toolRPCError{rpcInvalidParams, "action is required"}
	}
	if p.Action != "list" {
		if err := checkPluginName(p.Name); err != nil {
			return nil, &toolRPCError{rpcInvalidParams, err.Error()}
		}
	}
	if p.Name == serviceRender && p.Action != "list" {
		path := ""
		if sup != nil {
			path = sup.configPath
		}
		if err := applyRenderService(c, path, p.Action); err != nil {
			return nil, &toolRPCError{rpcInvalidParams, err.Error()}
		}
		return toolText(p.Action+" "+p.Name, map[string]any{"action": p.Action, "name": p.Name}, false), nil
	}
	if p.Name == serviceShell && p.Action != "list" {
		path := ""
		if sup != nil {
			path = sup.configPath
		}
		if err := applyShellService(c, path, p.Action); err != nil {
			return nil, &toolRPCError{rpcInvalidParams, err.Error()}
		}
		return toolText(p.Action+" "+p.Name, map[string]any{"action": p.Action, "name": p.Name}, false), nil
	}
	switch p.Action {
	case "list":
		items := describePlugins(c)
		b, _ := json.MarshalIndent(items, "", "  ")
		return toolText(string(b), map[string]any{"plugins": items}, false), nil
	case "allow":
		if err := withSwitches(c, func(sw *pluginSwitches) { delete(sw.Off, p.Name) }); err != nil {
			return nil, &toolRPCError{rpcInternal, err.Error()}
		}
	case "forbid":
		if err := withSwitches(c, func(sw *pluginSwitches) {
			sw.Off[p.Name] = true
			if isService(c, p.Name) {
				sw.On[p.Name] = false
			}
		}); err != nil {
			return nil, &toolRPCError{rpcInternal, err.Error()}
		}
	case "start":
		if !isService(c, p.Name) {
			return nil, &toolRPCError{rpcInvalidParams, "not a service: " + p.Name}
		}
		if err := withSwitches(c, func(sw *pluginSwitches) {
			delete(sw.Off, p.Name)
			sw.On[p.Name] = true
		}); err != nil {
			return nil, &toolRPCError{rpcInternal, err.Error()}
		}
	case "stop":
		if !isService(c, p.Name) {
			return nil, &toolRPCError{rpcInvalidParams, "not a service: " + p.Name}
		}
		if err := withSwitches(c, func(sw *pluginSwitches) { sw.On[p.Name] = false }); err != nil {
			return nil, &toolRPCError{rpcInternal, err.Error()}
		}
	case "redownload":
		if err := redownloadPlugin(c, dc, p.Name); err != nil {
			return nil, &toolRPCError{rpcInvalidParams, err.Error()}
		}
	default:
		return nil, &toolRPCError{rpcInvalidParams, "unknown action: " + p.Action}
	}
	if sup != nil {
		sup.kick()
	}
	return toolText(p.Action+" "+p.Name, map[string]any{"action": p.Action, "name": p.Name}, false), nil
}

func redownloadPlugin(c *Config, dc *DiskClient, name string) error {
	if err := checkPluginName(name); err != nil {
		return err
	}
	if isBuiltinService(name) {
		return fmt.Errorf("builtin service: %s", name)
	}
	if _, ok := bridgeByName(c, name); ok {
		return fmt.Errorf("bridge is configured in mcp.json: %s", name)
	}
	if sup != nil {
		sup.stopName(name)
	}
	dir := filepath.Join(c.WorkDir, "plugins")
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, e := range entries {
		remove := e.Name() == name+".plugin.json"
		if id, ok := routineID(e.Name()); ok && id == name {
			remove = true
		}
		if remove {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	if err := processPlugins(c, dc); err != nil {
		return err
	}
	if _, err := os.Stat(c.routinePath(name)); err != nil {
		if _, err2 := os.Stat(manifestFile(dir, name)); err2 != nil {
			return fmt.Errorf("plugin not on disk: %s", name)
		}
	}
	return nil
}

func toolText(text string, structured map[string]any, isErr bool) map[string]any {
	return map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": text}},
		"structuredContent": structured,
		"isError":           isErr,
	}
}

func (s *supervisor) webMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/plugins", s.apiPlugins)
	mux.HandleFunc("/api/allowlist", s.apiAllowlist)
	mux.HandleFunc("/api/transfers", s.apiTransfers)
	mux.HandleFunc("/api/notifications", s.apiNotifications)
	mux.HandleFunc("/api/capabilities", s.apiCapabilities)
	mux.HandleFunc("/api/digest", s.apiDigest)
	mux.HandleFunc("/api/reverse", s.apiReverse)
	mux.HandleFunc("/api/yandex", s.apiYandex)
	mux.HandleFunc("/api/config", s.apiConfigFile)
	mux.HandleFunc("/api/launch", s.apiLaunch)
	mux.HandleFunc("/api/queue", s.apiQueue)
	mux.HandleFunc("/api/publicdir", s.apiPublicDir)
	mux.HandleFunc("/api/restricted", s.apiRestricted)
	mux.HandleFunc("/api/mcplog", s.apiMCPLog)
	mux.HandleFunc("/api/shell", s.apiShell)
	mux.HandleFunc("/api/shell-ask", s.apiShellAsk)
	mux.HandleFunc("/api/render", s.apiRender)
	mux.HandleFunc("/api/telegram", s.apiTelegram)
	mux.HandleFunc("/api/choose", s.apiChoose)
	mux.HandleFunc("/", s.webPage)
	return mux
}

func (s *supervisor) apiPlugins(w http.ResponseWriter, r *http.Request) {
	s.inHTTP.Store(true)
	defer s.inHTTP.Store(false)
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet {
		out := map[string]any{"plugins": describePlugins(s.c)}
		if ask := pendingAllowlistView(s.c); ask != nil {
			out["allowlist"] = ask
		}
		if asks := listShellAsks(s.c); len(asks) > 0 {
			out["shell"] = asks
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Action string `json:"action"`
		Name   string `json:"name"`
	}
	if json.NewDecoder(r.Body).Decode(&p) != nil || p.Action == "" {
		writeAPIError(w, "action is required")
		return
	}
	raw, _ := json.Marshal(p)
	res, callErr := runPluginsTool(s.c, s.dc, raw)
	if callErr != nil {
		writeAPIError(w, callErr.Message)
		return
	}
	_ = json.NewEncoder(w).Encode(res["structuredContent"])
}

func (s *supervisor) apiAllowlist(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		names := []string{}
		if s.configPath != "" {
			got, ok, err := readAllowlist(s.configPath)
			if err != nil {
				writeAPIError(w, err.Error())
				return
			}
			if ok {
				names = got
			} else if s.c != nil {
				names = append([]string(nil), s.c.Allowlist...)
			}
		} else if s.c != nil {
			names = append([]string(nil), s.c.Allowlist...)
		}
		if names == nil {
			names = []string{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"names": names})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Action string    `json:"action"`
		Names  *[]string `json:"names"`
	}
	if json.NewDecoder(r.Body).Decode(&p) != nil {
		writeAPIError(w, "action is required")
		return
	}
	if p.Names != nil && p.Action == "" {
		names, err := cleanAllowlist(*p.Names)
		if err != nil {
			writeAPIError(w, err.Error())
			return
		}
		if s.configPath == "" {
			writeAPIError(w, "нет пути к config.json")
			return
		}
		if err := updateAllowlistFile(s.configPath, names); err != nil {
			writeAPIError(w, err.Error())
			return
		}
		setAllowlist(s.c, names)
		notifyResource("goagent://allowlist")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"names": names})
		return
	}
	yes := false
	switch p.Action {
	case "approve":
		yes = true
	case "reject":
	default:
		writeAPIError(w, "action approve or reject is required")
		return
	}
	if s.configPath == "" {
		writeAPIError(w, "нет пути к config.json")
		return
	}
	if err := settleAllowlist(s.configPath, s.c, yes); err != nil {
		writeAPIError(w, err.Error())
		return
	}
	status := "rejected"
	if yes {
		status = "updated"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": status})
}

func (s *supervisor) apiQueue(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		upload, download, steps := 0, 0, 0
		if s.c != nil {
			upload, download, steps = s.c.UploadParallel, s.c.DownloadParallel, s.c.MaxChainSteps
		}
		dir := ""
		if s.c != nil {
			dir = s.c.DownloadDir
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"upload": upload, "download": download, "steps": steps, "dir": dir})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Upload   int     `json:"upload"`
		Download int     `json:"download"`
		Steps    int     `json:"steps"`
		Dir      *string `json:"dir"`
	}
	if json.NewDecoder(r.Body).Decode(&p) != nil {
		writeAPIError(w, "bad json")
		return
	}
	if p.Upload < 0 || p.Download < 0 || p.Steps < 0 {
		writeAPIError(w, "число больше нуля")
		return
	}
	if s.configPath == "" {
		writeAPIError(w, "нет config.json")
		return
	}
	if err := saveQueueSettings(s.configPath, p.Upload, p.Download, p.Steps, p.Dir); err != nil {
		writeAPIError(w, err.Error())
		return
	}
	setQueue(s.c, p.Upload, p.Download, p.Steps, p.Dir)
	dir := ""
	if s.c != nil {
		dir = s.c.DownloadDir
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"upload": p.Upload, "download": p.Download, "steps": p.Steps, "dir": dir})
}

func (s *supervisor) apiPublicDir(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		dir := ""
		if s.c != nil {
			dir = s.c.DownloadDir
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"dir": dir})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Dir *string `json:"dir"`
	}
	if json.NewDecoder(r.Body).Decode(&p) != nil || p.Dir == nil {
		writeAPIError(w, "bad json")
		return
	}
	if s.configPath == "" {
		writeAPIError(w, "нет config.json")
		return
	}
	dir := strings.TrimSpace(*p.Dir)
	if dir != "" {
		if msg := pathBlock(s.c, dir); msg != "" {
			writeAPIError(w, msg)
			return
		}
	}
	if err := saveDownloadDir(s.configPath, dir); err != nil {
		writeAPIError(w, err.Error())
		return
	}
	if s.c != nil {
		s.c.DownloadDir = dir
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"dir": dir})
}

func (s *supervisor) apiRestricted(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		dirs, allow, allowDirs := []string{}, false, []string{}
		if s.configPath != "" {
			var err error
			dirs, allow, allowDirs, err = readFolderAccess(s.configPath)
			if err != nil {
				writeAPIError(w, err.Error())
				return
			}
		} else if s.c != nil {
			dirs = append([]string(nil), s.c.Restricted...)
			allow = s.c.FolderAllow
			allowDirs = append([]string(nil), s.c.AllowDirs...)
		}
		if dirs == nil {
			dirs = []string{}
		}
		if allowDirs == nil {
			allowDirs = []string{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"dirs": dirs, "allow": allow, "allow_dirs": allowDirs})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Dirs      *[]string `json:"dirs"`
		Allow     *bool     `json:"allow"`
		AllowDirs *[]string `json:"allow_dirs"`
	}
	if json.NewDecoder(r.Body).Decode(&p) != nil {
		writeAPIError(w, "bad json")
		return
	}
	var dirs, allowDirs []string
	if p.Dirs != nil {
		var err error
		dirs, err = cleanRestricted(*p.Dirs)
		if err != nil {
			writeAPIError(w, err.Error())
			return
		}
		p.Dirs = &dirs
	}
	if p.AllowDirs != nil {
		var err error
		allowDirs, err = cleanAllowDirs(*p.AllowDirs)
		if err != nil {
			writeAPIError(w, err.Error())
			return
		}
		p.AllowDirs = &allowDirs
	}
	if s.configPath == "" {
		writeAPIError(w, "нет config.json")
		return
	}
	if err := saveFolderAccess(s.configPath, p.Dirs, p.Allow, p.AllowDirs); err != nil {
		writeAPIError(w, err.Error())
		return
	}
	curDirs, curAllow, curAllowDirs := []string{}, false, []string{}
	if s.c != nil {
		curDirs, curAllow, curAllowDirs = append([]string(nil), s.c.Restricted...), s.c.FolderAllow, append([]string(nil), s.c.AllowDirs...)
	}
	if p.Dirs != nil {
		curDirs = dirs
	}
	if p.Allow != nil {
		curAllow = *p.Allow
	}
	if p.AllowDirs != nil {
		curAllowDirs = allowDirs
	}
	setFolderAccess(s.c, curDirs, curAllow, curAllowDirs)
	notifyResource("goagent://folders")
	if curDirs == nil {
		curDirs = []string{}
	}
	if curAllowDirs == nil {
		curAllowDirs = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"dirs": curDirs, "allow": curAllow, "allow_dirs": curAllowDirs})
}

func (s *supervisor) apiShell(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		off := false
		if s.configPath != "" {
			var err error
			off, err = readShellOff(s.configPath)
			if err != nil {
				writeAPIError(w, err.Error())
				return
			}
		} else if s.c != nil {
			off = s.c.ShellOff
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"off": off})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Off *bool `json:"off"`
	}
	if json.NewDecoder(r.Body).Decode(&p) != nil || p.Off == nil {
		writeAPIError(w, "bad json")
		return
	}
	if s.configPath == "" {
		writeAPIError(w, "нет config.json")
		return
	}
	if err := saveShellOff(s.configPath, *p.Off); err != nil {
		writeAPIError(w, err.Error())
		return
	}
	if s.c != nil {
		s.c.ShellOff = *p.Off
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"off": s.c != nil && s.c.ShellOff})
}

func (s *supervisor) apiShellAsk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		ID     string `json:"id"`
		Action string `json:"action"`
	}
	if json.NewDecoder(r.Body).Decode(&p) != nil || p.ID == "" {
		writeAPIError(w, "id is required")
		return
	}
	yes := false
	switch p.Action {
	case "approve":
		yes = true
	case "reject":
	default:
		writeAPIError(w, "action approve or reject is required")
		return
	}
	if err := answerShellAsk(s.c, p.ID, yes); err != nil {
		writeAPIError(w, err.Error())
		return
	}
	status := "rejected"
	if yes {
		status = "approved"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": status})
}

func (s *supervisor) apiMCPLog(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		on, skip := false, false
		if s.configPath != "" {
			var err error
			on, skip, err = readMCPLog(s.configPath)
			if err != nil {
				writeAPIError(w, err.Error())
				return
			}
		} else if s.c != nil {
			on, skip = s.c.MCPLog, s.c.MCPLogSkipRender
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"on": on, "skip_render": skip})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		On         *bool `json:"on"`
		SkipRender *bool `json:"skip_render"`
	}
	if json.NewDecoder(r.Body).Decode(&p) != nil || (p.On == nil && p.SkipRender == nil) {
		writeAPIError(w, "bad json")
		return
	}
	if s.configPath == "" {
		writeAPIError(w, "нет config.json")
		return
	}
	if p.On != nil {
		if err := saveMCPLog(s.configPath, *p.On); err != nil {
			writeAPIError(w, err.Error())
			return
		}
		if s.c != nil {
			s.c.MCPLog = *p.On
		}
	}
	if p.SkipRender != nil {
		if err := saveMCPLogSkipRender(s.configPath, *p.SkipRender); err != nil {
			writeAPIError(w, err.Error())
			return
		}
		if s.c != nil {
			s.c.MCPLogSkipRender = *p.SkipRender
		}
	}
	on, skip := false, false
	if s.c != nil {
		on, skip = s.c.MCPLog, s.c.MCPLogSkipRender
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"on": on, "skip_render": skip})
}

func (s *supervisor) apiRender(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		dir, preset, remote, on := renderSnapshot(s.c)
		names, errText := presetNames(s.c)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"dir": dir, "preset": preset, "remote": remote, "on": on,
			"presets": names, "preset_error": errText,
		})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Action string `json:"action"`
		Dir    string `json:"dir"`
		Preset string `json:"preset"`
		Remote string `json:"remote"`
	}
	if json.NewDecoder(r.Body).Decode(&p) != nil {
		writeAPIError(w, "bad json")
		return
	}
	if p.Action == "stop" {
		if err := stopRenderWatch(s.c, s.configPath); err != nil {
			writeAPIError(w, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "stopped"})
		return
	}
	if p.Action != "" && p.Action != "save" {
		writeAPIError(w, "action stop is required")
		return
	}
	dir := strings.TrimSpace(p.Dir)
	preset := strings.TrimSpace(p.Preset)
	remote := strings.TrimSpace(p.Remote)
	if remote != "" {
		if _, err := normalizeDiskPath(remote); err != nil {
			writeAPIError(w, err.Error())
			return
		}
	}
	if strings.HasPrefix(preset, "-") {
		writeAPIError(w, "нужен пресет")
		return
	}
	if s.configPath != "" {
		if err := saveRenderSettings(s.configPath, dir, preset, remote, false); err != nil {
			writeAPIError(w, err.Error())
			return
		}
	}
	setRender(s.c, dir, preset, remote, false)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"dir": dir, "preset": preset, "remote": remote})
}

func presetNames(c *Config) ([]string, string) {
	names, err := handbrakePresets(c)
	if err != nil {
		return []string{}, err.Error()
	}
	var presets []string
	for _, name := range strings.Split(names, "\n") {
		name = strings.TrimSpace(name)
		if name != "" {
			presets = append(presets, name)
		}
	}
	if presets == nil {
		presets = []string{}
	}
	return presets, ""
}

func chainIDsByStatus(c *Config, match func(string) bool) []string {
	chainMu.Lock()
	defer chainMu.Unlock()
	ids := make([]string, 0)
	for id, live := range chains {
		if live == nil || !match(live.job.Status) {
			continue
		}
		if c != nil && live.c != nil && live.c.WorkDir != c.WorkDir {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func transferIDsByStatus(match func(string) bool) []string {
	transferMu.Lock()
	defer transferMu.Unlock()
	ids := make([]string, 0)
	for id, v := range transfers {
		if v != nil && match(v.Status) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func jobLive(status string) bool {
	return status == "working" || status == "paused"
}

func pauseAllJobs(c *Config) int {
	n := 0
	for _, id := range chainIDsByStatus(c, func(status string) bool { return status == "working" }) {
		if pauseChain(id) {
			n++
		}
	}
	for _, id := range transferIDsByStatus(func(status string) bool { return status == "working" }) {
		if pauseTransfer(id) {
			n++
		}
	}
	return n
}

func stopAllJobs(c *Config) int {
	n := 0
	for _, id := range chainIDsByStatus(c, jobLive) {
		if cancelChain(id) {
			n++
		}
	}
	for _, id := range transferIDsByStatus(jobLive) {
		if stopTransfer(c, id) {
			n++
		}
	}
	return n
}

func dismissDoneJobs(c *Config) int {
	n := 0
	type gone struct {
		id   string
		refs []string
	}
	var finished []gone
	for _, job := range listChains(c) {
		if !taskTerminal(job.Status) {
			continue
		}
		var refs []string
		for _, step := range job.Steps {
			if step.Ref != "" {
				refs = append(refs, step.Ref)
			}
		}
		item := gone{id: job.ID, refs: chainTransferIDs(refs)}
		finished = append(finished, item)
	}
	for _, item := range finished {
		if !forgetChain(c, item.id) {
			continue
		}
		n++
		for _, ref := range item.refs {
			if forgetTransfer(c, ref) {
				n++
			}
		}
	}
	var liveRefs []string
	for _, job := range listChains(c) {
		for _, step := range job.Steps {
			if step.Ref != "" {
				liveRefs = append(liveRefs, step.Ref)
			}
		}
	}
	live := map[string]bool{}
	for _, id := range chainTransferIDs(liveRefs) {
		live[id] = true
	}
	for _, v := range listTransfers() {
		if live[v.ID] || !taskTerminal(v.Status) {
			continue
		}
		if forgetTransfer(c, v.ID) {
			n++
		}
	}
	return n
}

func transferBulk(c *Config, action string) (int, bool) {
	switch action {
	case "pause-all":
		return pauseAllJobs(c), true
	case "stop-all":
		return stopAllJobs(c), true
	case "dismiss-done":
		return dismissDoneJobs(c), true
	case "clear":
		stopAllJobs(c)
		return dismissDoneJobs(c), true
	default:
		return 0, false
	}
}

func (s *supervisor) apiTransfers(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var p struct {
			Action string `json:"action"`
			ID     string `json:"id"`
		}
		if json.NewDecoder(r.Body).Decode(&p) != nil || p.Action == "" {
			writeAPIError(w, "action and id are required")
			return
		}
		if n, ok := transferBulk(s.c, p.Action); ok {
			if p.ID != "" {
				writeAPIError(w, "id is not used")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"action": p.Action, "n": n})
			return
		}
		if p.ID == "" {
			writeAPIError(w, "action and id are required")
			return
		}
		var status string
		switch p.Action {
		case "reveal":
			path, err := revealTransfer(s.c, p.ID)
			if err != nil {
				writeAPIError(w, err.Error())
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"id": p.ID, "status": "revealed", "path": path})
			return
		case "pause":
			if !pauseChain(p.ID) && !pauseTransfer(p.ID) {
				writeAPIError(w, "unknown transfer")
				return
			}
			status = "paused"
		case "resume":
			if !resumeChain(p.ID) && !resumeTransfer(p.ID) {
				writeAPIError(w, "unknown transfer")
				return
			}
			status = "working"
		case "stop":
			if !cancelChain(p.ID) && !stopTransfer(s.c, p.ID) {
				writeAPIError(w, "unknown transfer")
				return
			}
			status = "cancelled"
		case "restart":
			if !restartChain(s.c, s.dc, p.ID) && !restartTransfer(s.c, s.dc, p.ID) {
				writeAPIError(w, "unknown transfer")
				return
			}
			status = "working"
		case "dismiss":
			if !forgetChain(s.c, p.ID) && !forgetTransfer(s.c, p.ID) {
				writeAPIError(w, "unknown transfer")
				return
			}
			status = "dismissed"
		default:
			writeAPIError(w, "action reveal, pause, resume, stop, restart, dismiss, pause-all, stop-all, dismiss-done or clear is required")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"id": p.ID, "status": status})
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "stream unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	for {
		b, err := json.Marshal(map[string]any{
			"transfers": listTransfers(),
			"chains":    listChains(s.c),
		})
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return
		}
		flusher.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Second):
		}
	}
}

type storedNote struct {
	ID     string   `json:"id"`
	At     string   `json:"at"`
	Title  string   `json:"title,omitempty"`
	Text   string   `json:"text"`
	Level  string   `json:"level"`
	Widget string   `json:"widget,omitempty"`
	Path   string   `json:"path,omitempty"`
	Files  []string `json:"files,omitempty"`
}

func notificationsFile(c *Config) string {
	return filepath.Join(c.WorkDir, "state", "notifications.json")
}

func readNotifications(c *Config) []storedNote {
	notes, err := loadNotifications(c)
	if err != nil || notes == nil {
		return []storedNote{}
	}
	return notes
}

func loadNotifications(c *Config) ([]storedNote, error) {
	foldLegacyNotes(c)
	b, err := os.ReadFile(notificationsFile(c))
	if err != nil {
		if os.IsNotExist(err) {
			return []storedNote{}, nil
		}
		return nil, err
	}
	if strings.TrimSpace(string(b)) == "" {
		return []storedNote{}, nil
	}
	var notes []storedNote
	if err := json.Unmarshal(b, &notes); err != nil {
		return nil, fmt.Errorf("notifications file is invalid")
	}
	return notes, nil
}

// appendNotification пишет ту же карточку, что рутина notify, и так же
// оставляет не больше 150. path непустой даёт кнопку «В Finder».
func appendNotification(c *Config, title, text, level, path string) error {
	if c == nil {
		return fmt.Errorf("no config")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("text is required")
	}
	if level == "" {
		level = "info"
	}
	note := storedNote{
		ID:    time.Now().Format("20060102-150405.000000000"),
		At:    time.Now().Format(time.RFC3339),
		Title: strings.TrimSpace(title),
		Text:  text,
		Level: level,
	}
	if path != "" {
		note.Widget = "finder"
		note.Path = path
	}
	return appendStoredNote(c, note)
}

func appendEncodeNote(c *Config, title, text, level string, files []string) error {
	if c == nil {
		return fmt.Errorf("no config")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("text is required")
	}
	if level == "" {
		level = "info"
	}
	note := storedNote{
		ID:    time.Now().Format("20060102-150405.000000000"),
		At:    time.Now().Format(time.RFC3339),
		Title: strings.TrimSpace(title),
		Text:  text,
		Level: level,
	}
	if len(files) > 0 {
		note.Widget = "encode"
		note.Files = append([]string(nil), files...)
	}
	return appendStoredNote(c, note)
}

func appendStoredNote(c *Config, note storedNote) error {
	file := notificationsFile(c)
	unlock, err := lockNotifications(file)
	if err != nil {
		return err
	}
	defer unlock()
	notes, err := loadNotifications(c)
	if err != nil {
		return err
	}
	notes = append([]storedNote{note}, notes...)
	if len(notes) > 150 {
		notes = notes[:150]
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(notes, "", "  ")
	if err != nil {
		return err
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

func lockNotifications(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	lock := path + ".lock"
	deadline := time.Now().Add(2 * time.Second)
	for {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lock) }, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("notifications busy")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func encodeNotification(c *Config, dc *DiskClient, id, preset, remote string) (string, error) {
	var files []string
	found := false
	for _, n := range readNotifications(c) {
		if n.ID != id {
			continue
		}
		found = true
		if n.Widget != "encode" {
			return "", fmt.Errorf("notification has no files")
		}
		files = append(files, n.Files...)
		break
	}
	if !found {
		return "", fmt.Errorf("unknown notification")
	}
	if len(files) == 0 {
		return "", fmt.Errorf("нет готовых файлов")
	}
	return startRenderBatch(c, dc, files, preset, remote)
}

func revealNotification(c *Config, id string) (string, error) {
	for _, n := range readNotifications(c) {
		if n.ID != id {
			continue
		}
		if n.Widget != "finder" || n.Path == "" {
			return "", fmt.Errorf("notification has no file")
		}
		if err := revealRunner(n.Path); err != nil {
			return "", err
		}
		return n.Path, nil
	}
	return "", fmt.Errorf("unknown notification")
}

func clearNotifications(c *Config) (int, error) {
	if c == nil {
		return 0, fmt.Errorf("no config")
	}
	file := notificationsFile(c)
	unlock, err := lockNotifications(file)
	if err != nil {
		return 0, err
	}
	defer unlock()
	notes, err := loadNotifications(c)
	if err != nil {
		return 0, err
	}
	if len(notes) == 0 {
		return 0, nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return 0, err
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, []byte("[]\n"), 0o600); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, file); err != nil {
		return 0, err
	}
	return len(notes), nil
}

func (s *supervisor) apiNotifications(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var p struct {
			Action string `json:"action"`
			ID     string `json:"id"`
			Older  string `json:"older"`
			Preset string `json:"preset"`
			Remote string `json:"remote"`
		}
		if json.NewDecoder(r.Body).Decode(&p) != nil || p.Action == "" {
			writeAPIError(w, "action and id are required")
			return
		}
		if p.Action == "clear" {
			if p.ID != "" {
				writeAPIError(w, "id is not used")
				return
			}
			if strings.TrimSpace(p.Older) != "" {
				writeAPIError(w, "older is not used")
				return
			}
			n, err := clearNotifications(s.c)
			if err != nil {
				writeAPIError(w, err.Error())
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"action": "clear", "n": n})
			return
		}
		if p.ID == "" {
			writeAPIError(w, "action and id are required")
			return
		}
		if p.Action == "encode" {
			chainID, err := encodeNotification(s.c, s.dc, p.ID, p.Preset, p.Remote)
			if err != nil {
				writeAPIError(w, err.Error())
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"id": p.ID, "status": "started", "chain": chainID})
			return
		}
		if p.Action != "finder" {
			writeAPIError(w, "action finder is required")
			return
		}
		path, err := revealNotification(s.c, p.ID)
		if err != nil {
			writeAPIError(w, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"id": p.ID, "status": "revealed", "path": path})
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"notifications": readNotifications(s.c)})
}

func (s *supervisor) apiDigest(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		at, hours, dirs := "", 0, []string{}
		if s.configPath != "" {
			var err error
			at, hours, dirs, err = readDigestSettings(s.configPath)
			if err != nil {
				writeAPIError(w, err.Error())
				return
			}
		} else {
			at, hours, dirs = digestSnapshot(s.c)
		}
		if dirs == nil {
			dirs = []string{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"at": at, "hours": hours, "dirs": dirs})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		At    string   `json:"at"`
		Hours int      `json:"hours"`
		Dirs  []string `json:"dirs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeAPIError(w, "bad json")
		return
	}
	at, err := normalizeClock(p.At)
	if err != nil {
		writeAPIError(w, err.Error())
		return
	}
	if p.Hours < 0 || p.Hours > 24*366 {
		writeAPIError(w, "интервал в часах")
		return
	}
	dirs := cleanDigestDirs(p.Dirs)
	if s.configPath == "" {
		writeAPIError(w, "нет config.json")
		return
	}
	if err := saveDigestSettings(s.configPath, at, p.Hours, dirs); err != nil {
		writeAPIError(w, err.Error())
		return
	}
	expanded := make([]string, len(dirs))
	for i, dir := range dirs {
		expanded[i] = expandPath(dir)
	}
	setDigest(s.c, at, p.Hours, expanded)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"at": at, "hours": p.Hours, "dirs": dirs})
}

func (s *supervisor) apiReverse(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		key, user, host, port := "", "", "", 0
		if s.configPath != "" {
			var err error
			key, user, host, port, err = readReverseSettings(s.configPath)
			if err != nil {
				writeAPIError(w, err.Error())
				return
			}
		} else {
			key, user, host, port = reverseSnapshot(s.c)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"key": key, "user": user, "host": host, "port": port})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Key  string `json:"key"`
		User string `json:"user"`
		Host string `json:"host"`
		Port int    `json:"port"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		writeAPIError(w, "bad json")
		return
	}
	key, user, host, port, err := cleanReverse(p.Key, p.User, p.Host, p.Port)
	if err != nil {
		writeAPIError(w, err.Error())
		return
	}
	if s.configPath == "" {
		writeAPIError(w, "нет config.json")
		return
	}
	if err := saveReverseSettings(s.configPath, key, user, host, port); err != nil {
		writeAPIError(w, err.Error())
		return
	}
	setReverse(s.c, expandPath(key), user, host, port)
	s.kick()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"key": key, "user": user, "host": host, "port": port})
}

func (s *supervisor) apiYandex(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		token, id := "", ""
		if s.configPath != "" {
			var err error
			token, id, err = readYandexSettings(s.configPath)
			if err != nil {
				writeAPIError(w, err.Error())
				return
			}
		} else if s.c != nil {
			token, id = s.c.Token, s.c.OAuthClientID
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"token": token, "client_id": id})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Token    *string `json:"token"`
		ClientID *string `json:"client_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || (p.Token == nil && p.ClientID == nil) {
		writeAPIError(w, "bad json")
		return
	}
	if p.Token != nil {
		token, err := cleanOAuthToken(*p.Token)
		if err != nil {
			writeAPIError(w, err.Error())
			return
		}
		p.Token = &token
	}
	if p.ClientID != nil {
		id, err := cleanClientID(*p.ClientID)
		if err != nil {
			writeAPIError(w, err.Error())
			return
		}
		p.ClientID = &id
	}
	if s.configPath == "" {
		writeAPIError(w, "нет config.json")
		return
	}
	if err := saveYandexSettings(s.configPath, p.Token, p.ClientID); err != nil {
		writeAPIError(w, err.Error())
		return
	}
	setYandex(s.c, s.dc, p.Token, p.ClientID)
	token, id, err := readYandexSettings(s.configPath)
	if err != nil {
		writeAPIError(w, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"token": token, "client_id": id})
}

func (s *supervisor) apiConfigFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Name string `json:"name"`
	}
	if json.NewDecoder(r.Body).Decode(&p) != nil || p.Name == "" {
		writeAPIError(w, "name is required")
		return
	}
	var path string
	switch p.Name {
	case "config":
		path = s.configPath
		if path == "" && s.c != nil {
			path = filepath.Join(s.c.WorkDir, "config", "config.json")
		}
	case "mcp":
		if s.c == nil {
			writeAPIError(w, "нет config.json")
			return
		}
		path = bridgePath(s.c)
	default:
		writeAPIError(w, "unknown file")
		return
	}
	if path == "" {
		writeAPIError(w, "файла нет")
		return
	}
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		writeAPIError(w, "файла нет")
		return
	}
	if err := revealRunner(path); err != nil {
		writeAPIError(w, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"name": p.Name, "path": path})
}

func (s *supervisor) apiLaunch(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		view := launchView(s.c)
		names, err := handbrakePresets(s.c)
		presets := []string{}
		presetError := ""
		if err != nil {
			presetError = err.Error()
		} else {
			for _, name := range strings.Split(names, "\n") {
				name = strings.TrimSpace(name)
				if name != "" {
					presets = append(presets, name)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"handbrake":    view.Handbrake,
			"chain":        view.Chain,
			"render":       view.Render,
			"public":       view.Public,
			"presets":      presets,
			"preset_error": presetError,
		})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p launchJob
	var body struct {
		Kind string `json:"kind"`
		launchJob
	}
	if json.NewDecoder(r.Body).Decode(&body) != nil || body.Kind == "" {
		writeAPIError(w, "kind is required")
		return
	}
	p = body.launchJob
	switch body.Kind {
	case "upload":
		input := expandPath(strings.TrimSpace(p.Input))
		remote := strings.TrimSpace(p.Remote)
		if input == "" || remote == "" {
			writeAPIError(w, "нужны файл и куда выгружать")
			return
		}
		st, err := os.Stat(input)
		if err != nil || st.IsDir() {
			writeAPIError(w, "файла нет")
			return
		}
		if _, err := normalizeDiskPath(remote); err != nil {
			writeAPIError(w, err.Error())
			return
		}
		dest, err := freeRemoteName(remote, filepath.Base(input), func(path string) bool {
			return remoteTaken(s.dc, path)
		})
		if err != nil {
			writeAPIError(w, err.Error())
			return
		}
		id, err := chainUpload(s.c, s.dc, input, dest)
		if err != nil {
			writeAPIError(w, err.Error())
			return
		}
		rememberUpload(s.c, input, remote)
		writeLaunchOK(w, map[string]any{"id": id})
	case "handbrake":
		input := strings.TrimSpace(p.Input)
		preset := strings.TrimSpace(p.Preset)
		remote := strings.TrimSpace(p.Remote)
		id, err := startHandbrakeChain(s.c, s.dc, input, preset, remote)
		if err != nil {
			writeAPIError(w, err.Error())
			return
		}
		rememberHandbrake(s.c, input, preset, remote)
		writeLaunchOK(w, map[string]any{"id": id})
	case "chain":
		steps, err := chainFromForm(s.c, p.Input, p.Preset, p.Remote)
		if err != nil {
			writeAPIError(w, err.Error())
			return
		}
		id, err := startChain(s.c, s.dc, "", "со страницы", steps)
		if err != nil {
			writeAPIError(w, err.Error())
			return
		}
		rememberChain(s.c, steps)
		writeLaunchOK(w, map[string]any{"id": id})
	case "public":
		link := strings.TrimSpace(p.URL)
		if link == "" {
			writeAPIError(w, "нужна ссылка")
			return
		}
		id, err := startPublicChain(s.c, s.dc, link, p.Path, p.Dir)
		if err != nil {
			writeAPIError(w, err.Error())
			return
		}
		rememberPublic(s.c, link, p.Path, p.Dir)
		writeLaunchOK(w, map[string]any{"id": id})
	default:
		writeAPIError(w, "unknown kind")
	}
}

func writeLaunchOK(w http.ResponseWriter, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *supervisor) apiCapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"tools":     mcpTools(s.c),
		"resources": mcpResources(s.c),
		"prompts":   mcpPrompts(s.c),
	})
}

// revealRunner подменяется в тесте. В работе это open -R: то же, что
// «Показать в Finder» в Safari и Chrome.
var revealRunner = defaultReveal

func revealTransfer(c *Config, id string) (string, error) {
	transferMu.Lock()
	v := transfers[id]
	var local, remote string
	if v != nil {
		local, remote = v.Local, v.Remote
	}
	transferMu.Unlock()
	if local == "" && c != nil {
		if meta, err := readBundle(c, id); err == nil && meta != nil {
			local, remote = meta.Local, meta.Remote
		}
	}
	if local == "" {
		return "", fmt.Errorf("unknown transfer")
	}
	path := localFileToReveal(c, id, local, remote)
	if path == "" {
		return "", fmt.Errorf("file is not on disk")
	}
	if err := revealRunner(path); err != nil {
		return "", err
	}
	return path, nil
}

func localFileToReveal(c *Config, id, local, remote string) string {
	if st, err := os.Stat(local); err == nil && !st.IsDir() {
		return local
	}
	if part, ok := partialFor(local, remote); ok {
		if st, err := os.Stat(part); err == nil && !st.IsDir() {
			return part
		}
	}
	if c != nil {
		if meta, err := readBundle(c, id); err == nil && meta != nil && meta.Partial != "" {
			if st, err := os.Stat(meta.Partial); err == nil && !st.IsDir() {
				return meta.Partial
			}
		}
	}
	if st, err := os.Stat(local + ".part"); err == nil && !st.IsDir() {
		return local + ".part"
	}
	dir := filepath.Dir(local)
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		return dir
	}
	return ""
}

func revealArgs(path string, isDir bool) []string {
	if runtime.GOOS == "darwin" {
		if isDir {
			return []string{"open", path}
		}
		return []string{"open", "-R", path}
	}
	if !isDir {
		path = filepath.Dir(path)
	}
	return []string{"xdg-open", path}
}

var errChooseCanceled = errors.New("canceled")

// chooseRunner открывает стандартный диалог выбора. В тесте подменяется.
var chooseRunner = defaultChoose

func defaultChoose(kind string) (string, error) {
	var verb, prompt string
	switch kind {
	case "file":
		verb, prompt = "file", "Файл"
	case "folder":
		verb, prompt = "folder", "Папка"
	default:
		return "", fmt.Errorf("unknown kind")
	}
	if runtime.GOOS != "darwin" {
		return "", fmt.Errorf("нет диалога")
	}
	script := fmt.Sprintf("POSIX path of (choose %s with prompt %q)", verb, prompt)
	out, err := exec.Command("osascript", "-e", script).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if strings.Contains(text, "User canceled") || strings.Contains(text, "-128") {
			return "", errChooseCanceled
		}
		if text == "" {
			return "", err
		}
		return "", fmt.Errorf("%s", text)
	}
	return strings.TrimRight(text, "/"), nil
}

func (s *supervisor) apiChoose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var p struct {
		Kind string `json:"kind"`
	}
	if json.NewDecoder(r.Body).Decode(&p) != nil || (p.Kind != "file" && p.Kind != "folder") {
		writeAPIError(w, "kind is required")
		return
	}
	path, err := chooseRunner(p.Kind)
	if errors.Is(err, errChooseCanceled) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		writeAPIError(w, err.Error())
		return
	}
	if path == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"path": path})
}

func defaultReveal(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	args := revealArgs(path, st.IsDir())
	return exec.Command(args[0], args[1:]...).Run()
}

func writeAPIError(w http.ResponseWriter, msg string) {
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (s *supervisor) webPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, strings.ReplaceAll(webPageHTML, "__VERSION__", version))
}

const webPageHTML = `<!DOCTYPE html>
<html lang="ru">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>goagent</title>
<style>
  :root {
    --bg: #101410;
    --panel: #171c17;
    --ink: #d5e0d0;
    --dim: #7f8c78;
    --line: #2c362b;
    --accent: #b7f0a4;
    --stop: #f0b4a8;
    --track: #243024;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    background: var(--bg);
    color: var(--ink);
    font: 15px/1.45 ui-monospace, "SF Mono", Menlo, Consolas, monospace;
  }
  .frame { display: flex; align-items: stretch; min-height: 100vh; }
  main { flex: 1; min-width: 0; margin: 0; padding: 1.1rem 1.15rem 2.5rem; }
  header {
    display: flex; justify-content: space-between; gap: 1rem; align-items: baseline;
    border-bottom: 1px solid var(--line); padding-bottom: 0.8rem; margin-bottom: 1.4rem;
  }
  h1 { margin: 0; font-size: 1rem; font-weight: 500; color: var(--accent); }
  h1::before { content: "❯ "; }
  .ver { color: var(--dim); }
  .tabs {
    display: flex; flex-direction: column; flex: none; gap: 0.28rem;
    width: 12.2rem; margin: 0; padding: 0.85rem 0.5rem;
    border-right: 1px solid var(--line); position: sticky; top: 0; align-self: flex-start;
    min-height: 100vh;
  }
  .tabs button {
    width: 100%; flex: none; display: flex; flex-direction: row;
    align-items: center; justify-content: flex-start; gap: 0.45rem;
    padding: 0.42rem 0.55rem; font-size: 0.78rem; line-height: 1.15; min-height: 2.35rem;
    text-align: left;
  }
  .tabs button span { white-space: nowrap; }
  .tabs button svg {
    width: 1.15rem; height: 1.15rem; display: block; fill: none; stroke: currentColor;
    stroke-width: 1.5; stroke-linecap: round; stroke-linejoin: round;
  }
  .tabs button.on { color: #101410; background: var(--accent); border-color: var(--accent); }
  .badge { margin-left: 0.2rem; }
  .badge:empty { display: none; }
  .panel { display: none; }
  .panel.on { display: block; }
  .note { border-left-width: 3px; }
  .note.info { border-left-color: #2c362b; }
  .note.ok { border-left-color: #6e8b66; }
  .note.error { border-left-color: #6a4e48; }
  .card.note .when { margin-left: auto; flex: none; }
  .card.note .desc {
    font-size: 0.78rem;
    display: -webkit-box;
    -webkit-line-clamp: 2;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .card.note.ok .way { color: #c5d7bc; border-color: #3d4c3a; }
  .card.note.error .way { color: #c9a39c; border-color: #4a3330; }
  .when { color: var(--dim); font-size: 0.78rem; }
  .card, .svc, .term {
    background: var(--panel); border: 1px solid var(--line); border-radius: 8px;
    padding: 0.85rem 1rem; margin: 0 0 0.55rem;
  }
  .card { padding: 0.38rem 0.55rem; margin: 0 0 0.28rem; }
  .card { border-left-width: 3px; }
  .card.up { border-left-color: #c6a15a; }
  .card.down { border-left-color: #6e8b66; }
  .card.hb { border-left-color: #7f93ad; }
  .card.chain { border-left-color: #8d7ea8; }
  .head { display: flex; flex-wrap: wrap; gap: 0.45rem; align-items: baseline; }
  .card .head { flex-wrap: nowrap; gap: 0.35rem; align-items: center; }
  .card .id { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .way {
    color: var(--dim); border: 1px solid var(--line); border-radius: 999px;
    padding: 0.02rem 0.45rem; font-size: 0.75rem; letter-spacing: 0.08em;
    text-transform: uppercase;
  }
  .card.up .id, .card.up .way { color: #e6d3a1; }
  .card.up .way { border-color: #6a5a32; }
  .card.down .way { color: #c5d7bc; border-color: #3d4c3a; }
  .card.hb .id, .card.hb .way { color: #d5deea; }
  .card.hb .way { border-color: #3c4a5c; }
  .card.chain .id, .card.chain .way { color: #e3d7f0; }
  .card.chain .way { border-color: #4c3f5c; }
  .card details.steps { margin-top: 0.2rem; }
  .card details.steps summary { cursor: pointer; color: var(--dim); font-size: 0.78rem; }
  .card details.steps .nest { margin-top: 0.28rem; }
  .card details.steps .nest > .card { background: #101510; margin-bottom: 0.28rem; }
  .card details.steps .nest > .card:last-child { margin-bottom: 0; }
  .card details.steps .out { color: var(--dim); font-size: 0.75rem; word-break: break-word; }
  #xf-tools, #notes-tools { display: flex; flex-wrap: wrap; gap: 0.35rem; margin: 0 0 0.55rem; }
  #xf-tools button, #notes-tools button {
    width: 2.5rem; height: 2.5rem; min-height: 2.5rem; padding: 0;
    display: inline-flex; align-items: center; justify-content: center;
  }
  #notes-tools button.age { width: auto; padding: 0 0.55rem; font-size: 0.72rem; }
  #xf-tools button svg, #notes-tools button svg {
    width: 1.05rem; height: 1.05rem; display: block; fill: none; stroke: currentColor;
    stroke-width: 1.5; stroke-linecap: round; stroke-linejoin: round;
  }
  #xf-tools button.on, #notes-tools button.on { color: #101410; background: var(--accent); border-color: var(--accent); }
  .id { color: var(--accent); }
  .path, .desc, .meta, .empty { color: var(--dim); }
  .path, .desc { word-break: break-word; }
  .card .path { font-size: 0.78rem; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
  .card a.src { display: block; color: var(--accent); font-size: 0.75rem; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; text-decoration: none; }
  .card a.src:hover { text-decoration: underline; }
  .bar { height: 8px; margin: 0.7rem 0 0.55rem; background: #314032; border-radius: 99px; overflow: hidden; }
  .card .bar { height: 4px; margin: 0.28rem 0; }
  .card.up .bar { background: #3a3224; }
  .bar i { display: block; height: 100%; width: 0; background: var(--accent); }
  .card.up .bar i { background: #e6d3a1; }
  .card.hb .bar { background: #2a3138; }
  .card.hb .bar i { background: #d5deea; }
  .bar i.bad, .card.up .bar i.bad { background: var(--stop); }
  .bar i.wait { width: 22%; background: #6e8b66; animation: sweep 4.8s ease-in-out infinite alternate; }
  .card.up .bar i.wait { background: #8a7344; }
  .card.hb .bar i.wait { background: #6d7c8c; }
  @keyframes sweep { from { transform: translateX(0); } to { transform: translateX(250%); } }
  .stats { display: flex; flex-wrap: wrap; gap: 0.35rem 1.1rem; color: var(--dim); font-size: 0.86rem; }
  .card .stats { font-size: 0.75rem; gap: 0.15rem 0.65rem; }
  .stats b { color: var(--ink); font-weight: 500; }
  .card.svc.run { border-left-color: #6e8b66; }
  .card.svc.on { border-left-color: #4e6249; }
  .card.svc.off { border-left-color: #2c362b; }
  .card.svc.deny { border-left-color: #6a4e48; }
  .card.svc.run .way, .card.svc.on .way { color: #c5d7bc; border-color: #3d4c3a; }
  .card.svc.run .id, .card.svc.on .id { color: #d7e6d2; }
  .card.svc.deny .way, .card.svc.deny .id { color: #c9a39c; }
  .card.svc.deny .way { border-color: #4a3330; }
  button.card.launch {
    display: block; width: 100%; text-align: left; color: inherit; min-height: 0;
  }
  button.card.launch:hover { border-color: var(--accent); }
  button.card.launch .head { display: flex; }
  button.card.launch .path { display: block; }
  .name { color: var(--ink); display: flex; align-items: center; gap: 0.45rem; }
  .lamp { width: 0.45rem; height: 0.45rem; border-radius: 50%; border: 1px solid #3a4038; flex: none; }
  .lamp.run { background: #6e8b66; border-color: #6e8b66; }
  .lamp.on { border-color: #6e8b66; }
  .lamp.deny { border-color: #6a4e48; }
  .flags { display: flex; flex-wrap: wrap; gap: 0.3rem; margin-top: 0.35rem; }
  .flag {
    color: var(--dim); border: 1px solid var(--line); border-radius: 999px;
    padding: 0.02rem 0.45rem; font-size: 0.78rem;
  }
  .flag.on { color: #c5d7bc; border-color: #3d4c3a; }
  .flag.run { color: #c5d7bc; border-color: #4e6249; background: #1d261d; }
  .flag.deny { color: #c9a39c; border-color: #4a3330; }
  .meta { margin-top: 0.25rem; font-size: 0.86rem; }
  .actions { display: flex; flex-wrap: wrap; gap: 0.4rem; }
  .card .actions { gap: 0.25rem; margin-top: 0.2rem; align-items: center; }
  .card .actions .svc-status {
    flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
    color: var(--ink); font-size: 0.75rem; font-weight: 500;
  }
  .card .actions:has(.svc-status) { flex-wrap: nowrap; }
  .card .actions button { min-height: 0; padding: 0.08rem 0.4rem; font-size: 0.78rem; }
  .card button.x {
    margin-left: auto; border: 0; padding: 0; min-height: 0; width: 1.4rem; height: 1.4rem;
    color: var(--dim); line-height: 1; font-size: 1rem;
  }
  button.x:hover { color: var(--stop); border-color: transparent; }
  .chips { display: flex; flex-wrap: wrap; gap: 0.35rem; margin: 0 0 0.75rem; }
  .chip {
    display: inline-flex; align-items: center; gap: 0.05rem; max-width: 100%;
    color: #c5d7bc; background: #1d261d; border: 1px solid #3d4c3a;
    border-radius: 999px; padding: 0.08rem 0.15rem 0.08rem 0.7rem;
    font-size: 0.84rem; line-height: 1.4;
  }
  .chip span { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .chip button.x {
    width: 1.35rem; height: 1.35rem; min-height: 0; margin: 0; padding: 0;
    border: 0; border-radius: 999px; background: transparent;
    color: #9aab94; font-size: 0.95rem; line-height: 1;
  }
  .chip button.x:hover { color: var(--stop); background: #2a2220; }
  #allow-ask:empty { display: none; }
  #allow-ask { margin: 0 0 0.8rem; }
  #toasts {
    position: fixed; top: 0.55rem; left: 50%; transform: translateX(-50%);
    z-index: 30; display: flex; flex-direction: column; gap: 0.35rem;
    width: min(32rem, calc(100% - 1.4rem)); pointer-events: none;
  }
  .toast {
    pointer-events: auto; background: #1c261c; color: var(--ink);
    border: 1px solid var(--accent); border-radius: 8px;
    padding: 0.4rem 0.65rem; font-size: 0.84rem;
    box-shadow: 0 8px 22px #0008;
  }
  .toast.bad { border-color: var(--stop); }
  .form label { display: grid; gap: 0.25rem; margin: 0 0 0.7rem; color: var(--dim); }
  .pick { display: flex; gap: 0.4rem; align-items: start; }
  .pick > input, .pick > textarea { flex: 1; min-width: 0; }
  .pick > button { flex: none; }
  .form input, .form textarea, .form select {
    font: inherit; color: var(--ink); background: #0c100c;
    border: 1px solid var(--line); border-radius: 6px; padding: 0.45rem 0.55rem; width: 100%;
  }
  .form input::placeholder, .form textarea::placeholder { color: #3c463b; opacity: 1; }
  .form .hint { margin: 0 0 0.8rem; }
  .form h2 { margin: 0 0 0.7rem; font-size: 1rem; font-weight: 500; }
  #panel-digest.on { display: grid; gap: 0.9rem; }
  #panel-digest .set {
    margin: 0; padding: 1rem 1.05rem 0.9rem;
    background: #1c231c; border: 1px solid #314032; border-radius: 12px;
  }
  #panel-digest .set .lead { display: block; margin: 0 0 0.9rem; }
  #panel-digest .set h2 { margin: 0; font-size: 1rem; }
  #panel-digest .set .lead p {
    margin: 0.3rem 0 0; color: var(--dim); font-size: 0.8rem; line-height: 1.4; max-width: 40rem;
  }
  #panel-digest .set label { margin-bottom: 0.7rem; }
  #panel-digest .set label .hint { color: var(--dim); font-size: 0.78rem; line-height: 1.35; }
  #panel-digest label.check { display: flex; align-items: center; gap: 0.5rem; color: var(--ink); }
  #panel-digest label.check input { width: auto; }
  #panel-digest .pair { display: grid; grid-template-columns: 1fr 1fr; gap: 0.75rem; }
  #panel-digest .narrow { max-width: 11rem; }
  #panel-digest .set .actions { margin-top: 0.35rem; }
  #panel-digest .set .actions button { min-height: 2.15rem; padding: 0.4rem 0.8rem; font-size: 0.88rem; }
  .ops { display: flex; flex-wrap: wrap; gap: 0.4rem; }
  dialog {
    color: var(--ink); background: var(--panel); border: 1px solid var(--line);
    border-radius: 8px; padding: 0.85rem 0.9rem 0.7rem;
    width: min(36rem, calc(100% - 1.6rem)); max-height: calc(100% - 2rem);
  }
  dialog::backdrop { background: #000a; }
  dialog .card { display: none; border: 0; background: transparent; padding: 0; margin: 0; }
  dialog .card.on { display: block; }
  dialog .actions { margin-top: 0.2rem; }
  #ask-list h2 {
    margin: 0.85rem 0 0.35rem; font-size: 0.78rem; font-weight: 500; color: var(--dim);
    letter-spacing: 0.06em; text-transform: uppercase;
  }
  #ask-list .field {
    display: grid; grid-template-columns: minmax(6.5rem, 9rem) auto 1fr; gap: 0.2rem 0.7rem;
    align-items: baseline; margin: 0.18rem 0; font-size: 0.78rem; color: var(--dim);
  }
  #ask-list .field > span:first-of-type { white-space: nowrap; }
  #ask-list .field b { color: var(--ink); font-weight: 500; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  #ask-list .field .req { color: var(--accent); }
  #ask-list .card button.info {
    margin-left: auto; min-height: 0; padding: 0.08rem 0.45rem; font-size: 0.75rem;
  }
  #cap-info pre {
    max-height: min(24rem, 60vh); overflow: auto; margin: 0.6rem 0 0.7rem;
    background: #0c100c; padding: 0.6rem; border-radius: 6px;
  }
  @media (max-width: 759px) {
    #ask-list .field { grid-template-columns: 1fr; gap: 0.05rem; margin-bottom: 0.45rem; }
  }
  #encode-files {
    margin: 0 0 0.75rem; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  }
  button {
    font: inherit; color: var(--accent); background: transparent;
    border: 1px solid var(--line); border-radius: 6px;
    padding: 0.4rem 0.7rem; cursor: pointer;
  }
  .tabs button { font-size: 0.78rem; line-height: 1.15; padding: 0.42rem 0.55rem; }
  button:hover { border-color: var(--accent); }
  button:disabled { opacity: 0.45; cursor: default; }
  button.state.on { color: #c5d7bc; background: #243024; border-color: #4e6249; }
  button.state.off { color: #8d8680; border-color: #3d3331; }
  button.stop { color: var(--stop); }
  .term { background: #0c100c; min-height: 14rem; }
  .cmdline { display: flex; flex-wrap: wrap; gap: 0.55rem; align-items: center; }
  .ps1 { color: var(--accent); }
  .ps1::before { content: "goagent>"; margin-right: 0.55rem; }
  pre { margin: 0.8rem 0 0; white-space: pre-wrap; word-break: break-word; }
  @media (min-width: 760px) {
    .actions { justify-content: flex-end; }
  }
  @media (max-width: 759px) {
    .tabs { width: 10.6rem; padding: 0.55rem 0.35rem; }
    main { padding: 0.85rem 0.75rem 2rem; }
    button { min-height: 2.5rem; }
    .tabs button { min-height: 2.5rem; font-size: 0.72rem; }
    #panel-digest .pair { grid-template-columns: 1fr; }
    #panel-digest .narrow { max-width: none; }
  }
</style>
</head>
<body>
<div id="toasts"></div>
<dialog id="cap-info">
  <h2 id="cap-info-title"></h2>
  <pre id="cap-info-json"></pre>
  <div class="actions"><button type="button" id="cap-info-close">Закрыть</button></div>
</dialog>
<dialog id="encode-dialog">
<form id="encode-form" class="form">
  <h2>Кодирование</h2>
  <p id="encode-files" class="desc"></p>
  <label>Пресет<select id="encode-preset" name="preset"></select><span class="hint">Пустой пресет берёт готовые файлы как есть.</span></label>
  <label>Куда выгружать<input id="encode-remote" name="remote" placeholder="disk:/agent/out" autocomplete="off"><span class="hint">Папка на Диске. Пустое поле оставляет файл на этой машине.</span></label>
  <input type="hidden" id="encode-note">
  <div class="actions">
    <button type="submit">Запустить</button>
    <button type="button" id="encode-close">Закрыть</button>
  </div>
</form>
</dialog>
<div class="frame">
<nav class="tabs">
  <button type="button" data-tab="xf" class="on"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M3 5h8M9 3l2 2-2 2M13 11H5M7 9l-2 2 2 2"/></svg><span>передачи</span></button>
  <button type="button" data-tab="notes"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M8 2.2a3.6 3.6 0 0 1 3.6 3.6V8l1.1 1.8H3.3L4.4 8V5.8A3.6 3.6 0 0 1 8 2.2z"/><path d="M6.6 12.2a1.4 1.4 0 0 0 2.8 0"/></svg><span>уведомления<span id="notes-n" class="badge"></span></span></button>
  <button type="button" data-tab="run"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M5 3.2 12.2 8 5 12.8V3.2z"/></svg><span>запуск</span></button>
  <button type="button" data-tab="services"><svg viewBox="0 0 16 16" aria-hidden="true"><rect x="2.5" y="2.5" width="11" height="4" rx="1"/><rect x="2.5" y="9.5" width="11" height="4" rx="1"/></svg><span>службы</span></button>
  <button type="button" data-tab="routines"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M3 4h10M3 8h10M3 12h7"/></svg><span>рутины</span></button>
  <button type="button" data-tab="digest"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M3 4h10M5 2.5v3M3 8h10M10 6.5v3M3 12h10M7 10.5v3"/></svg><span>настройки</span></button>
  <button type="button" data-tab="ask"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M3 4.5 7 8l-4 3.5M9 12.5h4"/></svg><span>запрос</span></button>
</nav>
<main>
<header>
  <h1>goagent</h1>
  <div class="ver">__VERSION__ · <span id="link">на связи</span></div>
</header>
<div id="allow-ask"></div>
<section id="panel-xf" class="panel on">
<div id="xf-tools">
  <button type="button" id="xf-sort" title="по времени добавления" aria-label="по времени добавления"><svg viewBox="0 0 16 16" aria-hidden="true"><circle cx="8" cy="8" r="5.2"/><path d="M8 5.2V8l2 1.4"/></svg></button>
  <button type="button" id="xf-filter" title="активные и неактивные" aria-label="активные и неактивные"><svg viewBox="0 0 16 16" aria-hidden="true"><circle cx="4.8" cy="8" r="2.2"/><circle cx="11.2" cy="8" r="2.2"/><path d="M4.8 6.6v2.8"/></svg></button>
  <button type="button" id="xf-pause" title="все на паузу" aria-label="все на паузу"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M6 4.2v7.6M10 4.2v7.6"/></svg></button>
  <button type="button" id="xf-stop" class="stop" title="все стоп" aria-label="все стоп"><svg viewBox="0 0 16 16" aria-hidden="true"><rect x="4.2" y="4.2" width="7.6" height="7.6" rx="1"/></svg></button>
  <button type="button" id="xf-done" title="удалить законченные" aria-label="удалить законченные"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M4 5.2h8M6.2 5.1V3.8h3.6v1.3M5.2 5.2l.5 7h4.6l.5-7"/></svg></button>
  <button type="button" id="xf-clear" class="stop" title="очистить очередь" aria-label="очистить очередь"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M3.2 5h6.2M3.2 8h4.2M3.2 11h3.2M10.2 9.2l3.2 3.2M13.4 9.2l-3.2 3.2"/></svg></button>
</div>
<div id="xf-list"><p class="empty">нет передач</p></div>
</section>
<section id="panel-services" class="panel"><div id="services"></div></section>
<section id="panel-routines" class="panel"><div id="routines"></div></section>
<section id="panel-notes" class="panel">
<div id="notes-tools">
  <button type="button" class="age" id="notes-1h" title="за час" aria-label="за час">1ч</button>
  <button type="button" class="age" id="notes-1d" title="за день" aria-label="за день">1д</button>
  <button type="button" class="age" id="notes-1w" title="за неделю" aria-label="за неделю">1нед</button>
  <button type="button" class="stop" id="notes-all" title="очистить все" aria-label="очистить все"><svg viewBox="0 0 16 16" aria-hidden="true"><path d="M3.2 5h6.2M3.2 8h4.2M3.2 11h3.2M10.2 9.2l3.2 3.2M13.4 9.2l-3.2 3.2"/></svg></button>
</div>
<div id="notes"><p class="empty">нет уведомлений</p></div>
</section>
<section id="panel-digest" class="panel">
<form id="disk-form" class="set form">
  <div class="lead">
    <h2>Яндекс Диск</h2>
    <p>«Получить» открывает вход Яндекса. Токен на их странице вставляют в поле и нажимают «Сохранить».</p>
  </div>
  <label>Токен<input id="disk-token" autocomplete="off" spellcheck="false"></label>
  <label>Идентификатор приложения<input id="disk-client" autocomplete="off" spellcheck="false"></label>
  <div class="actions">
    <button type="submit">Сохранить</button>
    <button type="button" id="disk-get">Получить</button>
  </div>
</form>
<form id="digest-form" class="set form">
  <div class="lead">
    <h2>Сводка</h2>
    <p>Время — раз в сутки после этого часа. Без времени интервал больше нуля шлёт каждые N часов. Оба пустые — только по запросу.</p>
  </div>
  <label>Папки<span class="pick"><textarea id="digest-dirs" rows="3" placeholder="/Volumes/RENDER/UI_OUT"></textarea><button type="button" data-pick="folder" data-for="digest-dirs">Выбрать</button></span></label>
  <div class="pair">
    <label>Время<input id="digest-at" placeholder="09:00" autocomplete="off"></label>
    <label>Интервал, часы<input id="digest-hours" inputmode="numeric" placeholder="6" autocomplete="off"></label>
  </div>
  <div class="actions">
    <button type="submit">Сохранить</button>
    <button type="button" id="reveal-config">config.json</button>
    <button type="button" id="reveal-mcp">mcp.json</button>
  </div>
</form>
<form id="ssh-form" class="set form">
  <div class="lead">
    <h2>Reverse SSH</h2>
    <p>Второй способ доступа: этот порт на VPS смотрит на локальный MCP, если прямой MCP недоступен. Служба ssh включается на вкладке «службы».</p>
  </div>
  <label>Ключ<span class="pick"><input id="ssh-key" placeholder="~/.ssh/id_ed25519" autocomplete="off"><button type="button" data-pick="file" data-for="ssh-key">Выбрать</button></span></label>
  <div class="pair">
    <label>Пользователь<input id="ssh-user" autocomplete="off"></label>
    <label>Хост<input id="ssh-host" placeholder="vps.example" autocomplete="off"></label>
  </div>
  <label class="narrow">Порт на VPS<input id="ssh-port" inputmode="numeric" placeholder="22022" autocomplete="off"></label>
  <div class="actions"><button type="submit">Сохранить</button></div>
</form>
<form id="public-form" class="set form">
  <div class="lead">
    <h2>Публичная ссылка</h2>
    <p>Куда класть файл с публичной ссылки Яндекс Диска, если в вызове нет local. Пустое поле оставляет ~/Downloads.</p>
  </div>
  <label>Папка загрузок<span class="pick"><input id="public-dir" placeholder="~/Downloads" autocomplete="off"><button type="button" data-pick="folder" data-for="public-dir">Выбрать</button></span><span class="hint">Эта папка становится местом по умолчанию. Пустое поле значит ~/Downloads. Закрытая папка не сохраняется.</span></label>
  <div class="actions"><button type="submit">Сохранить</button></div>
</form>
<form id="queue-form" class="set form">
  <div class="lead">
    <h2>Очередь</h2>
    <p>Сколько передач едет одновременно и сколько шагов помещается в одну цепочку. Пустое поле оставляет значение по умолчанию.</p>
  </div>
  <div class="pair">
    <label>Выгрузки одновременно<input id="queue-upload" inputmode="numeric" placeholder="2" autocomplete="off"><span class="hint">Одновременно не больше этого числа. Лишняя выгрузка пишет «ждёт очередь» и не мешает кодированию.</span></label>
    <label>Загрузки одновременно<input id="queue-download" inputmode="numeric" placeholder="2" autocomplete="off"><span class="hint">Тот же предел для загрузок. Пустое поле значит 2.</span></label>
  </div>
  <label class="narrow">Шагов в цепочке<input id="queue-steps" inputmode="numeric" placeholder="128" autocomplete="off"><span class="hint">Сколько шагов кодирования и выгрузки входит в одну цепочку. Пустое поле значит 128.</span></label>
  <div class="actions"><button type="submit">Сохранить</button></div>
</form>
<form id="restricted-form" class="set form">
  <div class="lead">
    <h2>Папки</h2>
    <p>Папка config с токенами закрыта всегда и в списки не входит. Галка открывает только разрешённые папки. Без неё открыт весь компьютер, кроме закрытых.</p>
  </div>
  <label class="check"><input id="folder-allow" type="checkbox"> только разрешённые папки</label>
  <label>Разрешённые папки<span class="pick"><textarea id="allow-dirs" rows="3" placeholder="/Volumes/RENDER"></textarea><button type="button" data-pick="folder" data-for="allow-dirs">Выбрать</button></span><span class="hint">По одной папке на строку. Можно с ~. Домашняя папка целиком допустима, корень диска нет. Пока галка выключена, список хранится и не мешает.</span></label>
  <label>Закрытые папки<span class="pick"><textarea id="restricted-dirs" rows="3" placeholder="~/Secrets"></textarea><button type="button" data-pick="folder" data-for="restricted-dirs">Выбрать</button></span><span class="hint">По одной папке на строку. Можно с ~. Корень диска и домашняя папка целиком не принимаются. Эти папки закрыты и при включённой галке.</span></label>
  <div class="actions"><button type="submit">Сохранить</button></div>
</form>
<form id="allowlist-form" class="set form">
  <div class="lead">
    <h2>Команды shell</h2>
    <p>Имена программ, которые shell может запускать. Путь не принимается: только имя, как в белом списке. Пустой список не запускает ничего.</p>
  </div>
  <div id="allowlist-chips" class="chips"></div>
  <label>Новое имя<input id="allowlist-names" placeholder="имя и Enter" autocomplete="off"></label>
  <span class="hint">Enter добавляет имя. Крестик убирает. Повтор не добавляется. Сохранение сразу действует на этот агент.</span>
  <div class="actions"><button type="submit">Сохранить</button></div>
</form>
<form id="render-form" class="set form">
  <div class="lead">
    <h2>Рендер</h2>
    <p>Папка, пресет и куда выгружать. Сохранение службу не включает. Цепочку запускает кнопка в уведомлении.</p>
  </div>
  <label>Папка<span class="pick"><input id="render-dir" placeholder="/Volumes/RENDER/UI_OUT" autocomplete="off"><button type="button" data-pick="folder" data-for="render-dir">Выбрать</button></span><span class="hint">Готовыми считаются файлы очереди DaVinci внутри этой папки.</span></label>
  <label>Пресет<select id="render-preset"></select><span class="hint">Подставляется в окно кодирования. Пустое поле оставляет файлы как есть.</span></label>
  <label>Куда выгружать<input id="render-remote" placeholder="disk:/agent/out" autocomplete="off"><span class="hint">Подставляется в окно кодирования. Пустое поле файл на Диск не кладёт.</span></label>
  <div class="actions"><button type="submit">Сохранить</button></div>
</form>
<form id="tg-form" class="set form">
  <div class="lead">
    <h2>Telegram</h2>
    <p>Служба telegram включается на вкладке «службы». Взаимодействовать могут только перечисленные чаты и имена.</p>
  </div>
  <label>Токен бота<input id="tg-token" autocomplete="off" spellcheck="false"></label>
  <label>Чаты<textarea id="tg-chats" rows="3" placeholder="123456789"></textarea><span class="hint">Один id чата на строку. Группа — отрицательное число. Пустой список сам по себе никого не пускает.</span></label>
  <label>Пользователи<textarea id="tg-users" rows="3" placeholder="username"></textarea><span class="hint">Имя без @, одно на строку. Сообщение принимается, если чат или имя есть в списке.</span></label>
  <label>Уведомления<select id="tg-notify">
    <option value="off">не отправлять</option>
    <option value="all">все</option>
    <option value="error">только ошибки</option>
    <option value="ok,error">готово и ошибки</option>
    <option value="info">только сведения</option>
    <option value="ok">только готово</option>
    <option value="info,error">сведения и ошибки</option>
    <option value="info,ok">сведения и готово</option>
  </select><span class="hint">Новые карточки вкладки «уведомления». Уже лежащие не отправляются. «Не отправлять» оставляет команды.</span></label>
  <div class="actions"><button type="submit">Сохранить</button></div>
</form>
<form id="mcplog-form" class="set form">
  <div class="lead">
    <h2>Лог MCP</h2>
    <p>Команда, прошедшая через MCP, обратный SSH, файловый канал или мост, пишется в консоль. По умолчанию выключено. Запуск с --mcplog включает запись и сохраняет то же поле. Вторая галка убирает опрос очереди DaVinci, который делает служба render.</p>
  </div>
  <label class="check"><input id="mcplog" type="checkbox"> писать команды в консоль</label>
  <label class="check"><input id="mcplog-skip-render" type="checkbox"> не писать опрос рендера</label>
  <div class="actions"><button type="submit">Сохранить</button></div>
</form>
</section>
<section id="panel-run" class="panel">
<p id="preset-error" class="desc hint"></p>
<div id="launchs">
  <button type="button" class="card launch up" data-open="run-upload"><span class="head"><span class="way">на диск</span><span class="id">Выгрузка</span></span><span class="path">Файл с этой машины на Диск</span></button>
  <button type="button" class="card launch down" data-open="run-public"><span class="head"><span class="way">с диска</span><span class="id">Публичная ссылка</span></span><span class="path">Файл или папка по ссылке disk.yandex.ru</span></button>
  <button type="button" class="card launch hb" data-open="run-hb"><span class="head"><span class="way">кодирование</span><span class="id">Кодирование</span></span><span class="path">HandBrake, затем выгрузка результата</span></button>
  <button type="button" class="card launch chain" data-open="run-chain"><span class="head"><span class="way">цепочка</span><span class="id">Цепочка</span></span><span class="path">Кодирование и выгрузка одним запуском</span></button>
</div>
<dialog id="launch-dialog">
<form id="run-upload" class="card form" data-kind="upload">
  <h2>Выгрузка</h2>
  <label>Файл<span class="pick"><input id="up-file" name="input" placeholder="/Volumes/RENDER/UI_OUT/ep.mov" autocomplete="off"><button type="button" data-pick="file" data-for="up-file">Выбрать</button></span></label>
  <label>Куда выгружать<input name="remote" placeholder="disk:/agent/out" autocomplete="off"></label>
</form>
<form id="run-public" class="card form" data-kind="public">
  <h2>Публичная ссылка</h2>
  <label>Ссылка<input name="url" placeholder="https://disk.yandex.ru/d/…" autocomplete="off"></label>
  <label>Файл внутри<input name="path" placeholder="/clip.mp4" autocomplete="off"><span class="hint">Пустое поле скачивает всю ссылку.</span></label>
  <label>Куда<span class="pick"><input id="pub-dir" name="dir" placeholder="~/Downloads" autocomplete="off"><button type="button" data-pick="folder" data-for="pub-dir">Выбрать</button></span><span class="hint">Пустое поле — папка из блока «Публичная ссылка».</span></label>
</form>
<form id="run-hb" class="card form" data-kind="handbrake">
  <h2>Кодирование</h2>
  <label>Файл<span class="pick"><input id="hb-file" name="input" placeholder="/Volumes/RENDER/UI_OUT/ep.mov" autocomplete="off"><button type="button" data-pick="file" data-for="hb-file">Выбрать</button></span></label>
  <label>Пресет<select name="preset"></select></label>
  <label>Куда выгружать<input name="remote" placeholder="disk:/agent/out" autocomplete="off"></label>
</form>
<form id="run-chain" class="card form" data-kind="chain">
  <h2>Цепочка</h2>
  <label>Файл<span class="pick"><input id="chain-file" name="input" placeholder="/Volumes/RENDER/UI_OUT/ep.mov" autocomplete="off"><button type="button" data-pick="file" data-for="chain-file">Выбрать</button></span></label>
  <label>Пресет<select name="preset"></select></label>
  <label>Куда выгружать<input name="remote" placeholder="disk:/agent/out" autocomplete="off"></label>
</form>
<div class="actions">
  <button type="submit" id="launch-go">Запустить</button>
  <button type="button" id="launch-close">Закрыть</button>
</div>
</dialog>
</section>
<section id="panel-ask" class="panel">
<div class="cmdline"><span class="ps1"></span><button id="caps" type="button">Запросить</button></div>
<div id="ask-list"><p class="empty">нажмите «Запросить»</p></div>
</section>
</main>
</div>
<script>
async function post(action, name, button) {
  if (button) button.disabled = true;
  try {
    const r = await fetch("/api/plugins", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({action, name})});
    if (!r.ok) {
      let msg = String(r.status);
      try { msg = (await r.json()).error || msg; } catch (e) {}
      alert(msg);
    }
  } finally {
    load();
  }
}
function btn(action, name, label, state, title) {
  const b = document.createElement("button");
  b.type = "button";
  b.textContent = label;
  if (state) b.className = "state " + state;
  if (title) b.title = title;
  b.onclick = () => post(action, name, b);
  return b;
}
function flag(text, state) {
  const s = document.createElement("span");
  s.className = "flag " + state;
  s.textContent = text;
  return s;
}
function card(p) {
  const live = p.kind === "service" || p.kind === "bridge";
  let tone = "off";
  if (!p.allowed) tone = "deny";
  else if (p.running) tone = "run";
  else if (live && p.enabled) tone = "on";
  const el = document.createElement("article");
  el.className = "card svc " + tone;
  const head = document.createElement("div");
  head.className = "head";
  const way = document.createElement("span");
  way.className = "way";
  way.textContent = p.kind === "service" ? "служба" : (p.kind === "bridge" ? "мост" : "рутина");
  const name = document.createElement("div");
  name.className = "id";
  name.textContent = p.name;
  name.title = p.name;
  head.append(way, name);
  const desc = document.createElement("div");
  desc.className = "path";
  desc.textContent = p.description || "";
  desc.title = p.description || "";
  const stats = document.createElement("div");
  stats.className = "stats";
  stat(stats, "доступ", p.allowed ? "разрешён" : "запрещён");
  if (live) {
    stat(stats, "режим", p.enabled ? "включён" : "выключен");
    stat(stats, "процесс", p.running ? "запущен" : "остановлен");
  }
  if (p.addr) stat(stats, "адрес", p.addr);
  const actions = document.createElement("div");
  actions.className = "actions";
  if (!p.fixed) actions.append(p.allowed
    ? btn("forbid", p.name, "Запретить", "on", "сейчас разрешён")
    : btn("allow", p.name, "Разрешить", "off", "сейчас запрещён"));
  if (live) actions.append(p.enabled
    ? btn("stop", p.name, "Выключить", "on", "сейчас включён")
    : btn("start", p.name, "Включить", "off", "сейчас выключен"));
  if (!p.builtin) actions.append(btn("redownload", p.name, "Перескачать"));
  if (p.status) {
    const state = document.createElement("span");
    state.className = "svc-status";
    state.textContent = p.status;
    state.title = p.status;
    actions.prepend(state);
  }
  el.append(head, desc, stats);
  if (actions.childElementCount) el.append(actions);
  return el;
}
function renderAllow(ask, shells) {
  const box = document.querySelector("#allow-ask");
  if (!box) return;
  box.replaceChildren();
  for (const s of shells || []) {
    const el = document.createElement("article");
    el.className = "card svc on";
    const head = document.createElement("div");
    head.className = "head";
    const way = document.createElement("span");
    way.className = "way";
    way.textContent = "shell";
    const name = document.createElement("div");
    name.className = "id";
    name.textContent = s.right || "подтверждение";
    head.append(way, name);
    const desc = document.createElement("div");
    desc.className = "path";
    const argv = (s.command || []).join(" ");
    desc.textContent = s.cwd ? argv + "\n" + s.cwd : argv;
    const actions = document.createElement("div");
    actions.className = "actions";
    const yes = document.createElement("button");
    yes.type = "button";
    yes.textContent = "Разрешить";
    yes.onclick = () => shellAnswer(s.id, "approve", yes);
    const no = document.createElement("button");
    no.type = "button";
    no.textContent = "Отклонить";
    no.onclick = () => shellAnswer(s.id, "reject", no);
    actions.append(yes, no);
    el.append(head, desc, actions);
    box.append(el);
  }
  if (!ask) return;
  const el = document.createElement("article");
  el.className = "card svc on";
  const head = document.createElement("div");
  head.className = "head";
  const way = document.createElement("span");
  way.className = "way";
  way.textContent = "подтверждение";
  const name = document.createElement("div");
  name.className = "id";
  name.textContent = "allowlist";
  head.append(way, name);
  const desc = document.createElement("div");
  desc.className = "path";
  const parts = [];
  if (ask.description) parts.push(ask.description);
  if (ask.add && ask.add.length) parts.push("добавить " + ask.add.join(", "));
  if (ask.remove && ask.remove.length) parts.push("убрать " + ask.remove.join(", "));
  desc.textContent = parts.join(". ");
  const actions = document.createElement("div");
  actions.className = "actions";
  const yes = document.createElement("button");
  yes.type = "button";
  yes.textContent = "Разрешить";
  yes.onclick = () => allowAnswer("approve", yes);
  const no = document.createElement("button");
  no.type = "button";
  no.textContent = "Оставить как есть";
  no.onclick = () => allowAnswer("reject", no);
  actions.append(yes, no);
  el.append(head, desc, actions);
  box.append(el);
}
async function allowAnswer(action, button) {
  if (button) button.disabled = true;
  try {
    const r = await fetch("/api/allowlist", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({action})});
    if (!r.ok) {
      let msg = String(r.status);
      try { msg = (await r.json()).error || msg; } catch (e) {}
      alert(msg);
    }
  } finally {
    load();
  }
}
async function shellAnswer(id, action, button) {
  if (button) button.disabled = true;
  try {
    const r = await fetch("/api/shell-ask", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({id, action})});
    if (!r.ok) {
      let msg = String(r.status);
      try { msg = (await r.json()).error || msg; } catch (e) {}
      alert(msg);
    }
  } finally {
    load();
  }
}
async function load() {
  const data = await (await fetch("/api/plugins")).json();
  renderAllow(data.allowlist, data.shell);
  const services = document.querySelector("#services");
  const routines = document.querySelector("#routines");
  services.replaceChildren();
  routines.replaceChildren();
  for (const p of data.plugins) {
    const live = p.kind === "service" || p.kind === "bridge";
    (live ? services : routines).append(card(p));
  }
  if (!services.childElementCount) services.append(empty("нет служб"));
  if (!routines.childElementCount) routines.append(empty("нет рутин"));
}
function empty(text) {
  const p = document.createElement("p");
  p.className = "empty";
  p.textContent = text;
  return p;
}
function bytes(n) {
  n = Number(n) || 0;
  const u = ["Б", "КБ", "МБ", "ГБ", "ТБ"];
  let i = 0, v = n;
  while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
  const shown = i === 0 || v >= 10 ? v.toFixed(0) : v.toFixed(1);
  return shown + " " + u[i];
}
function barPct(t) {
  if (t.status === "completed") return 100;
  if (t.total > 0) return Math.max(0, Math.min(100, Math.floor(t.done * 100 / t.total)));
  const m = /(\d+)%/.exec(t.message || "");
  return m ? Math.max(0, Math.min(100, Number(m[1]))) : 0;
}
function stat(parent, k, v) {
  const s = document.createElement("span");
  const b = document.createElement("b");
  b.textContent = v;
  s.append(k + " ", b);
  parent.append(s);
}
function fileBase(p) {
  if (!p) return "";
  const i = Math.max(p.lastIndexOf("/"), p.lastIndexOf("\\"));
  return i >= 0 ? p.slice(i + 1) : p;
}
function publicSourceLink(t) {
  if (!t || t.op === "upload" || t.op === "handbrake") return null;
  const remote = t.remote || "";
  if (!/^https:\/\/(disk\.yandex\.(ru|com|by|kz)|yadi\.sk)\//i.test(remote)) return null;
  const a = document.createElement("a");
  a.className = "src";
  a.href = remote;
  a.target = "_blank";
  a.rel = "noopener";
  a.textContent = remote;
  return a;
}
function xButton(id) {
  const b = document.createElement("button");
  b.type = "button";
  b.className = "x";
  b.textContent = "×";
  b.title = "убрать из истории";
  b.setAttribute("aria-label", "убрать из истории");
  b.onclick = async () => {
    b.disabled = true;
    const r = await fetch("/api/transfers", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({action:"dismiss", id})});
    if (!r.ok) {
      b.disabled = false;
      let msg = String(r.status);
      try { msg = (await r.json()).error || msg; } catch (e) {}
      alert(msg);
    }
  };
  return b;
}
function transferCard(t, nested) {
  const up = t.op === "upload";
  const hb = t.op === "handbrake";
  const card = document.createElement("article");
  card.className = "card " + (hb ? "hb" : (up ? "up" : "down"));
  const head = document.createElement("div");
  head.className = "head";
  const way = document.createElement("span");
  way.className = "way";
  way.textContent = hb ? "кодирование" : (up ? "на диск" : "с диска");
  const id = document.createElement("div");
  id.className = "id";
  id.textContent = t.id;
  id.title = t.id;
  head.append(way, id);
  if (!nested && (t.status === "completed" || t.status === "failed" || t.status === "cancelled")) head.append(xButton(t.id));
  const path = document.createElement("div");
  path.className = "path";
  const from = up ? (t.local || "—") : (t.remote || "—");
  const to = up ? (t.remote || "—") : (t.local || "—");
  path.title = from + "  →  " + to;
  path.textContent = fileBase(from) + "  →  " + fileBase(to);
  const source = publicSourceLink(t);
  const track = document.createElement("div");
  track.className = "bar";
  const fill = document.createElement("i");
  const pct = barPct(t);
  if (t.status === "working" && pct === 0) fill.className = "wait";
  else fill.style.width = pct + "%";
  if (t.status === "failed" || t.status === "cancelled") fill.className = "bad";
  track.append(fill);
  const stats = document.createElement("div");
  stats.className = "stats";
  stat(stats, "статус", t.status || "—");
  stat(stats, "объём", hb ? (pct + "%") : (t.total > 0 ? bytes(t.done) + " / " + bytes(t.total) : bytes(t.done)));
  stat(stats, "ход", t.message || "—");
  card.append(head, path);
  if (source) card.append(source);
  card.append(track, stats);
  const row = document.createElement("div");
  row.className = "actions";
  const act = (action, label, cls) => {
    const b = document.createElement("button");
    b.type = "button";
    b.className = cls;
    b.textContent = label;
    b.onclick = async () => {
      if (action !== "reveal") b.disabled = true;
      const r = await fetch("/api/transfers", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({action, id:t.id})});
      if (!r.ok) {
        let msg = String(r.status);
        try { msg = (await r.json()).error || msg; } catch (e) {}
        alert(msg);
      }
    };
    return b;
  };
  if (t.local) row.append(act("reveal", "В Finder", "finder"));
  if (t.status === "working") row.append(act("pause", "Пауза", ""));
  if (t.status === "paused" || t.status === "cancelled" || t.status === "failed") row.append(act("resume", "Продолжить", "state on"));
  if (t.status === "cancelled" || t.status === "failed") row.append(act("restart", "Заново", ""));
  if (t.status === "working" || t.status === "paused") row.append(act("stop", "Остановить", "stop"));
  if (row.childElementCount) card.append(row);
  return card;
}
function schemaFields(schema) {
  const props = (schema && schema.properties) || {};
  const req = (schema && schema.required) || [];
  return Object.keys(props).map((name) => {
    const p = props[name] || {};
    const type = Array.isArray(p.type) ? p.type.join("|") : (p.type || "");
    return {name: name, type: type, description: p.description || "", required: req.indexOf(name) >= 0};
  });
}
function capField(name, type, description, required) {
  const row = document.createElement("div");
  row.className = "field";
  const title = document.createElement("b");
  title.textContent = name;
  const kind = document.createElement("span");
  kind.textContent = type || "";
  if (required) {
    const mark = document.createElement("span");
    mark.className = "req";
    mark.textContent = type ? " · обязательное" : "обязательное";
    kind.append(mark);
  }
  const text = document.createElement("span");
  text.textContent = description || "";
  row.append(title, kind, text);
  return row;
}
function capCard(kind, name, title, description, fields, item) {
  const card = document.createElement("article");
  card.className = "card";
  const head = document.createElement("div");
  head.className = "head";
  const way = document.createElement("span");
  way.className = "way";
  way.textContent = kind;
  const id = document.createElement("div");
  id.className = "id";
  id.textContent = title || name;
  const info = document.createElement("button");
  info.type = "button";
  info.className = "info";
  info.textContent = "инфо";
  info.onclick = () => showCapInfo(title || name, item);
  head.append(way, id, info);
  card.append(head);
  if (name && name !== title) {
    const sub = document.createElement("div");
    sub.className = "path";
    sub.textContent = name;
    card.append(sub);
  }
  if (description) {
    const desc = document.createElement("div");
    desc.className = "desc";
    desc.textContent = description;
    card.append(desc);
  }
  fields.forEach((f) => card.append(capField(f.name, f.type, f.description, f.required)));
  return card;
}
function renderCaps(data) {
  const box = document.querySelector("#ask-list");
  box.replaceChildren();
  const groups = [
    ["инструменты", data.tools || [], (t) => capCard("инструмент", t.name, t.title, t.description, schemaFields(t.inputSchema), t)],
    ["ресурсы", data.resources || [], (t) => capCard("ресурс", t.uri || t.name, t.title, t.description, [
      {name: "mimeType", type: "string", description: t.mimeType || ""},
      {name: "size", type: "integer", description: t.size == null ? "" : String(t.size)}
    ].filter((f) => f.description !== ""), t)],
    ["промпты", data.prompts || [], (t) => capCard("промпт", t.name, t.title, t.description, (t.arguments || []).map((a) => ({
      name: a.name, type: "string", description: a.description || a.title || "", required: !!a.required
    })), t)]
  ];
  let n = 0;
  groups.forEach((g) => {
    const items = g[1];
    if (!items.length) return;
    n += items.length;
    const h = document.createElement("h2");
    h.textContent = g[0];
    box.append(h);
    items.forEach((item) => box.append(g[2](item)));
  });
  if (!n) box.append(empty("пусто"));
}
function showCapInfo(title, item) {
  document.querySelector("#cap-info-title").textContent = title || "";
  document.querySelector("#cap-info-json").textContent = JSON.stringify(item, null, 2);
  document.querySelector("#cap-info").showModal();
}
document.querySelector("#cap-info-close").onclick = () => document.querySelector("#cap-info").close();
document.querySelector("#cap-info").onclick = (ev) => { if (ev.target.id === "cap-info") ev.target.close(); };
document.querySelector("#caps").onclick = async () => {
  const box = document.querySelector("#ask-list");
  box.replaceChildren(empty("…"));
  try {
    const r = await fetch("/api/capabilities");
    const data = await r.json().catch(() => ({}));
    if (!r.ok) {
      box.replaceChildren(empty(data.error || String(r.status)));
      return;
    }
    renderCaps(data);
  } catch (e) {
    box.replaceChildren(empty("нет ответа"));
  }
};
async function loadDisk() {
  try {
    const data = await (await fetch("/api/yandex")).json();
    document.querySelector("#disk-token").value = data.token || "";
    document.querySelector("#disk-client").value = data.client_id || "";
  } catch (e) {}
}
document.querySelector("#disk-form").onsubmit = async (ev) => {
  ev.preventDefault();
  const r = await fetch("/api/yandex", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({
    token: document.querySelector("#disk-token").value.trim(),
    client_id: document.querySelector("#disk-client").value.trim()
  })});
  if (!r.ok) {
    let msg = String(r.status);
    try { msg = (await r.json()).error || msg; } catch (e) {}
    toast(msg, true);
    return;
  }
  toast("Настройки сохранены");
  loadDisk();
};
document.querySelector("#disk-get").onclick = () => {
  const id = document.querySelector("#disk-client").value.trim();
  if (!id) {
    toast("нужен идентификатор приложения", true);
    return;
  }
  const url = "https://oauth.yandex.ru/authorize?response_type=token&client_id="
    + encodeURIComponent(id)
    + "&redirect_uri=" + encodeURIComponent("https://oauth.yandex.ru/verification_code");
  window.open(url, "_blank", "noopener");
  fetch("/api/yandex", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({client_id: id})}).then(async (r) => {
    if (r.ok) return;
    let msg = String(r.status);
    try { msg = (await r.json()).error || msg; } catch (e) {}
    toast(msg, true);
  });
};
async function loadDigest() {
  try {
    const data = await (await fetch("/api/digest")).json();
    document.querySelector("#digest-at").value = data.at || "";
    document.querySelector("#digest-hours").value = data.hours ? String(data.hours) : "";
    document.querySelector("#digest-dirs").value = (data.dirs || []).join("\n");
  } catch (e) {}
}
document.querySelector("#digest-form").onsubmit = async (ev) => {
  ev.preventDefault();
  const hoursText = document.querySelector("#digest-hours").value.trim();
  const hours = hoursText === "" ? 0 : Number(hoursText);
  if (hoursText !== "" && !Number.isFinite(hours)) {
    toast("интервал в часах", true);
    return;
  }
  const dirs = document.querySelector("#digest-dirs").value.split("\n").map((s) => s.trim()).filter(Boolean);
  const r = await fetch("/api/digest", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({
    at: document.querySelector("#digest-at").value.trim(),
    hours: hours,
    dirs: dirs
  })});
  if (!r.ok) {
    let msg = String(r.status);
    try { msg = (await r.json()).error || msg; } catch (e) {}
    toast(msg, true);
    return;
  }
  toast("Настройки сохранены");
  loadDigest();
};
async function loadReverse() {
  try {
    const data = await (await fetch("/api/reverse")).json();
    document.querySelector("#ssh-key").value = data.key || "";
    document.querySelector("#ssh-user").value = data.user || "";
    document.querySelector("#ssh-host").value = data.host || "";
    document.querySelector("#ssh-port").value = data.port ? String(data.port) : "";
  } catch (e) {}
}
document.querySelector("#ssh-form").onsubmit = async (ev) => {
  ev.preventDefault();
  const portText = document.querySelector("#ssh-port").value.trim();
  const port = portText === "" ? 0 : Number(portText);
  if (portText !== "" && (!Number.isFinite(port) || !Number.isInteger(port))) {
    toast("порт от 1 до 65535", true);
    return;
  }
  const r = await fetch("/api/reverse", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({
    key: document.querySelector("#ssh-key").value.trim(),
    user: document.querySelector("#ssh-user").value.trim(),
    host: document.querySelector("#ssh-host").value.trim(),
    port: port
  })});
  if (!r.ok) {
    let msg = String(r.status);
    try { msg = (await r.json()).error || msg; } catch (e) {}
    toast(msg, true);
    return;
  }
  toast("Настройки сохранены");
  loadReverse();
};
loadReverse();
async function revealFile(name) {
  const r = await fetch("/api/config", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({name: name})});
  if (!r.ok) {
    let msg = String(r.status);
    try { msg = (await r.json()).error || msg; } catch (e) {}
    alert(msg);
  }
}
function fillLaunch(id, data) {
  const form = document.querySelector(id);
  ["input", "remote", "dir", "file", "url", "path"].forEach((key) => {
    const el = form.querySelector('[name="' + key + '"]');
    if (el) el.value = (data && data[key]) || "";
  });
}
function fillPresets(names, chosen) {
  document.querySelectorAll('select[name="preset"]').forEach((sel) => {
    const current = chosen[sel.form.id] || "";
    const list = names.slice();
    if (current && list.indexOf(current) < 0) list.unshift(current);
    sel.replaceChildren();
    const empty = document.createElement("option");
    empty.value = "";
    empty.textContent = sel.form.dataset.kind === "render" ? "без пресета" : "выберите";
    sel.appendChild(empty);
    list.forEach((name) => {
      const opt = document.createElement("option");
      opt.value = name;
      opt.textContent = name;
      sel.appendChild(opt);
    });
    sel.value = current;
  });
}
async function loadLaunch() {
  try {
    const data = await (await fetch("/api/launch")).json();
    fillLaunch("#run-upload", data.upload);
    fillLaunch("#run-public", data.public);
    fillLaunch("#run-hb", data.handbrake);
    fillLaunch("#run-chain", data.chain);
    fillPresets(data.presets || [], {
      "run-hb": (data.handbrake && data.handbrake.preset) || "",
      "run-chain": (data.chain && data.chain.preset) || ""
    });
    document.querySelector("#preset-error").textContent = data.preset_error || "";
  } catch (e) {}
}
function toast(text, bad) {
  const box = document.querySelector("#toasts");
  if (!box || !text) return;
  const el = document.createElement("div");
  el.className = "toast" + (bad ? " bad" : "");
  el.textContent = text;
  el.onclick = () => el.remove();
  box.append(el);
  setTimeout(() => el.remove(), 4200);
}
const seenLaunch = new Set();
let launchBusy = false;
function bindLaunch(id) {
  const form = document.querySelector(id);
  form.onsubmit = async (ev) => {
    ev.preventDefault();
    const body = {kind: form.dataset.kind};
    form.querySelectorAll("input, select").forEach((el) => { body[el.name] = el.value.trim(); });
    const button = document.querySelector("#launch-go");
    if (button) button.disabled = true;
    launchBusy = true;
    try {
      const r = await fetch("/api/launch", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify(body)});
      const data = await r.json().catch(() => ({}));
      if (!r.ok) {
        toast(data.error || String(r.status), true);
        return;
      }
      if (data.id) seenLaunch.add(data.id);
      const titles = {upload: "Выгрузка запущена", handbrake: "Кодирование запущено", chain: "Цепочка запущена", public: "Скачивание запущено", render: "Рендер"};
      const named = body.kind === "public" ? (body.path || body.url || "") : (body.input || body.file || body.dir || "");
      const file = fileBase(named);
      const text = data.text || ((titles[body.kind] || "Запущено") + (file ? ": " + file : ""));
      toast(text, text.indexOf("нет ") >= 0);
      document.querySelector("#launch-dialog").close();
      loadLaunch();
    } finally {
      launchBusy = false;
      if (button) button.disabled = false;
    }
  };
}
const launchDialog = document.querySelector("#launch-dialog");
document.querySelectorAll("[data-open]").forEach((b) => {
  b.onclick = () => {
    launchDialog.querySelectorAll("form").forEach((f) => f.classList.toggle("on", f.id === b.dataset.open));
    document.querySelector("#launch-go").setAttribute("form", b.dataset.open);
    launchDialog.showModal();
  };
});
document.querySelector("#launch-close").onclick = () => launchDialog.close();
launchDialog.onclick = (ev) => { if (ev.target === launchDialog) launchDialog.close(); };
bindLaunch("#run-upload");
bindLaunch("#run-public");
bindLaunch("#run-hb");
bindLaunch("#run-chain");
loadLaunch();
function fillRenderPresets(names, chosen) {
  const sel = document.querySelector("#render-preset");
  if (!sel) return;
  const list = (names || []).slice();
  if (chosen && list.indexOf(chosen) < 0) list.unshift(chosen);
  sel.replaceChildren();
  const empty = document.createElement("option");
  empty.value = "";
  empty.textContent = "без пресета";
  sel.appendChild(empty);
  list.forEach((name) => {
    const opt = document.createElement("option");
    opt.value = name;
    opt.textContent = name;
    sel.appendChild(opt);
  });
  sel.value = chosen || "";
}
async function loadQueue() {
  try {
    const data = await (await fetch("/api/queue")).json();
    document.querySelector("#queue-upload").value = data.upload ? String(data.upload) : "";
    document.querySelector("#queue-download").value = data.download ? String(data.download) : "";
    document.querySelector("#queue-steps").value = data.steps ? String(data.steps) : "";
  } catch (e) {}
}
async function loadPublicDir() {
  try {
    const data = await (await fetch("/api/publicdir")).json();
    document.querySelector("#public-dir").value = data.dir || "";
  } catch (e) {}
}
document.querySelector("#public-form").onsubmit = async (ev) => {
  ev.preventDefault();
  const dir = document.querySelector("#public-dir").value.trim();
  const r = await fetch("/api/publicdir", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({dir})});
  if (!r.ok) {
    let msg = String(r.status);
    try { msg = (await r.json()).error || msg; } catch (e) {}
    toast(msg, true);
    return;
  }
  toast("Настройки сохранены");
  loadPublicDir();
};
document.querySelector("#queue-form").onsubmit = async (ev) => {
  ev.preventDefault();
  const num = (id) => {
    const text = document.querySelector(id).value.trim();
    if (text === "") return 0;
    const n = Number(text);
    return Number.isInteger(n) && n >= 0 ? n : NaN;
  };
  const upload = num("#queue-upload");
  const download = num("#queue-download");
  const steps = num("#queue-steps");
  if (!Number.isFinite(upload) || !Number.isFinite(download) || !Number.isFinite(steps)) {
    toast("нужно целое число", true);
    return;
  }
  const r = await fetch("/api/queue", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({upload, download, steps})});
  if (!r.ok) {
    let msg = String(r.status);
    try { msg = (await r.json()).error || msg; } catch (e) {}
    toast(msg, true);
    return;
  }
  toast("Настройки сохранены");
  loadQueue();
};
async function loadRestricted() {
  try {
    const data = await (await fetch("/api/restricted")).json();
    document.querySelector("#restricted-dirs").value = (data.dirs || []).join("\n");
    document.querySelector("#allow-dirs").value = (data.allow_dirs || []).join("\n");
    document.querySelector("#folder-allow").checked = !!data.allow;
  } catch (e) {}
}
document.querySelector("#restricted-form").onsubmit = async (ev) => {
  ev.preventDefault();
  const lines = (id) => document.querySelector(id).value.split("\n").map((s) => s.trim()).filter(Boolean);
  const r = await fetch("/api/restricted", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({
    dirs: lines("#restricted-dirs"),
    allow: document.querySelector("#folder-allow").checked,
    allow_dirs: lines("#allow-dirs")
  })});
  if (!r.ok) {
    let msg = String(r.status);
    try { msg = (await r.json()).error || msg; } catch (e) {}
    toast(msg, true);
    return;
  }
  toast("Настройки сохранены");
  loadRestricted();
};
loadRestricted();
const allowNames = [];
function renderAllowlist() {
  const box = document.querySelector("#allowlist-chips");
  box.replaceChildren();
  allowNames.forEach((name, i) => {
    const chip = document.createElement("span");
    chip.className = "chip";
    const text = document.createElement("span");
    text.textContent = name;
    const x = document.createElement("button");
    x.type = "button";
    x.className = "x";
    x.textContent = "×";
    x.title = "убрать";
    x.setAttribute("aria-label", "убрать " + name);
    x.onclick = () => { allowNames.splice(i, 1); renderAllowlist(); };
    chip.append(text, x);
    box.append(chip);
  });
}
function addAllowName(raw) {
  const name = String(raw || "").trim();
  if (!name || allowNames.indexOf(name) >= 0) return false;
  allowNames.push(name);
  renderAllowlist();
  return true;
}
async function loadAllowlist() {
  try {
    const data = await (await fetch("/api/allowlist")).json();
    allowNames.splice(0, allowNames.length, ...(data.names || []));
    renderAllowlist();
  } catch (e) {}
}
document.querySelector("#allowlist-names").addEventListener("keydown", (ev) => {
  if (ev.key !== "Enter" && ev.key !== ",") return;
  ev.preventDefault();
  addAllowName(ev.target.value);
  ev.target.value = "";
});
document.querySelector("#allowlist-form").onsubmit = async (ev) => {
  ev.preventDefault();
  const field = document.querySelector("#allowlist-names");
  addAllowName(field.value);
  field.value = "";
  const r = await fetch("/api/allowlist", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({names: allowNames.slice()})});
  if (!r.ok) {
    let msg = String(r.status);
    try { msg = (await r.json()).error || msg; } catch (e) {}
    toast(msg, true);
    return;
  }
  toast("Настройки сохранены");
  loadAllowlist();
};
loadAllowlist();
async function loadRenderSettings() {
  try {
    const data = await (await fetch("/api/render")).json();
    document.querySelector("#render-dir").value = data.dir || "";
    document.querySelector("#render-remote").value = data.remote || "";
    fillRenderPresets(data.presets || [], data.preset || "");
  } catch (e) {}
}
document.querySelector("#render-form").onsubmit = async (ev) => {
  ev.preventDefault();
  const r = await fetch("/api/render", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({
    action: "save",
    dir: document.querySelector("#render-dir").value.trim(),
    preset: document.querySelector("#render-preset").value.trim(),
    remote: document.querySelector("#render-remote").value.trim()
  })});
  if (!r.ok) {
    let msg = String(r.status);
    try { msg = (await r.json()).error || msg; } catch (e) {}
    toast(msg, true);
    return;
  }
  toast("Настройки сохранены");
  loadRenderSettings();
};
loadQueue();
loadPublicDir();
loadRenderSettings();
async function loadMCPLog() {
  try {
    const data = await (await fetch("/api/mcplog")).json();
    document.querySelector("#mcplog").checked = !!data.on;
    document.querySelector("#mcplog-skip-render").checked = !!data.skip_render;
  } catch (e) {}
}
document.querySelector("#mcplog-form").onsubmit = async (ev) => {
  ev.preventDefault();
  const r = await fetch("/api/mcplog", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({
    on: document.querySelector("#mcplog").checked,
    skip_render: document.querySelector("#mcplog-skip-render").checked
  })});
  if (!r.ok) {
    let msg = String(r.status);
    try { msg = (await r.json()).error || msg; } catch (e) {}
    toast(msg, true);
    return;
  }
  toast("Настройки сохранены");
  loadMCPLog();
};
loadMCPLog();
async function loadTelegram() {
  try {
    const data = await (await fetch("/api/telegram")).json();
    document.querySelector("#tg-token").value = data.token || "";
    document.querySelector("#tg-chats").value = (data.chats || []).join("\n");
    document.querySelector("#tg-users").value = (data.users || []).join("\n");
    const notify = document.querySelector("#tg-notify");
    notify.value = data.notify || "off";
    if (notify.value === "") notify.value = "off";
  } catch (e) {}
}
document.querySelector("#tg-form").onsubmit = async (ev) => {
  ev.preventDefault();
  const chats = document.querySelector("#tg-chats").value.split("\n").map((s) => s.trim()).filter(Boolean);
  const users = document.querySelector("#tg-users").value.split("\n").map((s) => s.trim()).filter(Boolean);
  const r = await fetch("/api/telegram", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({
    token: document.querySelector("#tg-token").value.trim(),
    chats: chats,
    users: users,
    notify: document.querySelector("#tg-notify").value
  })});
  if (!r.ok) {
    let msg = String(r.status);
    try { msg = (await r.json()).error || msg; } catch (e) {}
    toast(msg, true);
    return;
  }
  toast("Настройки сохранены");
  loadTelegram();
};
loadTelegram();
async function chooseInto(button) {
  const field = document.getElementById(button.dataset.for);
  if (!field) return;
  button.disabled = true;
  try {
    const r = await fetch("/api/choose", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({kind: button.dataset.pick})});
    if (r.status === 204) return;
    const data = await r.json().catch(() => ({}));
    if (!r.ok) {
      alert(data.error || String(r.status));
      return;
    }
    if (!data.path) return;
    if (field.tagName === "TEXTAREA") {
      const cur = field.value.replace(/\s+$/, "");
      field.value = cur ? cur + "\n" + data.path : data.path;
    } else {
      field.value = data.path;
    }
  } finally {
    button.disabled = false;
  }
}
document.querySelectorAll("[data-pick]").forEach((b) => { b.onclick = () => chooseInto(b); });
document.querySelector("#reveal-config").onclick = () => revealFile("config");
document.querySelector("#reveal-mcp").onclick = () => revealFile("mcp");
loadDisk();
loadDigest();
function showTab(name) {
  if (!document.getElementById("panel-" + name)) name = "xf";
  document.querySelectorAll(".tabs button").forEach((x) => x.classList.toggle("on", x.dataset.tab === name));
  document.querySelectorAll(".panel").forEach((p) => p.classList.toggle("on", p.id === "panel-" + name));
}
document.querySelectorAll(".tabs button").forEach((b) => {
  b.onclick = () => {
    if (location.hash === "#" + b.dataset.tab) showTab(b.dataset.tab);
    else location.hash = b.dataset.tab;
  };
});
window.addEventListener("hashchange", () => showTab(location.hash.slice(1)));
showTab(location.hash.slice(1));
let notesAge = "";
let notesList = [];
function notesWindow(age) {
  if (age === "1h") return 60 * 60 * 1000;
  if (age === "1d") return 24 * 60 * 60 * 1000;
  if (age === "1w") return 7 * 24 * 60 * 60 * 1000;
  return 0;
}
function noteVisible(n) {
  const win = notesWindow(notesAge);
  if (!win) return true;
  const t = Date.parse(n.at || "");
  if (Number.isNaN(t)) return true;
  return Date.now() - t <= win;
}
function paintNotesAge() {
  const titles = {"1h": "за час", "1d": "за день", "1w": "за неделю"};
  for (const age of ["1h", "1d", "1w"]) {
    const b = document.querySelector("#notes-" + age);
    if (!b) continue;
    b.classList.toggle("on", notesAge === age);
    b.title = titles[age];
    b.setAttribute("aria-label", titles[age]);
  }
}
function setNotesAge(age) {
  notesAge = notesAge === age ? "" : age;
  renderNotes(notesList);
}
function renderNotes(list) {
  notesList = list || [];
  const shown = notesList.filter(noteVisible);
  const badge = document.querySelector("#notes-n");
  badge.textContent = notesList.length ? String(notesList.length) : "";
  const box = document.querySelector("#notes");
  box.replaceChildren();
  paintNotesAge();
  if (!notesList.length) {
    box.append(empty("нет уведомлений"));
    return;
  }
  if (!shown.length) {
    box.append(empty("нет таких"));
    return;
  }
  for (const n of shown) {
    const card = document.createElement("article");
    card.className = "card note " + (n.level || "info");
    const head = document.createElement("div");
    head.className = "head";
    const way = document.createElement("span");
    way.className = "way";
    way.textContent = n.level === "error" ? "ошибка" : (n.level === "ok" ? "готово" : "сведения");
    head.append(way);
    if (n.title) {
      const title = document.createElement("div");
      title.className = "id";
      title.textContent = n.title;
      head.append(title);
    }
    const when = document.createElement("span");
    when.className = "when";
    when.textContent = n.at || "";
    head.append(when);
    const text = document.createElement("div");
    text.className = "desc";
    text.textContent = n.text || "";
    card.append(head, text);
    if (n.widget === "finder" && n.path) {
      const path = document.createElement("div");
      path.className = "path";
      path.textContent = n.path;
      const row = document.createElement("div");
      row.className = "actions";
      const b = document.createElement("button");
      b.type = "button";
      b.className = "finder";
      b.textContent = "В Finder";
      b.onclick = async () => {
        const r = await fetch("/api/notifications", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({action:"finder", id:n.id})});
        if (!r.ok) {
          let msg = String(r.status);
          try { msg = (await r.json()).error || msg; } catch (e) {}
          alert(msg);
        }
      };
      row.append(b);
      card.append(path, row);
    }
    if (n.widget === "encode" && n.files && n.files.length) {
      const row = document.createElement("div");
      row.className = "actions";
      const b = document.createElement("button");
      b.type = "button";
      b.textContent = "запустить кодирование";
      b.onclick = () => openEncode(n);
      row.append(b);
      card.append(row);
    }
    box.append(card);
  }
}
async function loadNotes() {
  try {
    const data = await (await fetch("/api/notifications")).json();
    renderNotes(data.notifications || []);
  } catch (e) {}
}
async function clearNotes(button) {
  if (button) button.disabled = true;
  try {
    const r = await fetch("/api/notifications", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({action: "clear"})});
    if (!r.ok) {
      let msg = String(r.status);
      try { msg = (await r.json()).error || msg; } catch (e) {}
      alert(msg);
      return;
    }
    loadNotes();
  } finally {
    if (button) button.disabled = false;
  }
}
document.querySelector("#notes-1h").onclick = () => setNotesAge("1h");
document.querySelector("#notes-1d").onclick = () => setNotesAge("1d");
document.querySelector("#notes-1w").onclick = () => setNotesAge("1w");
document.querySelector("#notes-all").onclick = (ev) => clearNotes(ev.currentTarget);
function fillEncodePresets(names, chosen) {
  const sel = document.querySelector("#encode-preset");
  const list = (names || []).slice();
  if (chosen && list.indexOf(chosen) < 0) list.unshift(chosen);
  sel.replaceChildren();
  const empty = document.createElement("option");
  empty.value = "";
  empty.textContent = "без пресета";
  sel.appendChild(empty);
  list.forEach((name) => {
    const opt = document.createElement("option");
    opt.value = name;
    opt.textContent = name;
    sel.appendChild(opt);
  });
  sel.value = chosen || "";
}
function encodeFileLine(files) {
  const names = (files || []).map((p) => String(p).split("/").pop()).filter(Boolean);
  if (names.length <= 1) return names[0] || "";
  const n = names.length;
  const n10 = n % 10;
  const n100 = n % 100;
  let word = "файлов";
  if (n10 === 1 && n100 !== 11) word = "файл";
  else if (n10 >= 2 && n10 <= 4 && (n100 < 12 || n100 > 14)) word = "файла";
  return n + " " + word;
}
function openEncode(n) {
  document.querySelector("#encode-note").value = n.id;
  document.querySelector("#encode-files").textContent = encodeFileLine(n.files);
  const dialog = document.querySelector("#encode-dialog");
  const go = document.querySelector("#encode-form button[type=submit]");
  go.disabled = true;
  fillEncodePresets([], "");
  dialog.showModal();
  fetch("/api/render").then((r) => r.json()).then((data) => {
    fillEncodePresets(data.presets || [], data.preset || "");
    document.querySelector("#encode-remote").value = data.remote || "";
  }).catch(() => {}).finally(() => { go.disabled = false; });
}
document.querySelector("#encode-close").onclick = () => document.querySelector("#encode-dialog").close();
document.querySelector("#encode-dialog").onclick = (ev) => {
  if (ev.target.id === "encode-dialog") ev.target.close();
};
document.querySelector("#encode-form").onsubmit = async (ev) => {
  ev.preventDefault();
  const id = document.querySelector("#encode-note").value;
  const preset = document.querySelector("#encode-preset").value.trim();
  const remote = document.querySelector("#encode-remote").value.trim();
  const r = await fetch("/api/notifications", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({action:"encode", id, preset, remote})});
  const data = await r.json().catch(() => ({}));
  if (!r.ok) {
    toast(data.error || String(r.status), true);
    return;
  }
  toast(preset ? "Кодирование запущено" : "Выгрузка запущена");
  document.querySelector("#encode-dialog").close();
};
load();
loadNotes();
setInterval(() => { load().catch(() => {}); }, 2000);
setInterval(loadNotes, 2000);
const xf = new EventSource("/api/transfers");
const seenCards = new Set();
const openChains = new Set();
let cardsReady = false;
function announceCards(list, label) {
  for (const item of list || []) {
    if (!item || !item.id || seenCards.has(item.id)) continue;
    seenCards.add(item.id);
    if (!cardsReady || launchBusy || seenLaunch.has(item.id)) continue;
    const name = item.description || fileBase(item.local || item.remote || "") || item.id;
    toast(label + ": " + name);
  }
}
function stepName(s) {
  if (s.action === "handbrake") return "кодирование";
  if (s.action === "public" || s.action === "public-file") return "загрузка";
  if (s.action === "send") return "сообщение";
  if (s.action === "file" && s.op === "publish") return "публикация";
  if (s.action === "file") return "выгрузка";
  return s.action || "шаг";
}
function stepLines(s) {
  const lines = [];
  if (s.output) lines.push(s.output);
  if (s.public_url && s.public_url !== s.output) lines.push(s.public_url);
  const detail = s.detail || "";
  if (detail && detail !== "готово" && lines.indexOf(detail) < 0) lines.push(detail);
  if (!lines.length && detail) lines.push(detail);
  return lines;
}
function addBytes(bag, done, total) {
  bag.n++;
  bag.total += total > 0 ? total : 0;
  bag.done += done > 0 ? done : 0;
}
function chainBytes(job, byID) {
  const bag = {done: 0, total: 0, n: 0};
  for (const s of job.steps || []) {
    if (s.action === "public-file") {
      const t = s.ref && byID.get(s.ref);
      const size = s.size > 0 ? s.size : (t && t.total > 0 ? t.total : 0);
      const done = t && typeof t.done === "number" ? t.done : (s.status === "completed" ? size : 0);
      addBytes(bag, done, size);
      continue;
    }
    if (s.action !== "public") continue;
    const kids = publicChildren(s.ref, byID);
    if (kids.length) {
      for (const t of kids) addBytes(bag, t.done || 0, t.total || 0);
      continue;
    }
    const t = s.ref && byID.get(s.ref);
    if (!t && !(s.size > 0)) continue;
    const size = s.size > 0 ? s.size : (t && t.total > 0 ? t.total : 0);
    addBytes(bag, t && typeof t.done === "number" ? t.done : 0, size);
  }
  return bag;
}
function publicStepCard(s, byID) {
  const t = s.ref && byID.get(s.ref);
  const card = document.createElement("article");
  card.className = "card down";
  const head = document.createElement("div");
  head.className = "head";
  const way = document.createElement("span");
  way.className = "way";
  way.textContent = "загрузка";
  const id = document.createElement("div");
  id.className = "id";
  const name = fileBase(s.local || s.path || s.output || "");
  id.textContent = name || (s.status || "pending");
  id.title = s.local || s.path || "";
  head.append(way, id);
  const st = (t && t.status) || s.status || "pending";
  const done = t && typeof t.done === "number" ? t.done : (st === "completed" ? (s.size || 0) : 0);
  const total = s.size > 0 ? s.size : (t && t.total > 0 ? t.total : 0);
  const msg = (t && t.message) || s.detail || "";
  const track = document.createElement("div");
  track.className = "bar";
  const fill = document.createElement("i");
  const pct = total > 0 ? Math.max(0, Math.min(100, Math.floor(done * 100 / total))) : (st === "completed" ? 100 : 0);
  if (st === "working" && pct === 0) fill.className = "wait";
  else fill.style.width = pct + "%";
  if (st === "failed" || st === "cancelled") fill.className = "bad";
  track.append(fill);
  const stats = document.createElement("div");
  stats.className = "stats";
  stat(stats, "статус", st);
  stat(stats, "объём", total > 0 ? bytes(done) + " / " + bytes(total) : bytes(done));
  if (msg) stat(stats, "ход", msg);
  card.append(head, track, stats);
  if (!s.ref) return card;
  const row = document.createElement("div");
  row.className = "actions";
  const act = (action, label, cls) => {
    const b = document.createElement("button");
    b.type = "button";
    b.className = cls;
    b.textContent = label;
    b.onclick = async () => {
      if (action !== "reveal") b.disabled = true;
      const r = await fetch("/api/transfers", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({action, id: s.ref})});
      if (!r.ok) {
        let msg = String(r.status);
        try { msg = (await r.json()).error || msg; } catch (e) {}
        alert(msg);
      }
    };
    return b;
  };
  const local = (t && t.local) || s.local;
  if (local) row.append(act("reveal", "В Finder", "finder"));
  if (st === "working") row.append(act("pause", "Пауза", ""));
  if (st === "paused" || st === "cancelled" || st === "failed") row.append(act("resume", "Продолжить", "state on"));
  if (st === "cancelled" || st === "failed") row.append(act("restart", "Заново", ""));
  if (st === "working" || st === "paused") row.append(act("stop", "Остановить", "stop"));
  if (row.childElementCount) card.append(row);
  return card;
}
function publicChildren(ref, byID) {
  const kids = [];
  if (!ref) return kids;
  const prefix = ref + "-";
  for (const t of byID.values()) {
    if (!t || !t.id || t.id.indexOf(prefix) !== 0) continue;
    const tail = t.id.slice(prefix.length);
    if (/^\d+$/.test(tail)) kids.push(t);
  }
  kids.sort((a, b) => a.id < b.id ? -1 : (a.id > b.id ? 1 : 0));
  return kids;
}
function publicGroupCard(s, kids) {
  const card = document.createElement("article");
  card.className = "card down";
  const head = document.createElement("div");
  head.className = "head";
  const way = document.createElement("span");
  way.className = "way";
  way.textContent = "загрузка";
  const id = document.createElement("div");
  id.className = "id";
  id.textContent = fileBase(s.local || s.path || s.url || "") || (s.status || "pending");
  id.title = s.url || s.local || "";
  head.append(way, id);
  const nest = document.createElement("div");
  nest.className = "nest";
  for (const t of kids) nest.append(transferCard(t, true));
  card.append(head, nest);
  return card;
}
function stepCard(s, byID) {
  if (s.action === "public-file") return publicStepCard(s, byID);
  if (s.action === "public") {
    const kids = publicChildren(s.ref, byID);
    if (kids.length) return publicGroupCard(s, kids);
  }
  if (s.ref && byID.has(s.ref)) return transferCard(byID.get(s.ref), true);
  const card = document.createElement("article");
  const tone = s.action === "handbrake" ? "hb" : (s.action === "public" ? "down" : (s.action === "file" ? "up" : "chain"));
  card.className = "card " + tone;
  const head = document.createElement("div");
  head.className = "head";
  const way = document.createElement("span");
  way.className = "way";
  way.textContent = stepName(s);
  const id = document.createElement("div");
  id.className = "id";
  id.textContent = s.status || "pending";
  head.append(way, id);
  card.append(head);
  const lines = stepLines(s);
  if (lines.length) {
    const path = document.createElement("div");
    path.className = "path";
    path.title = lines.join("\n");
    path.textContent = lines[0];
    card.append(path);
    for (let i = 1; i < lines.length; i++) {
      const out = document.createElement("div");
      out.className = "out";
      out.textContent = lines[i];
      card.append(out);
    }
  }
  return card;
}
function chainCard(job, byID) {
  const card = document.createElement("article");
  card.className = "card chain";
  const head = document.createElement("div");
  head.className = "head";
  const way = document.createElement("span");
  way.className = "way";
  way.textContent = "цепочка";
  const id = document.createElement("div");
  id.className = "id";
  id.textContent = job.description || job.id;
  id.title = id.textContent;
  const done = job.status === "completed" || job.status === "failed" || job.status === "cancelled";
  head.append(way, id);
  if (done) head.append(xButton(job.id));
  const steps = document.createElement("details");
  steps.className = "steps";
  if (openChains.has(job.id)) steps.open = true;
  steps.addEventListener("toggle", () => {
    if (steps.open) openChains.add(job.id);
    else openChains.delete(job.id);
  });
  const sum = document.createElement("summary");
  const items = job.steps || [];
  const vol = chainBytes(job, byID);
  const count = vol.n > items.length ? vol.n : items.length;
  sum.textContent = "Шаги · " + count;
  const nest = document.createElement("div");
  nest.className = "nest";
  for (const s of items) nest.append(stepCard(s, byID));
  steps.append(sum, nest);
  card.append(head);
  if (vol.n > 0) {
    const track = document.createElement("div");
    track.className = "bar";
    const fill = document.createElement("i");
    const pct = vol.total > 0 ? Math.max(0, Math.min(100, Math.floor(vol.done * 100 / vol.total))) : 0;
    if (job.status === "working" && pct === 0) fill.className = "wait";
    else fill.style.width = pct + "%";
    if (job.status === "failed" || job.status === "cancelled") fill.className = "bad";
    track.append(fill);
    const stats = document.createElement("div");
    stats.className = "stats";
    stat(stats, "ход", pct + "%");
    stat(stats, "объём", vol.total > 0 ? bytes(vol.done) + " / " + bytes(vol.total) : bytes(vol.done));
    card.append(track, stats);
  }
  card.append(steps);
  const row = document.createElement("div");
  row.className = "actions";
  const act = (action, label, cls) => {
    const b = document.createElement("button");
    b.type = "button";
    b.className = cls;
    b.textContent = label;
    b.onclick = async () => {
      b.disabled = true;
      const r = await fetch("/api/transfers", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({action, id: job.id})});
      if (!r.ok) {
        let msg = String(r.status);
        try { msg = (await r.json()).error || msg; } catch (e) {}
        alert(msg);
      }
    };
    return b;
  };
  if (job.status === "working") row.append(act("pause", "Пауза", ""));
  if (job.status === "paused") row.append(act("resume", "Продолжить", "state on"));
  if (job.status === "working" || job.status === "paused") row.append(act("stop", "Остановить", "stop"));
  if (job.status === "failed" || job.status === "cancelled" || job.status === "completed") row.append(act("restart", "Повторить", ""));
  if (row.childElementCount) card.append(row);
  return card;
}
function terminalStatus(st) {
  return st === "completed" || st === "failed" || st === "cancelled";
}
function waitingText(s) {
  return /^ждёт/.test(s || "");
}
function transferRank(t) {
  if (terminalStatus(t.status)) return 2;
  if (t.status === "paused" || waitingText(t.message)) return 1;
  if (t.status === "working") return 0;
  return 1;
}
function chainRank(job, byID) {
  if (terminalStatus(job.status)) return 2;
  if (job.status === "paused") return 1;
  let live = false;
  for (const s of job.steps || []) {
    const t = s.ref && byID.get(s.ref);
    const st = (t && t.status) || s.status;
    const msg = (t && t.message) || s.detail || "";
    if (st === "working" && !waitingText(msg)) live = true;
  }
  if (job.status === "working" && live) return 0;
  return 1;
}
function addedStamp(id, added, updated) {
  if (added) {
    const n = Date.parse(added);
    if (!Number.isNaN(n)) return n;
  }
  const nano = /^chain-(\d{10,})$/.exec(id || "");
  if (nano) return Number(nano[1]) / 1e6;
  if (updated) {
    const n = Date.parse(updated);
    if (!Number.isNaN(n)) return n;
  }
  return 0;
}
function chainRefs(chains) {
  const refs = new Set();
  for (const job of chains || []) {
    for (const s of job.steps || []) {
      if (s.ref) refs.add(s.ref);
    }
  }
  return refs;
}
function chainOwns(refs, id) {
  if (!id) return false;
  if (refs.has(id)) return true;
  const i = id.lastIndexOf("-");
  if (i <= 0) return false;
  const tail = id.slice(i + 1);
  if (!/^\d+$/.test(tail)) return false;
  return refs.has(id.slice(0, i));
}
let xfChains = [];
let xfTransfers = [];
let xfSort = "live";
let xfFilter = "all";
function paintTool(button, on, title) {
  if (!button) return;
  button.classList.toggle("on", on);
  button.title = title;
  button.setAttribute("aria-label", title);
}
function renderBoard() {
  const box = document.querySelector("#xf-list");
  const byID = new Map();
  for (const t of xfTransfers) if (t && t.id) byID.set(t.id, t);
  const refs = chainRefs(xfChains);
  const rows = [];
  for (const job of xfChains) {
    if (!job) continue;
    rows.push({rank: chainRank(job, byID), at: addedStamp(job.id, job.added, job.updated), id: job.id || "", el: chainCard(job, byID)});
  }
  for (const t of xfTransfers) {
    if (!t || !t.id || chainOwns(refs, t.id)) continue;
    rows.push({rank: transferRank(t), at: addedStamp(t.id, t.added, ""), id: t.id, el: transferCard(t, false)});
  }
  let shown = rows;
  if (xfFilter === "run") shown = rows.filter((r) => r.rank === 0);
  else if (xfFilter === "idle") shown = rows.filter((r) => r.rank !== 0);
  shown.sort((a, b) => {
    if (xfSort === "new" || xfSort === "old") {
      if (a.at !== b.at) return xfSort === "new" ? b.at - a.at : a.at - b.at;
      return a.id < b.id ? -1 : (a.id > b.id ? 1 : 0);
    }
    if (a.rank !== b.rank) return a.rank - b.rank;
    if (a.at !== b.at) return b.at - a.at;
    return a.id < b.id ? -1 : (a.id > b.id ? 1 : 0);
  });
  box.replaceChildren();
  if (!shown.length) box.append(empty(rows.length ? "нет таких" : "нет передач"));
  else for (const r of shown) box.append(r.el);
  paintTool(document.querySelector("#xf-sort"), xfSort !== "live", xfSort === "new" ? "новые сверху" : (xfSort === "old" ? "старые сверху" : "по времени добавления"));
  paintTool(document.querySelector("#xf-filter"), xfFilter !== "all", xfFilter === "run" ? "только активные" : (xfFilter === "idle" ? "только неактивные" : "активные и неактивные"));
}
async function boardAction(action, button) {
  if (button) button.disabled = true;
  try {
    const r = await fetch("/api/transfers", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({action})});
    if (!r.ok) {
      let msg = String(r.status);
      try { msg = (await r.json()).error || msg; } catch (e) {}
      alert(msg);
    }
  } finally {
    if (button) button.disabled = false;
  }
}
document.querySelector("#xf-sort").onclick = () => {
  xfSort = xfSort === "live" ? "new" : (xfSort === "new" ? "old" : "live");
  renderBoard();
};
document.querySelector("#xf-filter").onclick = () => {
  xfFilter = xfFilter === "all" ? "run" : (xfFilter === "run" ? "idle" : "all");
  renderBoard();
};
document.querySelector("#xf-pause").onclick = (ev) => boardAction("pause-all", ev.currentTarget);
document.querySelector("#xf-stop").onclick = (ev) => boardAction("stop-all", ev.currentTarget);
document.querySelector("#xf-done").onclick = (ev) => boardAction("dismiss-done", ev.currentTarget);
document.querySelector("#xf-clear").onclick = (ev) => boardAction("clear", ev.currentTarget);
xf.onmessage = (ev) => {
  document.querySelector("#link").textContent = "на связи";
  const data = JSON.parse(ev.data);
  xfChains = Array.isArray(data) ? [] : (data.chains || []);
  xfTransfers = Array.isArray(data) ? data : (data.transfers || []);
  renderBoard();
  announceCards(xfChains, "Цепочка");
  announceCards(xfTransfers.filter((t) => t && !chainOwns(chainRefs(xfChains), t.id)), "Передача");
  cardsReady = true;
};
xf.onerror = () => { document.querySelector("#link").textContent = "нет потока"; };
</script>
</body>
</html>
`
